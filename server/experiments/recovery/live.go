package main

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
	"strings"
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
	return schema.AssistantMessage(result.Choices[0].Message.Content, nil), nil
}
func (m *liveModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, e := m.Generate(ctx, input, opts...)
	if e != nil {
		return nil, e
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}
func live() error {
	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		return errors.New("DEEPSEEK_API_KEY required; no real model verification executed")
	}
	name := os.Getenv("MODEL_NAME")
	if name == "" {
		name = "deepseek-flash"
	}
	if name != "deepseek-flash" {
		return errors.New("M0 live model must be deepseek-flash")
	}
	m := &liveModel{key: key, name: name}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	agent, e := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "m0_live_smoke", Description: "Synthetic bounded live verification", Model: m, MaxIterations: 1})
	if e != nil {
		return e
	}
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: agent})
	iter := runner.Run(ctx, []*schema.Message{schema.UserMessage("Return exactly M0_OK. No punctuation, explanation, tools, or additional text.")})
	answer := ""
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			return event.Err
		}
		if event.Output != nil && event.Output.MessageOutput != nil {
			msg, err := event.Output.MessageOutput.GetMessage()
			if err != nil {
				return err
			}
			if msg != nil && msg.Role == schema.Assistant {
				answer = msg.Content
			}
		}
	}
	if strings.TrimSpace(answer) != "M0_OK" {
		return errors.New("live model failed independent M0_OK oracle; output omitted")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": "deepseek", "requested_model": name, "response_model": m.responseModel, "calls": m.calls, "prompt_tokens": m.promptTokens, "completion_tokens": m.completionTokens, "oracle": "M0_OK", "passed": true})
}
