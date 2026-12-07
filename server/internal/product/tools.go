package product

import (
	"context"
	"encoding/json"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/jobs"
)

type calendarTool struct {
	s            *Service
	lease        jobs.Lease
	wait         string
	input        string
	inputCreated time.Time
}

func (t *calendarTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "calendar_create", Desc: "Propose a calendar event for explicit user approval on the registered phone. Provide the title. The service reads the date, times, and time zone from the current user message.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"title": {Type: schema.String, Required: true, Desc: "Event title"},
		})}, nil
}

func (t *calendarTool) InvokableRun(ctx context.Context, raw string, _ ...tool.Option) (string, error) {
	resumed, exists, operation := tool.GetInterruptState[string](ctx)
	if resumed && exists {
		decision, err := t.s.runtime.WaitDecision(ctx, t.lease, t.wait)
		if err != nil {
			return "", err
		}
		snapshot, err := withTx(ctx, t.s.pool, func(tx pgx.Tx) (Operation, error) {
			return t.s.operation(ctx, tx, t.lease.UserID, operation)
		})
		if err != nil {
			return "", err
		}
		if snapshot.Disputed || snapshot.State == "unknown" {
			return "The device outcome is unknown. Ask the user to verify their calendar.", nil
		}
		if decision != "approved" || snapshot.State != "succeeded" {
			return "No successful calendar creation was reported.", nil
		}
		if snapshot.Provenance == "user_confirmed" {
			return "The user checked the calendar and confirmed that the event was written.", nil
		}
		return "The registered device verified that it wrote the requested calendar event.", nil
	}
	// This MVP allows one external write attempt per run.
	var consumed bool
	if err := t.s.pool.QueryRow(ctx, `SELECT state='consumed' FROM run_waits WHERE id=$1 AND run_id=$2`, t.wait, t.lease.RunID).Scan(&consumed); err != nil {
		return "", err
	}
	if consumed {
		return "A calendar operation was already handled in this turn. Ask the user for a new request for another event.", nil
	}
	mode, _, _, err := t.s.continuationInput(ctx, t.lease)
	if err != nil {
		return "", err
	}
	if mode == "review" {
		return "This is a read-only task review.", nil
	}
	var args CalendarArguments
	if mode == "revise" {
		args, err = t.s.revisedCalendarArguments(ctx, t.lease, t.input, t.inputCreated)
		if err != nil {
			return "", err
		}
	} else {
		var fields struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(raw), &fields) != nil {
			jobs.Observe(ctx, "calendar_proposal_rejected", "reason", "invalid_tool_title")
			return "No calendar proposal was created. If the current message gives a title, retry calendar_create with that title as a string.", nil
		}
		args.Title = fields.Title
		args.Start, args.End = calendarTimes(t.input, t.inputCreated)
	}
	if !args.valid() {
		jobs.Observe(ctx, "calendar_proposal_rejected", "reason", "invalid_event_details")
		return "No calendar proposal was created. Ask for the event title, date, start and end times, and time zone in the same message. A reply with only confirmation does not provide those details. Use a time range like 2030-04-05 09:00-10:00 Asia/Shanghai. If it crosses midnight, include the end date, as in 2030-04-05 23:00 to 2030-04-06 00:00 Asia/Shanghai. A range ending at midnight can also use 24:00 as its end time.", nil
	}
	op, err := t.s.proposeAction(ctx, t.lease, t.wait, "calendar.create", args)
	if err != nil {
		return "", err
	}
	return "", tool.StatefulInterrupt(ctx, "calendar operation awaiting approval and device result", op)
}

type reminderTool struct {
	s     *Service
	lease jobs.Lease
	wait  string
}

func (t *reminderTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "condition_reminder", Desc: "Propose an on-device reminder for explicit user confirmation. Ask for the missing threshold, time zone or deadline first.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"instruction":   {Type: schema.String, Required: true, Desc: "Exact reminder text that will be shown to the user"},
			"daily_steps":   {Type: schema.Integer, Desc: "Minimum daily steps. Omit unless requested."},
			"enter_home":    {Type: schema.Boolean, Desc: "Require entering the user-configured home area. Combine with steps only if requested."},
			"time_zone":     {Type: schema.String, Required: true, Desc: "Explicit IANA time zone"},
			"expires_at_ms": {Type: schema.Integer, Required: true, Desc: "User-approved deadline as Unix epoch milliseconds"},
		})}, nil
}
func (t *reminderTool) InvokableRun(ctx context.Context, raw string, _ ...tool.Option) (string, error) {
	resumed, exists, operation := tool.GetInterruptState[string](ctx)
	if resumed && exists {
		if _, err := t.s.runtime.WaitDecision(ctx, t.lease, t.wait); err != nil {
			return "", err
		}
		result, err := withTx(ctx, t.s.pool, func(tx pgx.Tx) (Operation, error) {
			return t.s.operation(ctx, tx, t.lease.UserID, operation)
		})
		if err != nil {
			return "", err
		}
		if result.State != "succeeded" {
			return "The request was not approved. No reminder was created.", nil
		}
		return "The user confirmed the reminder and it is saved. Its phone listener is pending device installation and permission confirmation.", nil
	}
	var used bool
	if err := t.s.pool.QueryRow(ctx, `SELECT state='consumed' FROM run_waits WHERE id=$1 AND run_id=$2`, t.wait, t.lease.RunID).Scan(&used); err != nil {
		return "", err
	}
	if used {
		return "This turn already handled an action. Ask for a new request to create another reminder.", nil
	}
	var in struct {
		Text  string `json:"instruction"`
		Steps int64  `json:"daily_steps"`
		Home  bool   `json:"enter_home"`
		Zone  string `json:"time_zone"`
		End   int64  `json:"expires_at_ms"`
	}
	if json.Unmarshal([]byte(raw), &in) != nil {
		return "Clarify the reminder and its expiry before proposing it.", nil
	}
	rule := &Rule{Op: "all"}
	rule.Window.Kind, rule.Window.Zone = "local_day", in.Zone
	rule.Emit.Kind, rule.Emit.New = "once_per_window", "recheck"
	if in.Steps != 0 {
		rule.Conditions = append(rule.Conditions, Condition{ID: "steps", Kind: "health.daily_steps", Operator: "gte", Value: in.Steps})
	}
	if in.Home {
		rule.Conditions = append(rule.Conditions, Condition{ID: "home", Kind: "location.entered", Place: "home"})
	}
	spec := CreateTask{Kind: "event", Goal: "notify", Instruction: in.Text, Expires: in.End, Rule: rule}
	if spec.validate() != nil {
		return "Clarify the reminder conditions, time zone and expiration date.", nil
	}
	op, err := t.s.proposeAction(ctx, t.lease, t.wait, "task.create", spec)
	if err != nil {
		return "", err
	}
	return "", tool.StatefulInterrupt(ctx, "condition reminder awaiting user confirmation", op)
}
