package config

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u:p@127.0.0.1:5432/db")
	t.Setenv("APP_DATA_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("HTTP_ADDR", "")
	if _, e := Load(); e != nil {
		t.Fatal(e)
	}
	t.Setenv("APP_DATA_KEY", "secret")
	if _, e := Load(); e == nil || strings.Contains(e.Error(), "secret") {
		t.Fatal("missing validation or leaked secret")
	}
	t.Setenv("DATABASE_URL", "https://example.com")
	if _, e := Load(); e == nil {
		t.Fatal("invalid database accepted")
	}
}
