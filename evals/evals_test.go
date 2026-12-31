package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/arunav25/scheduler-agent/internal/llm"
)

// TestScenarios runs every scenario with the scripted model. It is the same
// code as `go run ./evals`.
func TestScenarios(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	var out bytes.Buffer
	env := map[string]string{"TEST_DATABASE_URL": url}
	if code := run(context.Background(), &out, nil, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
}

// countModel answers every call with 100 tokens of plain text.
type countModel struct{ calls atomic.Int32 }

func (m *countModel) Name() string { return "count" }
func (m *countModel) Complete(context.Context, llm.Request) (llm.Response, error) {
	m.calls.Add(1)
	return llm.Response{Message: llm.Message{Role: llm.Assistant, Text: "ok"}, Stop: llm.StopEndTurn, Usage: llm.Usage{InputTokens: 100}}, nil
}

func TestGates(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	for _, c := range []struct {
		name      string
		args      []string
		env       map[string]string
		needsDB   bool
		wantExit  int
		wantText  string
		wantCalls int32
	}{
		{"no database", nil, nil, false, 2, "", 0},
		{"live without key", []string{"-live"}, map[string]string{"TEST_DATABASE_URL": "x"}, false, 2, "", 0},
		{"live without -yes", []string{"-live"}, map[string]string{"ANTHROPIC_API_KEY": "k", "TEST_DATABASE_URL": "x"}, false, 2, "-yes", 0},
		{"token cap", []string{"-live", "-yes", "-n", "3", "-max-tokens", "150", "-only", "unclear-request"}, map[string]string{"ANTHROPIC_API_KEY": "k"}, true, 1, "token cap reached", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.needsDB {
				if dbURL == "" {
					t.Skip("TEST_DATABASE_URL is not set")
				}
				c.env["TEST_DATABASE_URL"] = dbURL
			}
			m := &countModel{}
			old := newModel
			newModel = func(string, string) llm.Model { return m }
			defer func() { newModel = old }()
			var out bytes.Buffer
			code := run(context.Background(), &out, c.args, func(k string) string { return c.env[k] })
			if code != c.wantExit || m.calls.Load() != c.wantCalls || !strings.Contains(out.String(), c.wantText) {
				t.Fatalf("exit %d, %d model calls, output:\n%s", code, m.calls.Load(), out.String())
			}
		})
	}
}
