// Recovery is a local feasibility experiment, not an authenticated business API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"personal-agent/server/internal/checkpoint"
	"personal-agent/server/internal/config"
	"personal-agent/server/internal/store"
	"time"
)

// DeterministicModel substitutes only the external LLM; Runner, tool interruption and persistence are real.
type DeterministicModel struct{}

func (m *DeterministicModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	for _, v := range input {
		if v.Role == schema.Tool {
			if v.Content != "confirmed:stretch" {
				return nil, fmt.Errorf("unexpected tool result")
			}
			return schema.AssistantMessage("Recovery completed: stretch", nil), nil
		}
	}
	return schema.AssistantMessage("", []schema.ToolCall{{ID: "read-only-call-1", Type: "function", Function: schema.FunctionCall{Name: "confirm_readonly", Arguments: `{"action":"stretch"}`}}}), nil
}
func (m *DeterministicModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	v, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{v}), nil
}

type ConfirmTool struct {
	pool  *pgxpool.Pool
	runID string
}

func (t *ConfirmTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "confirm_readonly", Desc: "Read-only approval experiment", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{"action": {Type: schema.String, Required: true}})}, nil
}
func (t *ConfirmTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	resumed, has, state := tool.GetInterruptState[string](ctx)
	if !resumed {
		return "", tool.StatefulInterrupt(ctx, "approval required", args)
	}
	target, hasData, answer := tool.GetResumeContext[string](ctx)
	if !has || !target || !hasData || answer != "approved" {
		return "", errors.New("approval missing or denied")
	}
	if state != `{"action":"stretch"}` || args != state {
		return "", errors.New("restored tool arguments changed")
	}
	if _, err := t.pool.Exec(ctx, "UPDATE recovery_experiment SET tool_calls=tool_calls+1 WHERE run_id=$1", t.runID); err != nil {
		return "", err
	}
	return "confirmed:stretch", nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) == 2 && os.Args[1] == "live" {
		return live()
	}
	if len(os.Args) != 3 {
		return fmt.Errorf("usage: recovery start|resume RUN_ID or recovery live")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	runID := os.Args[2]
	cp, err := checkpoint.New(pool, cfg.DataKey, "synthetic-m0-user", runID)
	if err != nil {
		return err
	}
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "m0_readonly", Description: "Persistent interruption feasibility", Model: &DeterministicModel{}, MaxIterations: 3, ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{&ConfirmTool{pool: pool, runID: runID}}}}})
	if err != nil {
		return err
	}
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: agent, CheckPointStore: cp})
	var iter *adk.AsyncIterator[*adk.AgentEvent]
	switch os.Args[1] {
	case "start":
		if _, err = pool.Exec(ctx, "INSERT INTO recovery_experiment(run_id,state) VALUES($1,'running')", runID); err != nil {
			return err
		}
		iter = runner.Run(ctx, []*schema.Message{schema.UserMessage("Confirm the synthetic stretch action")}, adk.WithCheckPointID("interrupt-1"))
	case "resume":
		tag, err := pool.Exec(ctx, "UPDATE recovery_experiment SET state='resuming' WHERE run_id=$1 AND state='interrupted'", runID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			var state, answer string
			var calls int
			err = pool.QueryRow(ctx, "SELECT state,answer,tool_calls FROM recovery_experiment WHERE run_id=$1", runID).Scan(&state, &answer, &calls)
			if err != nil {
				return err
			}
			if state != "completed" {
				return errors.New("experiment not ready; ambiguous execution is not retried")
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"state": state, "answer": answer, "tool_calls": calls, "replayed": true, "pid": os.Getpid()})
		}
		var interruptID string
		if err = pool.QueryRow(ctx, "SELECT interrupt_id FROM recovery_experiment WHERE run_id=$1", runID).Scan(&interruptID); err != nil {
			return err
		}
		iter, err = runner.ResumeWithParams(ctx, "interrupt-1", &adk.ResumeParams{Targets: map[string]any{interruptID: "approved"}})
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown experiment mode")
	}
	interrupted := false
	interruptID := ""
	answer := ""
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			return event.Err
		}
		if event.Action != nil && event.Action.Interrupted != nil {
			interrupted = true
			if len(event.Action.Interrupted.InterruptContexts) != 1 {
				return errors.New("expected exactly one interrupt")
			}
			interruptID = event.Action.Interrupted.InterruptContexts[0].ID
		}
		if event.Output != nil && event.Output.MessageOutput != nil {
			msg, e := event.Output.MessageOutput.GetMessage()
			if e != nil {
				return e
			}
			if msg != nil && msg.Role == schema.Assistant && len(msg.ToolCalls) == 0 {
				answer = msg.Content
			}
		}
	}
	if interrupted {
		if _, exists, err := cp.Get(ctx, "interrupt-1"); err != nil || !exists {
			return fmt.Errorf("checkpoint not durably saved: %v", err)
		}
		_, err = pool.Exec(ctx, "UPDATE recovery_experiment SET state='interrupted',interrupt_id=$2 WHERE run_id=$1", runID, interruptID)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"state": "interrupted", "pid": os.Getpid()})
	}
	if answer != "Recovery completed: stretch" {
		return fmt.Errorf("missing final assistant result: %q", answer)
	}
	_, err = pool.Exec(ctx, "UPDATE recovery_experiment SET state='completed',answer=$2 WHERE run_id=$1", runID, answer)
	if err != nil {
		return err
	}
	var calls int
	if err = pool.QueryRow(ctx, "SELECT tool_calls FROM recovery_experiment WHERE run_id=$1", runID).Scan(&calls); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"state": "completed", "answer": answer, "tool_calls": calls, "pid": os.Getpid()})
}
