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
	return &schema.ToolInfo{Name: "calendar_create", Desc: "Collect explicit user details for a calendar draft. Use continue when the user adds to a pending draft, otherwise use new. Provide only fields from the current user message. The registered iPhone shows the final event for explicit approval.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"mode":        {Type: schema.String, Required: true, Enum: []string{"new", "continue"}},
			"title":       {Type: schema.String, Desc: "Event title as supplied by the user"},
			"start_local": {Type: schema.String, Desc: "Explicit local ISO 8601 or RFC 3339 start"},
			"end_local":   {Type: schema.String, Desc: "Explicit local ISO 8601 or RFC 3339 end"},
			"time_zone":   {Type: schema.String, Desc: "Explicit IANA time zone"},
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
	var proposal any
	if mode == "revise" {
		args, err := t.s.revisedCalendarArguments(ctx, t.lease, t.input, t.inputCreated)
		if err != nil {
			return "", err
		}
		if !args.valid() {
			return `{"status":"needs_input","missing_fields":["start_local","end_local","time_zone"],"invalid_fields":[]}`, nil
		}
		proposal = args
	} else {
		var input calendarInput
		if json.Unmarshal([]byte(raw), &input) != nil || (input.Mode != "new" && input.Mode != "continue") {
			jobs.Observe(ctx, "calendar_proposal_rejected", "reason", "invalid_calendar_input")
			return `{"status":"invalid_tool_input","expected_mode":["new","continue"]}`, nil
		}
		draft, response, err := t.s.collectCalendarProposal(ctx, t.lease, input, t.input, t.inputCreated)
		if err != nil || response != "" {
			return response, err
		}
		proposal = draft
	}
	op, err := t.s.proposeAction(ctx, t.lease, t.wait, "calendar.create", proposal)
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
	return &schema.ToolInfo{Name: "condition_reminder", Desc: "Propose a reminder for explicit confirmation. Specify exactly one of timed, workout, sleep, departure, or steps/home arrival.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"instruction":      {Type: schema.String, Required: true, Desc: "Exact reminder text that will be shown to the user"},
			"daily_steps":      {Type: schema.Integer, Desc: "Minimum daily steps. Omit unless requested."},
			"enter_home":       {Type: schema.Boolean, Desc: "Require entering the user-configured home area. Combine with steps only if requested."},
			"leave_place":      {Type: schema.String, Desc: "Only for departure from a configured area. Use home or work."},
			"first_fire_at_ms": {Type: schema.Integer, Desc: "First scheduled date and time in Unix epoch milliseconds. Set only for timed reminders."},
			"recurrence":       {Type: schema.String, Desc: "For timed reminders, once, daily, weekdays (Monday to Friday), or weekly (selected days)."},
			"week_days":        {Type: schema.Array, ElemInfo: &schema.ParameterInfo{Type: schema.Integer}, Desc: "Only for weekly. Sorted unique weekdays, Monday 1 to Sunday 7. First scheduled date must be selected."},
			"workout_activity": {Type: schema.String, Desc: "For a workout completion reminder, set any, running, walking or cycling."},
			"sleep_completed":  {Type: schema.Boolean, Desc: "Set true for a completed main sleep reminder."},
			"time_zone":        {Type: schema.String, Required: true, Desc: "Explicit IANA time zone"},
			"expires_at_ms":    {Type: schema.Integer, Required: true, Desc: "User-approved deadline as Unix epoch milliseconds"},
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
		return "The user confirmed the reminder and it is saved. The task screen shows the next time or the device condition status.", nil
	}
	var used bool
	if err := t.s.pool.QueryRow(ctx, `SELECT state='consumed' FROM run_waits WHERE id=$1 AND run_id=$2`, t.wait, t.lease.RunID).Scan(&used); err != nil {
		return "", err
	}
	if used {
		return "This turn already handled an action. Ask for a new request to create another reminder.", nil
	}
	var in struct {
		Text       string `json:"instruction"`
		Steps      int64  `json:"daily_steps"`
		Home       bool   `json:"enter_home"`
		Leave      string `json:"leave_place"`
		Zone       string `json:"time_zone"`
		End        int64  `json:"expires_at_ms"`
		First      int64  `json:"first_fire_at_ms"`
		Recurrence string `json:"recurrence"`
		WeekDays   []int  `json:"week_days"`
		Workout    string `json:"workout_activity"`
		Sleep      bool   `json:"sleep_completed"`
	}
	if json.Unmarshal([]byte(raw), &in) != nil {
		return "Clarify the reminder and its expiry before proposing it.", nil
	}
	timed := in.First != 0 || in.Recurrence != "" || in.WeekDays != nil
	triggers := 0
	for _, active := range []bool{timed, in.Steps != 0 || in.Home, in.Leave != "", in.Workout != "", in.Sleep} {
		if active {
			triggers++
		}
	}
	if triggers != 1 {
		return "Ask which trigger the user wants for this reminder.", nil
	}
	spec := CreateTask{Kind: "event", Goal: "notify", Instruction: in.Text, Expires: in.End}
	if timed {
		spec.Kind = "scheduled"
		spec.Schedule = &ScheduleInput{Zone: in.Zone, First: in.First, Recurrence: in.Recurrence, WeekDays: in.WeekDays}
	} else {
		rule := &Rule{Op: "all"}
		rule.Window.Kind, rule.Window.Zone = "local_day", in.Zone
		rule.Emit.Kind, rule.Emit.New = "once_per_window", "recheck"
		if in.Leave != "" {
			rule.Window.Kind, rule.Emit.New = "completion", "future_only"
			rule.Conditions = []Condition{{ID: "leave", Kind: "location.exited", Place: in.Leave}}
		} else if in.Workout != "" {
			rule.Window.Kind, rule.Emit.New = "completion", "future_only"
			rule.Conditions = []Condition{{ID: "workout", Kind: "health.workout.completed", Activity: in.Workout}}
		} else if in.Sleep {
			rule.Emit.New = "future_only"
			rule.Conditions = []Condition{{ID: "sleep", Kind: "health.sleep.completed"}}
		} else {
			if in.Steps != 0 {
				rule.Conditions = append(rule.Conditions, Condition{ID: "steps", Kind: "health.daily_steps", Operator: "gte", Value: in.Steps})
			}
			if in.Home {
				rule.Conditions = append(rule.Conditions, Condition{ID: "home", Kind: "location.entered", Place: "home"})
			}
		}
		spec.Rule = rule
	}
	if spec.validate() != nil {
		return "Clarify the missing or invalid trigger, first occurrence, recurrence, time zone or end date.", nil
	}
	op, err := t.s.proposeAction(ctx, t.lease, t.wait, "task.create", spec)
	if err != nil {
		return "", err
	}
	return "", tool.StatefulInterrupt(ctx, "condition reminder awaiting user confirmation", op)
}
