package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "sk-test-not-a-real-key"

// fakeAPI is a local stand-in for the Messages API. It answers with the next
// canned response and records each request body.
type fakeAPI struct {
	mu     sync.Mutex
	bodies []map[string]any
	hdrs   []http.Header
	resp   []canned
}

type canned struct {
	status int
	header map[string]string
	body   string
}

func ok(stop, content string) canned {
	return canned{200, nil, `{"id":"msg_1","type":"message","role":"assistant","model":"m","stop_reason":"` + stop +
		`","content":` + content + `,"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":5,"cache_creation_input_tokens":3}}`}
}

func apiError(status int, hdr map[string]string, msg string) canned {
	return canned{status, hdr, `{"type":"error","error":{"type":"x","message":"` + msg + `"}}`}
}

func (f *fakeAPI) start(t *testing.T, resp ...canned) *Anthropic {
	t.Helper()
	f.resp = resp
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		f.mu.Lock()
		f.bodies, f.hdrs = append(f.bodies, body), append(f.hdrs, r.Header.Clone())
		c := f.resp[min(len(f.bodies)-1, len(f.resp)-1)]
		f.mu.Unlock()
		for k, v := range c.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		io.WriteString(w, c.body)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic(AnthropicConfig{APIKey: testKey, Model: "claude-test", BaseURL: srv.URL})
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

var tools = []ToolDef{{Name: "find_slots", Description: "Find slots.",
	Schema: json.RawMessage(`{"type":"object","properties":{"duration":{"type":"integer"}},"required":["duration"]}`)}}

func TestRoundTrip(t *testing.T) {
	// The saved reply holds an unknown field: it must go back exactly as saved.
	thinking := `{"type":"thinking","thinking":"hm","signature":"sig","unknown_field":{"a":1}}`
	var f fakeAPI
	m := f.start(t, ok("tool_use", `[`+thinking+`,{"type":"text","text":"Checking."},`+
		`{"type":"tool_use","id":"t1","name":"find_slots","input":{"duration":30}},`+
		`{"type":"tool_use","id":"t2","name":"list_events","input":{}}]`))
	resp, err := m.Complete(context.Background(), Request{System: "sys", MaxTokens: 100, Tools: tools, Messages: []Message{
		{Role: User, Text: "book it"},
		{Role: Assistant}, // an earlier empty or refused reply: no blocks, so the user messages around it merge
		{Role: User, Text: "please"},
		{Role: Assistant, Raw: json.RawMessage(`[` + thinking + `,{"type":"text","text":" "},{"type":"tool_use","id":"o1","name":"a","input":{}},{"type":"tool_use","id":"o2","name":"b","input":{}}]`)},
		{Role: Tool, ToolCallID: "o1", Text: `{"ok":1}`},
		{Role: Tool, ToolCallID: "o2", Text: `{"error":{"code":"x"}}`},
		{Role: User, Text: "and then?"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Stop != StopToolUse || resp.Message.Text != "Checking." || len(resp.Message.ToolCalls) != 2 ||
		resp.Message.ToolCalls[0].ID != "t1" || string(resp.Message.ToolCalls[0].Input) != `{"duration":30}` || resp.Message.ToolCalls[1].Name != "list_events" {
		t.Errorf("reply mapped wrong: %+v", resp)
	}
	if want := (Usage{11, 7, 5, 3}); resp.Usage != want || resp.Usage.Total() != 26 {
		t.Errorf("usage %+v", resp.Usage)
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(resp.Message.Raw, &raws); err != nil || len(raws) != 4 || !bytes.Contains(raws[0], []byte("unknown_field")) {
		t.Errorf("raw blocks not kept: %s", resp.Message.Raw)
	}

	b := f.bodies[0]
	if b["model"] != "claude-test" || b["max_tokens"] != 100.0 || b["cache_control"] == nil || b["output_config"].(map[string]any)["effort"] != "medium" {
		t.Errorf("request shape: %v", b)
	}
	for _, k := range []string{"thinking", "temperature", "tool_choice"} {
		if _, has := b[k]; has {
			t.Errorf("request sends %s", k)
		}
	}
	if tl := b["tools"].([]any)[0].(map[string]any); tl["name"] != "find_slots" || tl["input_schema"].(map[string]any)["required"].([]any)[0] != "duration" {
		t.Errorf("tools: %v", b["tools"])
	}
	msgs := b["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("%d messages, want user, assistant, one merged user: %v", len(msgs), msgs)
	}
	if first := msgs[0].(map[string]any)["content"].([]any); len(first) != 2 {
		t.Errorf("user messages around an empty reply did not merge: %v", first)
	}
	asst := msgs[1].(map[string]any)["content"].([]any)
	if len(asst) != 3 || asst[0].(map[string]any)["unknown_field"] == nil {
		t.Errorf("assistant blocks (blank text dropped, thinking as saved): %v", asst)
	}
	last := msgs[2].(map[string]any)["content"].([]any)
	if len(last) != 3 || last[0].(map[string]any)["tool_use_id"] != "o1" || last[0].(map[string]any)["is_error"] != nil ||
		last[1].(map[string]any)["tool_use_id"] != "o2" || last[1].(map[string]any)["is_error"] != true || last[2].(map[string]any)["text"] != "and then?" {
		t.Errorf("tool results: %v", last)
	}
	if f.hdrs[0].Get("Authorization") != "Bearer "+testKey {
		t.Errorf("credentials sent wrong: %v", f.hdrs[0])
	}
}

func TestOutcomesAreDistinct(t *testing.T) {
	tests := []struct {
		name string
		resp canned
		stop StopReason
		text string
	}{
		{"cut off", ok("max_tokens", `[{"type":"thinking","thinking":"x","signature":"s"}]`), StopMaxTokens, ""},
		{"refusal", ok("refusal", `[]`), StopRefusal, ""},
		{"empty", ok("end_turn", `[]`), StopEndTurn, ""},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			var f fakeAPI
			r, err := f.start(t, c.resp).Complete(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Text: "x"}}})
			if err != nil || r.Stop != c.stop || r.Message.Text != c.text || len(r.Message.ToolCalls) != 0 {
				t.Errorf("got %+v, %v", r, err)
			}
		})
	}
}

func TestRetries(t *testing.T) {
	req := Request{MaxTokens: 10, Messages: []Message{{Role: User, Text: "x"}}}
	slow := map[string]string{"Retry-After-Ms": "1"}
	var f fakeAPI
	m := f.start(t, apiError(429, slow, "slow down"), apiError(529, slow, "overloaded"), ok("end_turn", `[{"type":"text","text":"ok"}]`))
	if r, err := m.Complete(context.Background(), req); err != nil || r.Message.Text != "ok" || f.count() != 3 {
		t.Fatalf("429 then 529 then ok: %+v, %v, %d calls", r, err, f.count())
	}

}

func TestErrorsAreTypedAndKeyFree(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	// The server echoes the key in its message, as a bad proxy might.
	tests := []struct {
		status int
		kind   ErrKind
	}{{401, KindAuth}, {402, KindBilling}, {403, KindPermission}, {400, KindInvalid}}
	for _, c := range tests {
		var f fakeAPI
		hdr := map[string]string{"x-should-retry": "false", "request-id": "req_9"}
		_, err := f.start(t, apiError(c.status, hdr, "bad key "+testKey)).Complete(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Text: "x"}}})
		var le *Error
		if !errors.As(err, &le) || le.Kind != c.kind || le.Status != c.status || le.RequestID != "req_9" {
			t.Errorf("status %d: err = %#v", c.status, err)
			continue
		}
		if f.count() != 1 {
			t.Errorf("status %d: %d calls, want 1", c.status, f.count())
		}
		if strings.Contains(err.Error(), testKey) || strings.Contains(le.UserMessage(), testKey) {
			t.Errorf("status %d: the key is in the error", c.status)
		}
	}
	if strings.Contains(logs.String(), testKey) {
		t.Error("the key is in the log")
	}
}

func TestNoOtherCredentialOrAddress(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "token-from-env")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_API_KEY", "key-from-env")
	var f fakeAPI
	m := f.start(t, ok("end_turn", `[{"type":"text","text":"ok"}]`))
	if _, err := m.Complete(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Text: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if h := f.hdrs[0]; h.Get("Authorization") != "Bearer "+testKey {
		t.Errorf("headers: %v", h)
	}
}

func TestCancel(t *testing.T) {
	req := Request{MaxTokens: 10, Messages: []Message{{Role: User, Text: "x"}}}
	t.Run("during the call", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // the server sees a closed connection after the body is read
			close(started)
			<-r.Context().Done()
		}))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-started; cancel() }()
		_, err := NewAnthropic(AnthropicConfig{APIKey: testKey, BaseURL: srv.URL}).Complete(ctx, req)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("during the wait between tries", func(t *testing.T) {
		var f fakeAPI
		m := f.start(t, apiError(429, map[string]string{"Retry-After": "30"}, "slow down"))
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		began := time.Now()
		_, err := m.Complete(ctx, req)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 5*time.Second || f.count() != 1 {
			t.Errorf("err = %v after %v and %d calls", err, time.Since(began), f.count())
		}
	})
}
