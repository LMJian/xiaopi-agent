package product

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"personal-agent/server/internal/agent"
)

type streamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content string `json:"content"`
			Calls   []struct {
				Index    int                 `json:"index"`
				ID       string              `json:"id"`
				Type     string              `json:"type"`
				Function schema.FunctionCall `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
}

func readModelStream(ctx context.Context, input io.Reader, w *draftWriter) (*schema.Message, error) {
	scanner := bufio.NewScanner(io.LimitReader(input, 4<<20))
	scanner.Buffer(make([]byte, 4096), 65536)
	var text, pending strings.Builder
	var call schema.ToolCall
	var finish string
	var usage *schema.TokenUsage
	lastWrite := time.Time{}
	done := false
	for scanner.Scan() {
		line := scanner.Bytes()
		if !strings.HasPrefix(string(line), "data:") {
			continue
		}
		data := strings.TrimSpace(string(line[5:]))
		if data == "[DONE]" {
			done = true
			break
		}
		var chunk streamChunk
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) > 1 {
			return nil, agent.ErrUncertain
		}
		if chunk.Usage != nil {
			if chunk.Usage.Prompt < 0 || chunk.Usage.Completion < 0 {
				return nil, agent.ErrUncertain
			}
			usage = &schema.TokenUsage{PromptTokens: chunk.Usage.Prompt, CompletionTokens: chunk.Usage.Completion,
				TotalTokens: chunk.Usage.Prompt + chunk.Usage.Completion}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		c := chunk.Choices[0]
		if c.Index != 0 || len(c.Delta.Calls) > 1 || text.Len()+len(c.Delta.Content) > 32768 {
			return nil, agent.ErrUncertain
		}
		if len(c.Delta.Calls) == 1 {
			part := c.Delta.Calls[0]
			if part.Index != 0 || (call.ID != "" && part.ID != "" && call.ID != part.ID) ||
				len(call.Function.Arguments)+len(part.Function.Arguments) > 32768 || len(call.Function.Name)+len(part.Function.Name) > 128 {
				return nil, agent.ErrUncertain
			}
			if part.ID != "" {
				call.ID = part.ID
			}
			if part.Type != "" {
				call.Type = part.Type
			}
			call.Function.Name += part.Function.Name
			call.Function.Arguments += part.Function.Arguments
			pending.Reset()
		}
		if c.Delta.Content != "" {
			text.WriteString(c.Delta.Content)
			if call.ID == "" && call.Function.Name == "" {
				pending.WriteString(c.Delta.Content)
				if time.Since(lastWrite) > 300*time.Millisecond && strings.TrimSpace(pending.String()) != "" {
					if err := w.append(ctx, pending.String()); err != nil {
						return nil, err
					}
					lastWrite = time.Now()
					pending.Reset()
				}
			}
		}
		if c.FinishReason != "" {
			finish = c.FinishReason
		}
	}
	if scanner.Err() != nil || !done || usage == nil {
		return nil, agent.ErrUncertain
	}
	var tools []schema.ToolCall
	final := strings.TrimSpace(text.String())
	switch finish {
	case "stop":
		if final == "" || call.ID != "" || call.Function.Name != "" {
			return nil, agent.ErrUncertain
		}
		if err := w.append(ctx, pending.String()); err != nil {
			return nil, err
		}
	case "tool_calls":
		if call.ID == "" || call.Type != "function" || call.Function.Name == "" || !json.Valid([]byte(call.Function.Arguments)) {
			return nil, agent.ErrUncertain
		}
		tools = []schema.ToolCall{call}
		if err := w.reset(ctx); err != nil {
			return nil, err
		}
	default:
		return nil, agent.ErrUncertain
	}
	result := schema.AssistantMessage(final, tools)
	result.ResponseMeta = &schema.ResponseMeta{Usage: usage}
	return result, nil
}
