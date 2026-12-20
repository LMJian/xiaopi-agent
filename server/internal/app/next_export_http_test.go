package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"personal-agent/server/internal/testutil"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/auth"
)

func TestNextMemoryExportHTTP(t *testing.T) {
	database := os.Getenv("TEST_DATABASE_URL")
	if database == "" {
		t.Skip("requires isolated PostgreSQL fixture")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := pgxpool.New(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	identity := auth.New(pool)
	email := uuid.NewString() + "@example.invalid"
	if _, err = testutil.CreateAccount(ctx, identity.Pool, email); err != nil {
		t.Fatal(err)
	}
	login, err := testutil.SignIn(ctx, identity.Pool, email)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, address, pool, []byte("01234567890123456789012345678901"), testutil.Apple().Provider())
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("service shutdown timed out")
		}
	}()
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	for end := time.Now().Add(5 * time.Second); ; {
		response, err := client.Get("http://" + address + "/readyz")
		if err == nil {
			var ready struct {
				Version int `json:"schema_version"`
			}
			decodeError := json.NewDecoder(response.Body).Decode(&ready)
			response.Body.Close()
			if response.StatusCode == 200 && decodeError == nil {
				var applied int
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&applied); err != nil {
					t.Fatal(err)
				}
				if ready.Version != applied {
					t.Fatalf("readyz schema version = %d, applied migrations = %d", ready.Version, applied)
				}
				break
			}
		}
		if time.Now().After(end) {
			t.Fatal("production service did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "http://"+address+"/v1/memories/export", bytes.NewBufferString(`{"memory_ids":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+login["access_token"].(string))
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 262145))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Content-Type") != "text/markdown; charset=utf-8" || response.Header.Get("Content-Disposition") != `attachment; filename="xiaopi-memories.md"` || !strings.Contains(string(body), "共 0 条") {
		t.Fatal("actual export HTTP response violated file contract")
	}
}
