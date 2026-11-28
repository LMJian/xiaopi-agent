package main

import (
	"context"
	"github.com/cloudwego/eino/schema"
	"strings"
	"testing"
)

func TestCanceledLiveRequestReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := &liveModel{key: "not-a-real-credential", name: "deepseek-flash"}
	output, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("synthetic")})
	if err == nil || output != nil {
		t.Fatal("canceled dependency was converted to a successful/empty response")
	}
	if strings.Contains(err.Error(), m.key) {
		t.Fatal("credential leaked")
	}
	// The per-experiment request cap prevents any automatic second request.
	if _, err = m.Generate(context.Background(), nil); err == nil {
		t.Fatal("second request was not bounded")
	}
}
