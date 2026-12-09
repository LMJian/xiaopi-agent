package product

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type CalendarArguments struct {
	Title    string `json:"title"`
	Start    int64  `json:"start_at_ms"`
	End      int64  `json:"end_at_ms"`
	TimeZone string `json:"time_zone"`
}

func (c CalendarArguments) valid() bool {
	_, zoneErr := calendarLocation(c.TimeZone)
	return c.TimeZone != "" && zoneErr == nil && strings.TrimSpace(c.Title) != "" && len(c.Title) <= 240 &&
		c.Start > 0 && c.End > c.Start && c.End-c.Start <= int64((24*time.Hour)/time.Millisecond)
}

type Decision struct {
	Version           int64                      `json:"expected_version"`
	Choice            string                     `json:"decision"`
	Key               string                     `json:"idempotency_key"`
	CalendarArguments *CalendarArguments         `json:"calendar_arguments,omitempty"`
	ReminderArguments *ReminderApprovalArguments `json:"reminder_arguments,omitempty"`
}

type ReminderApprovalArguments struct {
	Instruction string         `json:"instruction"`
	Expires     int64          `json:"expires_at_ms"`
	Rule        *Rule          `json:"rule,omitempty"`
	Schedule    *ScheduleInput `json:"schedule,omitempty"`
}
type Operation struct {
	ID         string `json:"operation_id"`
	Version    int64  `json:"version"`
	State      string `json:"state"`
	Disputed   bool   `json:"disputed"`
	Provenance string `json:"result_provenance"`
	Result     Object `json:"result,omitempty"`
}
type Approval struct {
	ID        string          `json:"approval_id"`
	Version   int64           `json:"version"`
	Operation string          `json:"operation_id"`
	Digest    string          `json:"arguments_digest"`
	State     string          `json:"state"`
	Expiry    int64           `json:"expires_at_ms"`
	Action    string          `json:"action,omitempty"`
	Device    string          `json:"origin_device_id,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}
type Command struct {
	ID        string            `json:"command_id"`
	Operation string            `json:"operation_id"`
	Wait      string            `json:"wait_id"`
	Device    string            `json:"origin_device_id"`
	Action    string            `json:"action"`
	Arguments CalendarArguments `json:"arguments"`
	Digest    string            `json:"arguments_digest"`
	Expiry    int64             `json:"expires_at_ms"`
}
type CommandStart struct {
	Operation string `json:"operation_id"`
	Digest    string `json:"arguments_digest"`
}
type CommandResult struct {
	Operation string `json:"operation_id"`
	Digest    string `json:"arguments_digest"`
	State     string `json:"result_state"`
	Result    Object `json:"result"`
	Key       string `json:"idempotency_key"`
}

const approvalPending = `a.state='pending' AND a.expires_at>now() AND r.deadline>now()
    AND o.state='awaiting_approval' AND r.state NOT IN ('succeeded','failed','canceled')`

const approvalColumns = `a.id::text,a.version,o.id::text,o.arguments_digest,
    CASE WHEN a.state='pending' AND (a.expires_at<=now() OR r.deadline<=now()) THEN 'expired'
         WHEN a.state='pending' AND NOT (` + approvalPending + `) THEN 'canceled'
         WHEN a.state='approved' THEN 'allowed' ELSE a.state END,
    (extract(epoch FROM a.expires_at)*1000)::bigint,o.action,COALESCE(o.device_id::text,''),o.arguments`

func (s *Service) CancelRun(ctx context.Context, p auth.Principal, runID string, version int64) error {
	return s.runtime.CancelWith(ctx, p, runID, version, func(tx pgx.Tx) error {
		if err := timelineInvalidation(ctx, tx, p.UserID, []string{runID}, timelineCancellation{Reason: "user_canceled", Approvals: true, OperationStates: []string{"proposed", "awaiting_approval", "ready"}}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE approvals a SET state='canceled',version=a.version+1
            FROM tool_operations o WHERE o.id=a.operation_id AND o.user_id=a.user_id
            AND o.run_id=$1 AND a.user_id=$2 AND a.state='pending'`, runID, p.UserID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE tool_operations SET state='canceled',version=version+1
            WHERE run_id=$1 AND user_id=$2 AND state IN ('proposed','awaiting_approval','ready')`, runID, p.UserID)
		return err
	})
}

func (s *Service) scanApproval(row pgx.Row, owner string) (Approval, error) {
	var a Approval
	var body []byte
	err := row.Scan(&a.ID, &a.Version, &a.Operation, &a.Digest, &a.State, &a.Expiry, &a.Action, &a.Device, &body)
	if err != nil {
		return a, notFound(err)
	}
	if body != nil {
		raw, err := s.open(owner, a.Operation, "arguments", body)
		if err != nil {
			return a, err
		}
		a.Arguments = json.RawMessage(raw)
	}
	return a, nil
}

func (s *Service) proposeAction(ctx context.Context, l jobs.Lease, wait, action string, args any) (string, error) {
	if action != "calendar.create" && action != "task.create" {
		return "", fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (string, error) {
		epoch, err := auth.Lock(ctx, tx, l.UserID, true)
		if err != nil {
			return "", err
		}
		var active bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM run_waits w JOIN runs r ON r.id=w.run_id
            JOIN jobs j ON j.id=r.active_job JOIN conversation_runs cr ON cr.run_id=r.id JOIN user_control uc ON uc.user_id=r.user_id WHERE cr.memory_epoch=uc.memory_epoch AND w.id=$1 AND r.id=$2 AND r.user_id=$3 AND
            j.lease_token=$4 AND j.lease_until>now() AND j.state='leased' AND r.state='running' AND r.deadline>now())`,
			wait, l.RunID, l.UserID, l.Token).Scan(&active)
		if err != nil {
			return "", err
		}
		if !active {
			return "", agent.ErrStale
		}
		var mode *string
		if err = tx.QueryRow(ctx, `SELECT task_continuation_mode FROM conversation_runs WHERE run_id=$1 AND user_id=$2`, l.RunID, l.UserID).Scan(&mode); err != nil {
			return "", err
		}
		if mode != nil && (*mode == "review" || *mode == "revise" && action != "calendar.create") {
			return "", fault.Conflict
		}
		var existing, existingHash, existingAction string
		err = tx.QueryRow(ctx, `SELECT id::text,arguments_digest,action FROM tool_operations WHERE wait_id=$1 AND user_id=$2`, wait, l.UserID).
			Scan(&existing, &existingHash, &existingAction)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		var device string
		var revision, count int64
		err = tx.QueryRow(ctx, `SELECT id::text,registration_version,count(*) OVER() FROM devices WHERE user_id=$1 AND active ORDER BY id LIMIT 1`, l.UserID).Scan(&device, &revision, &count)
		if err != nil {
			return "", notFound(err)
		}
		if count != 1 {
			return "", fault.Conflict
		}
		operation := existing
		if operation == "" {
			operation = id()
		}
		if proposal, ok := args.(CreateTask); ok {
			if err = tx.QueryRow(ctx, `SELECT conversation_id::text FROM conversation_runs WHERE run_id=$1 AND user_id=$2`, l.RunID, l.UserID).Scan(&proposal.Conversation); err != nil {
				return "", err
			}
			proposal.Device = device
			proposal.Key = operation
			args = proposal
		}
		draft, fromDraft := args.(calendarProposal)
		if fromDraft {
			args = draft.arguments
		}
		hash := hex.EncodeToString(digest(args))
		if existing != "" {
			if existingAction != action || existingHash != hash {
				return "", fault.Conflict
			}
			return existing, nil
		}
		if action == "calendar.create" {
			calendar, ok := args.(CalendarArguments)
			if !ok || !calendar.valid() {
				return "", fault.Invalid
			}
			if fromDraft {
				tag, err := tx.Exec(ctx, `DELETE FROM calendar_drafts d USING conversation_runs cr
 WHERE cr.run_id=$1 AND cr.user_id=$2 AND d.user_id=cr.user_id AND d.conversation_id=cr.conversation_id
 AND d.source_message_id=$3 AND d.version=$4 AND d.expires_at>now()`, l.RunID, l.UserID, draft.source, draft.version)
				if err != nil {
					return "", err
				}
				if tag.RowsAffected() != 1 {
					return "", agent.ErrStale
				}
			}
			var unresolved bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tool_operations WHERE user_id=$1 AND action='calendar.create'
             AND arguments_digest=$2 AND (state IN ('executing','unknown') OR disputed))`, l.UserID, hash).Scan(&unresolved)
			if err != nil {
				return "", err
			}
			if unresolved {
				return "", fault.Conflict
			}
		}
		body, err := json.Marshal(args)
		if err != nil {
			return "", err
		}
		cipher, err := s.seal(l.UserID, operation, "arguments", body)
		if err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tool_operations(id,user_id,run_id,wait_id,device_id,registration_version,auth_epoch,action,arguments,arguments_digest,state,expires_at)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'awaiting_approval',$11)`, operation, l.UserID, l.RunID, wait, device, revision, epoch, action, cipher, hash, l.Deadline)
		if err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, `UPDATE runs SET origin_device=$2,device_version=$3 WHERE id=$1`, l.RunID, device, revision)
		if err != nil {
			return "", err
		}
		approval := id()
		_, err = tx.Exec(ctx, `INSERT INTO approvals(id,user_id,operation_id,state,expires_at) VALUES($1,$2,$3,'pending',$4)`, approval, l.UserID, operation, l.Deadline)
		if err == nil && action == "calendar.create" {
			err = s.recordCalendarTask(ctx, tx, l.UserID, operation, args.(CalendarArguments).Title)
		}
		if err == nil {
			err = appendOperationTaskEvent(ctx, tx, l.UserID, operation, taskEvent{Key: "approval-required:" + approval, Kind: "approval_required"})
		}
		return operation, err
	})
}
func (s *Service) Approvals(ctx context.Context, p Session, state, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	if state != "" && state != "pending" {
		return nil, fault.Invalid
	}
	rows, err := s.pool.Query(ctx, `SELECT `+approvalColumns+` FROM approvals a JOIN tool_operations o ON o.id=a.operation_id
        JOIN runs r ON r.id=o.run_id
        WHERE a.user_id=$1 AND ($2='' OR (`+approvalPending+`))
        AND (NULLIF($3,'') IS NULL OR a.id<NULLIF($3,'')::uuid) ORDER BY a.id DESC LIMIT $4`, p.UserID, state, cursor, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Approval, 0, pageSize)
	for rows.Next() {
		a, e := s.scanApproval(rows, p.UserID)
		if e != nil {
			return nil, e
		}
		result = append(result, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(result) > pageSize {
		return Object{"items": result[:pageSize], "next_cursor": result[pageSize-1].ID}, nil
	}
	return Object{"items": result}, nil
}

func (s *Service) Decide(ctx context.Context, p Session, approval string, in Decision) (Object, error) {
	if !isID(approval) || !isID(in.Key) || in.Version < 1 || (in.Choice != "allow" && in.Choice != "deny") {
		return nil, fault.Invalid
	}
	if in.CalendarArguments != nil && (in.Choice != "allow" || !in.CalendarArguments.valid()) {
		return nil, fault.Invalid
	}
	if in.ReminderArguments != nil && (in.Choice != "allow" || in.CalendarArguments != nil) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "approval:" + approval
		if v, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); err != nil || ok {
			return v, err
		}
		row := tx.QueryRow(ctx, `SELECT `+approvalColumns+` FROM approvals a JOIN tool_operations o ON o.id=a.operation_id JOIN runs r ON r.id=o.run_id
            WHERE a.user_id=$1 AND a.id=$2 FOR UPDATE OF a,o`, p.UserID, approval)
		info, err := s.scanApproval(row, p.UserID)
		if err != nil {
			return nil, err
		}
		if info.Version != in.Version || info.State != "pending" {
			return nil, fault.Conflict
		}
		var wait string
		var ready bool
		err = tx.QueryRow(ctx, `SELECT o.wait_id::text,
          (r.state NOT IN ('succeeded','failed','canceled') AND r.deadline>now() AND u.auth_epoch=o.auth_epoch AND d.active AND d.registration_version=o.registration_version)
          FROM tool_operations o JOIN runs r ON r.id=o.run_id JOIN user_control u ON u.user_id=o.user_id
          JOIN devices d ON d.id=o.device_id WHERE o.id=$1 AND o.user_id=$2 AND o.state='awaiting_approval'`, info.Operation, p.UserID).Scan(&wait, &ready)
		if err != nil {
			return nil, notFound(err)
		}
		if !ready {
			return nil, fault.Conflict
		}
		if in.CalendarArguments != nil {
			if info.Action != "calendar.create" {
				return nil, fault.Invalid
			}
			args := *in.CalendarArguments
			args.Title = strings.TrimSpace(args.Title)
			hash := hex.EncodeToString(digest(args))
			var unresolved bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tool_operations WHERE user_id=$1 AND action='calendar.create'
 AND id<>$2 AND arguments_digest=$3 AND (state IN ('executing','unknown') OR disputed))`, p.UserID, info.Operation, hash).Scan(&unresolved)
			if err != nil {
				return nil, err
			}
			if unresolved {
				return nil, fault.Conflict
			}
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			cipher, err := s.seal(p.UserID, info.Operation, "arguments", raw)
			if err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, `UPDATE tool_operations SET arguments=$2,arguments_digest=$3 WHERE id=$1`, info.Operation, cipher, hash); err != nil {
				return nil, err
			}
			info.Arguments, info.Digest = raw, hash
			if err = s.updateCalendarTaskTitle(ctx, tx, p.UserID, info.Operation, args.Title); err != nil {
				return nil, err
			}
		}
		if edited := in.ReminderArguments; edited != nil {
			if info.Action != "task.create" {
				return nil, fault.Invalid
			}
			var proposal CreateTask
			if err := json.Unmarshal(info.Arguments, &proposal); err != nil {
				return nil, err
			}
			proposal.Instruction, proposal.Expires = strings.TrimSpace(edited.Instruction), edited.Expires
			proposal.Rule, proposal.Schedule = edited.Rule, edited.Schedule
			if err := proposal.validate(); err != nil {
				return nil, err
			}
			raw, err := json.Marshal(proposal)
			if err != nil {
				return nil, err
			}
			cipher, err := s.seal(p.UserID, info.Operation, "arguments", raw)
			if err != nil {
				return nil, err
			}
			hash := hex.EncodeToString(digest(proposal))
			if _, err = tx.Exec(ctx, `UPDATE tool_operations SET arguments=$2,arguments_digest=$3 WHERE id=$1`, info.Operation, cipher, hash); err != nil {
				return nil, err
			}
			info.Arguments, info.Digest = raw, hash
		}
		info.State = "denied"
		next := "canceled"
		if in.Choice == "allow" {
			info.State = "approved"
			next = "ready"
		}
		info.Version++
		if _, err = tx.Exec(ctx, `UPDATE approvals SET state=$2,version=$3 WHERE id=$1`, approval, info.State, info.Version); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(ctx, `UPDATE tool_operations SET state=$2,version=version+1 WHERE id=$1`, info.Operation, next); err != nil {
			return nil, err
		}
		if next == "ready" && info.Action == "task.create" {
			var proposal CreateTask
			if err = json.Unmarshal(info.Arguments, &proposal); err != nil {
				return nil, err
			}
			out, err := s.createTaskTx(ctx, tx, p.UserID, info.Operation, proposal)
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(out)
			if err != nil {
				return nil, err
			}
			cipher, err := s.seal(p.UserID, info.Operation, "result", raw)
			if err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, `UPDATE tool_operations SET state='succeeded',result_provenance='user_confirmed',result=$2 WHERE id=$1`, info.Operation, cipher); err != nil {
				return nil, err
			}
			err = s.runtime.SignalTx(ctx, tx, p.UserID, wait, id(), "approved")
		} else if next == "ready" {
			if err = s.advanceCalendarWait(ctx, tx, wait, "device"); err != nil {
				return nil, err
			}
			_, err = tx.Exec(ctx, `INSERT INTO device_commands(id,user_id,device_id,operation_id) VALUES($1,$2,$3,$4)`, id(), p.UserID, info.Device, info.Operation)
		} else {
			err = s.runtime.SignalTx(ctx, tx, p.UserID, wait, id(), "denied")
		}
		if err != nil {
			return nil, err
		}
		if err = appendOperationTaskEvent(ctx, tx, p.UserID, info.Operation, taskEvent{Key: "approval:" + approval + ":" + strconv.FormatInt(info.Version, 10), Kind: "approval_decided", Reason: info.State}); err != nil {
			return nil, err
		}
		if info.State == "approved" {
			info.State = "allowed"
		}
		raw, _ := json.Marshal(info)
		var out Object
		if err = json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		// Persist only decision metadata. Approval arguments are held in the encrypted operation.
		delete(out, "arguments")
		return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
	})
}
func (s *Service) checkDevice(ctx context.Context, tx pgx.Tx, p Session) error {
	if p.DeviceID == "" {
		return fault.Unauthorized
	}
	if _, err := auth.Lock(ctx, tx, p.UserID, true); err != nil {
		return err
	}
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM devices d JOIN device_tokens t ON t.device_id=d.id
      WHERE d.id=$1 AND d.user_id=$2 AND d.active AND t.token_hash=$3 AND NOT t.revoked AND t.expires_at>now())`, p.DeviceID, p.UserID, p.TokenHash).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return fault.Unauthorized
	}
	return nil
}
func (s *Service) Commands(ctx context.Context, p Session) (Object, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.id::text,o.id::text,o.wait_id::text,c.device_id::text,o.action,o.arguments,o.arguments_digest,(extract(epoch FROM o.expires_at)*1000)::bigint
        FROM device_commands c JOIN tool_operations o ON o.id=c.operation_id JOIN devices d ON d.id=c.device_id
        JOIN runs r ON r.id=o.run_id JOIN user_control u ON u.user_id=c.user_id
        WHERE c.user_id=$1 AND c.device_id=$2 AND o.state='ready' AND o.expires_at>now() AND d.active
        AND d.registration_version=o.registration_version AND o.auth_epoch=u.auth_epoch
        AND r.state NOT IN ('failed','canceled','succeeded') ORDER BY c.created_at LIMIT 32`, p.UserID, p.DeviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Command, 0)
	for rows.Next() {
		var c Command
		var ciphertext []byte
		if err = rows.Scan(&c.ID, &c.Operation, &c.Wait, &c.Device, &c.Action, &ciphertext, &c.Digest, &c.Expiry); err != nil {
			return nil, err
		}
		raw, e := s.open(p.UserID, c.Operation, "arguments", ciphertext)
		if e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &c.Arguments); e != nil {
			return nil, e
		}
		result = append(result, c)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return Object{"items": result}, nil
}
func (s *Service) StartCommand(ctx context.Context, p Session, command string, in CommandStart) (Object, error) {
	if !isID(command) || !isID(in.Operation) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return nil, err
		}
		var state, hash, wait string
		var mayStart bool
		err := tx.QueryRow(ctx, `SELECT o.state,o.arguments_digest,o.wait_id::text,
          (o.expires_at>now() AND d.registration_version=o.registration_version AND uc.auth_epoch=o.auth_epoch AND r.state NOT IN ('canceled','failed','succeeded'))
          FROM device_commands c JOIN tool_operations o ON o.id=c.operation_id JOIN runs r ON r.id=o.run_id
          JOIN devices d ON d.id=c.device_id JOIN user_control uc ON uc.user_id=c.user_id
          WHERE c.id=$1 AND c.user_id=$2 AND c.device_id=$3 AND o.id=$4 FOR UPDATE OF o`, command, p.UserID, p.DeviceID, in.Operation).Scan(&state, &hash, &wait, &mayStart)
		if err != nil {
			return nil, notFound(err)
		}
		if hash != in.Digest {
			return nil, fault.Conflict
		}
		grant := state == "ready" && mayStart
		if grant {
			_, err = tx.Exec(ctx, `UPDATE tool_operations SET state='executing',version=version+1 WHERE id=$1`, in.Operation)
			if err != nil {
				return nil, err
			}
			if err = s.advanceCalendarWait(ctx, tx, wait, "result"); err != nil {
				return nil, err
			}
			var version int64
			if err = tx.QueryRow(ctx, `SELECT version FROM tool_operations WHERE id=$1`, in.Operation).Scan(&version); err != nil {
				return nil, err
			}
			if err = appendOperationTaskEvent(ctx, tx, p.UserID, in.Operation, taskEvent{Key: "operation-started:" + in.Operation + ":" + strconv.FormatInt(version, 10), Kind: "operation_started"}); err != nil {
				return nil, err
			}
			state = "executing"
		}
		return Object{"operation_id": in.Operation, "state": state, "granted": grant}, nil
	})
}
func (s *Service) operation(ctx context.Context, tx pgx.Tx, owner, op string) (Operation, error) {
	var o Operation
	var body []byte
	err := tx.QueryRow(ctx, `SELECT id::text,version,state,disputed,result_provenance,result FROM tool_operations WHERE user_id=$1 AND id=$2`, owner, op).Scan(&o.ID, &o.Version, &o.State, &o.Disputed, &o.Provenance, &body)
	if err != nil {
		return o, notFound(err)
	}
	if body != nil {
		decoded, err := s.open(owner, op, "result", body)
		if err != nil {
			return o, err
		}
		if err = json.Unmarshal(decoded, &o.Result); err != nil {
			return o, err
		}
	}
	return o, nil
}
func (s *Service) Operation(ctx context.Context, p Session, op string) (Operation, error) {
	if !isID(op) {
		return Operation{}, fault.NotFound
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Operation, error) { return s.operation(ctx, tx, p.UserID, op) })
}
func (s *Service) Result(ctx context.Context, p Session, command string, in CommandResult) (Operation, error) {
	if !isID(command) || !isID(in.Operation) || !isID(in.Key) || (in.State != "succeeded" && in.State != "failed" && in.State != "unknown") {
		return Operation{}, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Operation, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return Operation{}, err
		}
		var state, hash, wait string
		err := tx.QueryRow(ctx, `SELECT o.state,o.arguments_digest,o.wait_id::text FROM device_commands c JOIN tool_operations o ON o.id=c.operation_id JOIN devices d ON d.id=c.device_id
           WHERE c.id=$1 AND c.user_id=$2 AND c.device_id=$3 AND o.id=$4 AND o.registration_version=d.registration_version FOR UPDATE OF o`, command, p.UserID, p.DeviceID, in.Operation).Scan(&state, &hash, &wait)
		if err != nil {
			return Operation{}, notFound(err)
		}
		if hash != in.Digest {
			return Operation{}, fault.Conflict
		}
		scope := "device-result:" + in.Operation
		if _, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); err != nil || ok {
			if err != nil {
				return Operation{}, err
			}
			return s.operation(ctx, tx, p.UserID, in.Operation)
		}
		if state != "executing" && state != "unknown" && state != "failed" && state != "succeeded" {
			return Operation{}, fault.Conflict
		}
		disputed := state == "succeeded" && in.State == "failed" || state == "failed" && in.State == "succeeded"
		if state == "succeeded" || state == "failed" {
			if disputed {
				_, err = tx.Exec(ctx, `UPDATE tool_operations SET disputed=true,version=version+1 WHERE id=$1`, in.Operation)
				if err != nil {
					return Operation{}, err
				}
				if _, err = tx.Exec(ctx, `DELETE FROM goal_progress_entries e USING task_occurrences o
				    WHERE e.user_id=$1 AND o.user_id=$1 AND o.operation_id=$2 AND e.occurrence_id=o.id`, p.UserID, in.Operation); err != nil {
					return Operation{}, err
				}
			}
		} else {
			raw, err := json.Marshal(in.Result)
			if err != nil || len(raw) > 8192 {
				return Operation{}, fault.Invalid
			}
			sealed, err := s.seal(p.UserID, in.Operation, "result", raw)
			if err != nil {
				return Operation{}, err
			}
			_, err = tx.Exec(ctx, `UPDATE tool_operations SET state=$2,version=version+1,result=$3,result_provenance='provider_verified' WHERE id=$1`, in.Operation, in.State, sealed)
			if err != nil {
				return Operation{}, err
			}
			if in.State != "unknown" {
				if err = s.signalCalendarResult(ctx, tx, p.UserID, wait, in.State); err != nil {
					return Operation{}, err
				}
			}
		}
		if !disputed && (in.State == "succeeded" || in.State == "failed") {
			if err = s.completeCalendarTask(ctx, tx, p.UserID, in.Operation, in.State); err != nil {
				return Operation{}, err
			}
		}
		if err = saveCommand(ctx, tx, p.UserID, scope, in.Key, in, Object{"id": in.Operation}); err != nil {
			return Operation{}, err
		}
		updated, err := s.operation(ctx, tx, p.UserID, in.Operation)
		if err != nil {
			return Operation{}, err
		}
		reason := updated.State
		if updated.Disputed {
			reason = "disputed"
		}
		if err = appendOperationTaskEvent(ctx, tx, p.UserID, in.Operation, taskEvent{Key: "operation-result:" + in.Operation + ":" + strconv.FormatInt(updated.Version, 10), Kind: "operation_result", Reason: reason}); err != nil {
			return Operation{}, err
		}
		return updated, nil
	})
}

type Resolution struct {
	Version  int64  `json:"expected_version"`
	Decision string `json:"decision"`
	Note     string `json:"note"`
	Key      string `json:"idempotency_key"`
}

func (s *Service) Resolve(ctx context.Context, p Session, op string, in Resolution) (Operation, error) {
	next, ok := map[string]string{"confirmed_done": "succeeded", "confirmed_not_done": "failed", "uncertain": "unknown"}[in.Decision]
	if !ok || !isID(op) || !isID(in.Key) || in.Version <= 0 || strings.TrimSpace(in.Note) == "" || len(in.Note) > 8192 {
		return Operation{}, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Operation, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return Operation{}, err
		}
		scope := "resolve:" + op
		if _, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); ok || err != nil {
			if err != nil {
				return Operation{}, err
			}
			return s.operation(ctx, tx, p.UserID, op)
		}
		cipher, err := s.seal(p.UserID, op, "resolution-note", []byte(in.Note))
		if err != nil {
			return Operation{}, err
		}
		var wait string
		err = tx.QueryRow(ctx, `UPDATE tool_operations SET state=$3,version=version+1,result_provenance='user_confirmed',resolution_note=$5
          WHERE user_id=$1 AND id=$2 AND state='unknown' AND NOT disputed AND version=$4 RETURNING wait_id::text`,
			p.UserID, op, next, in.Version, cipher).Scan(&wait)
		if errors.Is(err, pgx.ErrNoRows) {
			return Operation{}, fault.Conflict
		}
		if err != nil {
			return Operation{}, err
		}
		if next != "unknown" {
			if err = s.signalCalendarResult(ctx, tx, p.UserID, wait, next); err != nil {
				return Operation{}, err
			}
			if err = s.completeCalendarTask(ctx, tx, p.UserID, op, next); err != nil {
				return Operation{}, err
			}
		}
		if err = saveCommand(ctx, tx, p.UserID, scope, in.Key, in, Object{"id": op}); err != nil {
			return Operation{}, err
		}
		updated, err := s.operation(ctx, tx, p.UserID, op)
		if err != nil {
			return Operation{}, err
		}
		if err = appendOperationTaskEvent(ctx, tx, p.UserID, op, taskEvent{Key: "operation-result:" + op + ":" + strconv.FormatInt(updated.Version, 10), Kind: "operation_result", Reason: in.Decision}); err != nil {
			return Operation{}, err
		}
		return updated, nil
	})
}

func (s *Service) recordCalendarTask(ctx context.Context, tx pgx.Tx, owner, operation, title string) error {
	var run, conversation, device string
	var expiry time.Time
	err := tx.QueryRow(ctx, `SELECT o.run_id::text,cr.conversation_id::text,o.device_id::text,o.expires_at FROM tool_operations o
  JOIN conversation_runs cr ON cr.run_id=o.run_id WHERE o.user_id=$1 AND o.id=$2`, owner, operation).Scan(&run, &conversation, &device, &expiry)
	if err != nil {
		return err
	}
	var boundOccurrence *string
	if err = tx.QueryRow(ctx, `SELECT occurrence_id::text FROM conversation_runs WHERE run_id=$1 AND user_id=$2`, run, owner).Scan(&boundOccurrence); err != nil {
		return err
	}
	if boundOccurrence != nil {
		tag, err := tx.Exec(ctx, `UPDATE task_occurrences SET operation_id=$3 WHERE id=$1 AND user_id=$2 AND (operation_id IS NULL OR operation_id=$3)`, *boundOccurrence, owner, operation)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fault.Conflict
		}
		return s.updateCalendarTaskTitle(ctx, tx, owner, operation, title)
	}
	task, occ := id(), id()
	instruction, err := s.seal(owner, task, "instruction", []byte(title))
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,origin_device_id,creation_operation_id,kind,goal_kind,instruction,active_run_id,expires_at)
  VALUES($1,$2,$3,$4,$5,'one_off','action',$6,$7,$8)`, task, owner, conversation, device, operation, instruction, run, expiry); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,run_id,deadline,operation_id)
   VALUES($1,$2,$3,$4,1,'once','running',$5,$6,$7)`, occ, owner, task, operation, run, expiry, operation); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM run_slots WHERE run_id=$1 AND user_id=$2`, run, owner); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE runs SET aggregate_key=$2 WHERE id=$1 AND user_id=$3`, run, "task:"+task, owner); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO run_slots(user_id,aggregate_key,run_id) VALUES($1,$2,$3)`, owner, "task:"+task, run); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE conversation_runs SET occurrence_id=$2,task_version=1 WHERE run_id=$1`, run, occ)
	if err == nil {
		err = appendTaskEvent(ctx, tx, owner, task, taskEvent{Key: "created:" + task, Kind: "task_created", Occurrence: occ, Run: run, Operation: operation})
	}
	return err
}

func (s *Service) updateCalendarTaskTitle(ctx context.Context, tx pgx.Tx, owner, operation, title string) error {
	var task string
	err := tx.QueryRow(ctx, `SELECT t.id::text FROM task_occurrences o JOIN tasks t ON t.id=o.task_id AND t.user_id=o.user_id
        WHERE o.user_id=$1 AND o.operation_id=$2 AND o.id=(SELECT latest.id FROM task_occurrences latest
          WHERE latest.task_id=t.id AND latest.user_id=t.user_id ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1)`, owner, operation).Scan(&task)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	instruction, err := s.seal(owner, task, "instruction", []byte(title))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE tasks SET instruction=$3 WHERE user_id=$1 AND id=$2`, owner, task, instruction)
	return err
}

func (s *Service) completeCalendarTask(ctx context.Context, tx pgx.Tx, owner, operation, state string) error {
	_, err := tx.Exec(ctx, `UPDATE task_occurrences o SET state=$3 FROM tasks t
   WHERE o.user_id=$1 AND t.user_id=$1 AND o.task_id=t.id AND o.operation_id=$2 AND o.state IN ('running','failed','canceled')`, owner, operation, state)
	if err != nil || state != "succeeded" {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE tasks t SET lifecycle_state='completed' WHERE user_id=$1 AND EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.task_id=t.id AND oc.operation_id=$2 AND oc.id=(SELECT latest.id FROM task_occurrences latest WHERE latest.task_id=t.id ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1))`, owner, operation)
	if err != nil {
		return err
	}
	return stampTaskProgress(ctx, tx, owner, operation, "")
}

func (s *Service) advanceCalendarWait(ctx context.Context, tx pgx.Tx, wait, kind string) error {
	if _, err := tx.Exec(ctx, `UPDATE run_waits SET wait_kind=$2 WHERE id=$1 AND state IN ('preparing','ready')`, wait, kind); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE runs r SET state=$2,version=version+1 FROM run_waits w WHERE w.id=$1 AND w.run_id=r.id
   AND w.state='ready' AND r.state IN ('waiting_approval','waiting_device','waiting_result') AND r.state<>$2`, wait, "waiting_"+kind)
	return err
}

func (s *Service) signalCalendarResult(ctx context.Context, tx pgx.Tx, owner, wait, state string) error {
	var signaled bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM resume_signals WHERE wait_id=$1)`, wait).Scan(&signaled); err != nil {
		return err
	}
	if signaled {
		return nil
	}
	decision := "denied"
	if state == "succeeded" {
		decision = "approved"
	}
	return s.runtime.SignalTx(ctx, tx, owner, wait, id(), decision)
}
