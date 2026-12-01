package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"io"
	"net/http"
	"os"
	"personal-agent/server/internal/agent"
	"strings"
	"testing"
	"time"
)

// This bounded M0 adapter supports text-only, non-streaming calls. It is not a generic production provider.
type liveModel struct {
	key, name, responseModel              string
	promptTokens, completionTokens, calls int
}

func (m *liveModel) Generate(ctx context.Context, messages []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if m.calls != 0 {
		return nil, errors.New("M0 live call budget exhausted")
	}
	m.calls++
	input := make([]map[string]string, 0, len(messages))
	for _, msg := range messages {
		input = append(input, map[string]string{"role": string(msg.Role), "content": msg.Content})
	}
	body, err := json.Marshal(map[string]any{"model": m.name, "messages": input, "stream": false, "max_tokens": 32, "thinking": map[string]string{"type": "disabled"}})
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "https://api.deepseek.com/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+m.key)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("model redirect refused") }}
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("DeepSeek request failed; credentials and request body omitted")
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, fmt.Errorf("DeepSeek HTTP %d; response body omitted", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil {
		return nil, errors.New("model response read failed")
	}
	if len(data) > 65536 {
		return nil, errors.New("model response exceeds 64 KiB")
	}
	var result struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &result) != nil || len(result.Choices) != 1 {
		return nil, errors.New("invalid model response")
	}
	if result.Choices[0].FinishReason != "stop" {
		return nil, errors.New("model did not complete normally")
	}
	m.responseModel = result.Model
	m.promptTokens = result.Usage.Prompt
	m.completionTokens = result.Usage.Completion
	out := schema.AssistantMessage(result.Choices[0].Message.Content, nil)
	out.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: result.Usage.Prompt, CompletionTokens: result.Usage.Completion, TotalTokens: result.Usage.Prompt + result.Usage.Completion}}
	return out, nil
}
func (m *liveModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, e := m.Generate(ctx, input, opts...)
	if e != nil {
		return nil, e
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}
func TestLiveBudget(t *testing.T) {
	if os.Getenv("M0_LIVE") != "1" {
		t.Skip("separate explicit personal provider check")
	}
	_, r, p := setup(t)
	rid := create(t, r, p, spec("live"))
	l := claim(t, r, "agent-shared")
	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		t.Fatal("personal key required")
	}
	m := &liveModel{key: key, name: "deepseek-flash"}
	bm := &agent.BudgetedModel{Runtime: r, Lease: l, Inner: m, ModelID: "deepseek-flash", Pricing: agent.Pricing{Version: "test-v1", InputRate: 1000000, OutputRate: 1000000, MaxOutput: 32}}
	liveCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	sdk, e := adk.NewChatModelAgent(liveCtx, &adk.ChatModelAgentConfig{Name: "m0_live", Description: "synthetic bounded", Model: bm, MaxIterations: 1})
	require(t, e)
	runner := adk.NewRunner(liveCtx, adk.RunnerConfig{Agent: sdk})
	it := runner.Run(liveCtx, []*schema.Message{schema.UserMessage("Return exactly M0_OK. No punctuation, explanation, tools, or additional text.")})
	answer := ""
	for {
		event, ok := it.Next()
		if !ok {
			break
		}
		require(t, event.Err)
		if event.Output != nil && event.Output.MessageOutput != nil {
			v, e := event.Output.MessageOutput.GetMessage()
			require(t, e)
			if v != nil {
				answer = v.Content
			}
		}
	}
	if strings.TrimSpace(answer) != "M0_OK" || m.calls != 1 || m.completionTokens > 32 {
		t.Fatal("live independent oracle failed; body omitted")
	}
	require(t, r.Finish(ctx, l, []byte("M0_OK"), nil))
	if count(t, "SELECT count(*) FROM budgets b JOIN runs r ON r.budget_id=b.id WHERE r.id=$1 AND b.steps_used=1 AND b.reserved_cost=0 AND b.used_cost=$2", rid, m.promptTokens+m.completionTokens) != 1 {
		t.Fatal("live usage not settled")
	}
	data, _ := json.Marshal(map[string]any{"provider": "deepseek", "model": m.responseModel, "calls": m.calls, "prompt_tokens": m.promptTokens, "completion_tokens": m.completionTokens, "oracle": "M0_OK", "budget_settled": true, "rates": "synthetic test rates, not billing"})
	fmt.Println("LIVE_BUDGET " + string(data))
}
