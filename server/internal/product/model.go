package product

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/jobs"
)

var ErrModelUnavailable = errors.New("model is not configured")

type provider struct {
	name         string
	key          string
	pricing      agent.Pricing
	maxCost      int64
	http         *http.Client
	draftEnabled bool
	draft        *draftWriter
}

func configuredProvider() *provider {
	key := os.Getenv("DEEPSEEK_API_KEY")
	name := os.Getenv("MODEL_NAME")
	if name == "" {
		name = "deepseek-flash"
	}
	if name != "deepseek-flash" && name != "deepseek-v4-pro" {
		return nil
	}
	input, e1 := strconv.ParseInt(os.Getenv("MODEL_INPUT_MICRO_USD_PER_MTOK"), 10, 64)
	output, e2 := strconv.ParseInt(os.Getenv("MODEL_OUTPUT_MICRO_USD_PER_MTOK"), 10, 64)
	budget, e3 := strconv.ParseInt(os.Getenv("MODEL_RUN_BUDGET_MICRO_USD"), 10, 64)
	if key == "" || e1 != nil || e2 != nil || e3 != nil || input <= 0 || output <= 0 || input > 10_000_000_000 || output > 10_000_000_000 || budget <= 0 || budget > 1_000_000_000_000 {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &provider{name: name, key: key, draftEnabled: true, pricing: agent.Pricing{InputRate: input, OutputRate: output, MaxOutput: 768}, maxCost: budget,
		http: &http.Client{Transport: transport, Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (p *provider) encodeRequest(input []*schema.Message, opts ...model.Option) ([]byte, error) {
	messages := make([]Object, 0, len(input))
	for _, m := range input {
		if m == nil || !(m.Role == schema.System || m.Role == schema.User || m.Role == schema.Assistant || m.Role == schema.Tool) {
			return nil, errors.New("unsupported model input")
		}
		wire := Object{"role": m.Role, "content": m.Content}
		if m.Role == schema.Tool {
			wire["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			calls := make([]Object, 0, len(m.ToolCalls))
			for _, call := range m.ToolCalls {
				calls = append(calls, Object{"type": "function", "id": call.ID, "function": Object{"name": call.Function.Name, "arguments": call.Function.Arguments}})
			}
			wire["tool_calls"] = calls
		}
		messages = append(messages, wire)
	}
	request := Object{"model": p.name, "messages": messages, "stream": false, "max_tokens": p.pricing.MaxOutput, "thinking": Object{"type": "disabled"}}
	if p.draft != nil {
		request["stream"] = true
		request["stream_options"] = Object{"include_usage": true}
	}
	options := model.GetCommonOptions(nil, opts...)
	if len(options.Tools) > 0 {
		tools := make([]Object, 0, len(options.Tools))
		for _, tool := range options.Tools {
			schema, err := tool.ParamsOneOf.ToJSONSchema()
			if err != nil {
				return nil, err
			}
			tools = append(tools, Object{"type": "function", "function": Object{"name": tool.Name, "description": tool.Desc, "parameters": schema}})
		}
		request["tools"] = tools
		request["parallel_tool_calls"] = false
	}
	return json.Marshal(request)
}

func (p *provider) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (message *schema.Message, resultErr error) {
	body, err := p.encodeRequest(input, opts...)
	if err != nil {
		return nil, err
	}
	if len(body) > 64*1024 {
		return nil, errors.New("model request exceeds 64 KiB")
	}
	if p.draft != nil {
		if err = p.draft.reset(ctx); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.deepseek.com/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.key)
	started := time.Now()
	round := 1
	for _, message := range input {
		if message.Role == schema.Tool {
			round++
		}
	}
	jobs.Observe(ctx, "model_started", "round", round, "request_bytes", len(body))
	defer func() {
		outcome := "succeeded"
		if resultErr != nil {
			outcome = "failed"
		}
		jobs.Observe(ctx, "model_finished", "round", round, "result", outcome, "elapsed_ms", time.Since(started).Milliseconds())
	}()
	response, err := p.http.Do(req)
	if err != nil {
		return nil, errors.New("model request unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("model rejected request")
	}
	if p.draft != nil {
		return readModelStream(ctx, response.Body, p.draft)
	}
	var output struct {
		Choices []struct {
			Message struct {
				Content   string            `json:"content"`
				ToolCalls []schema.ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &output) != nil || len(output.Choices) != 1 || output.Usage == nil || (output.Choices[0].FinishReason != "stop" && output.Choices[0].FinishReason != "tool_calls") {
		return nil, agent.ErrUncertain
	}
	text := strings.TrimSpace(output.Choices[0].Message.Content)
	calls := output.Choices[0].Message.ToolCalls
	if len(calls) > 1 || (text == "" && len(calls) == 0) {
		return nil, agent.ErrUncertain
	}
	v := schema.AssistantMessage(text, calls)
	v.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{
		PromptTokens: output.Usage.Prompt, CompletionTokens: output.Usage.Completion, TotalTokens: output.Usage.Prompt + output.Usage.Completion,
	}}
	return v, nil
}

func (p *provider) Stream(ctx context.Context, input []*schema.Message, options ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m, err := p.Generate(ctx, input, options...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{m}), nil
}
