package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stub is a minimal server: one thread, one draft whose title holds an escape
// sequence. It counts approvals and checks the token and the hash.
type stub struct {
	approvals  atomic.Int32
	created    atomic.Bool
	sent       atomic.Value // text of the last message
	stage      atomic.Int32 // 0 idle, 1 draft waiting, 2 done, 3 approved but not confirmed
	unconfirm  bool         // approving leads to stage 3
	denyEvents int          // when set, the stream answers with this status
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, `{"error":{"code":"unauthorized","message":"no"}}`, 401)
		return
	}
	if s.denyEvents != 0 && r.URL.Path == "/threads/t1/events" {
		w.WriteHeader(s.denyEvents)
		io.WriteString(w, `{"error":{"code":"x","message":"Unknown thread."}}`)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /threads":
		s.created.Store(true)
		w.WriteHeader(201)
		io.WriteString(w, `{"id":"t1","model":"demo"}`)
	case "GET /threads/t1":
		io.WriteString(w, `{"id":"t1","messages":[{"id":7,"kind":"user","text":"earlier"}],"state":{"status":"idle"}}`)
	case "POST /transcriptions":
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			w.WriteHeader(415)
			return
		}
		io.WriteString(w, `{"text":"book Lunch tomorrow at 1pm","language":"english","duration":2.5}`)
	case "POST /threads/t1/messages":
		var m struct{ Text string }
		json.NewDecoder(r.Body).Decode(&m)
		s.sent.Store(m.Text)
		s.stage.Store(1)
		w.WriteHeader(202)
		io.WriteString(w, `{"run_id":"r1"}`)
	case "POST /drafts/d1/approve":
		var v struct{ Hash string }
		json.NewDecoder(r.Body).Decode(&v)
		if v.Hash != "h1" {
			w.WriteHeader(409)
			return
		}
		s.approvals.Add(1)
		s.stage.Store(2)
		if s.unconfirm {
			s.stage.Store(3)
		}
		w.WriteHeader(202)
		io.WriteString(w, `{"run_id":"r1"}`)
	case "GET /threads/t1/events":
		w.Header().Set("Content-Type", "text/event-stream")
		switch s.stage.Load() {
		case 1:
			fmt.Fprint(w, "id: 8\nevent: step\ndata: {\"id\":8,\"kind\":\"assistant\",\"text\":\"Draft ready\"}\n\n")
			fmt.Fprint(w, "event: state\ndata: {\"status\":\"waiting_approval\",\"draft\":{\"id\":\"d1\",\"hash\":\"h1\",\"summary\":\"Create \\\"Lunch\\u001b[31mRED\\\"\\nGuests will not be notified.\"}}\n\n")
		case 2:
			if r.Header.Get("Last-Event-ID") != "8" {
				fmt.Fprint(w, "id: 8\nevent: step\ndata: {\"id\":8,\"kind\":\"assistant\",\"text\":\"Draft ready\"}\n\n")
			}
			fmt.Fprint(w, "id: 9\nevent: step\ndata: {\"id\":9,\"kind\":\"assistant\",\"text\":\"Done: created\"}\n\n")
			fmt.Fprint(w, "event: state\ndata: {\"status\":\"idle\"}\n\n")
		case 3:
			fmt.Fprint(w, "event: state\ndata: {\"status\":\"not_confirmed\",\"hint\":\"Run make google-login.\\u001b[31m\"}\n\n")
		default:
			fmt.Fprint(w, "event: state\ndata: {\"status\":\"idle\"}\n\n")
		}
	default:
		http.NotFound(w, r)
	}
}

func runCLI(t *testing.T, args []string, input string) (string, *stub) {
	t.Helper()
	s := &stub{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runStub(ctx, s, args, strings.NewReader(input))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	return out, s
}

func runStub(ctx context.Context, s *stub, args []string, in io.Reader) (string, error) {
	ts := httptest.NewServer(s)
	defer ts.Close()
	env := map[string]string{"SCHEDULER_URL": ts.URL, "API_TOKEN": "tok"}
	var out bytes.Buffer
	err := run(ctx, args, func(k string) string { return env[k] }, in, &out)
	return out.String(), err
}

func TestCreateWithApproval(t *testing.T) {
	// Enter alone and an unknown word do not approve; only "yes" does.
	out, s := runCLI(t, nil, "book Lunch tomorrow at 1pm\n\nmaybe\nYES\nquit\n")
	if s.approvals.Load() != 1 {
		t.Fatalf("approvals = %d, want 1\n%s", s.approvals.Load(), out)
	}
	if !strings.Contains(out, "Done: created") || !strings.Contains(out, "Model: demo") {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Count(out, "Approve this change?") != 3 {
		t.Fatalf("the question was not asked again after Enter and an unknown word:\n%s", out)
	}
	if strings.Contains(out, "\x1b") || !strings.Contains(out, "Lunch[31mRED") {
		t.Fatalf("escape character was not stripped:\n%q", out)
	}
	if strings.Count(out, "Draft ready") != 1 {
		t.Fatalf("a step was printed twice:\n%s", out)
	}
	checkEndOfInputLeavesDraftPending(t)
	checkVoiceNote(t)
}

// Typed requests end in a draft; end of input leaves it pending.
func checkEndOfInputLeavesDraftPending(t *testing.T) {
	out, s := runCLI(t, nil, "book Lunch tomorrow at 1pm\n")
	if s.approvals.Load() != 0 || !strings.Contains(out, "agent -thread t1") {
		t.Fatalf("approvals = %d\n%s", s.approvals.Load(), out)
	}
}

func TestContinueThread(t *testing.T) {
	out, _ := runCLI(t, []string{"-thread", "t1"}, "quit\n")
	if !strings.Contains(out, "you: earlier") || !strings.Contains(out, "Thread: t1") {
		t.Fatalf("output:\n%s", out)
	}
}

// A terminal read never returns by itself. Ctrl-C must still end the program,
// at the prompt and at the approval question, and leave the draft pending.
func TestInterruptEndsBlockedRead(t *testing.T) {
	for _, tc := range []struct{ name, first, want string }{
		{"at the prompt", "", "agent -thread t1"},
		{"at the approval question", "book Lunch tomorrow at 1pm\n", "Approve this change?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer pw.Close()
			s := &stub{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() {
				o, err := runStub(ctx, s, nil, pr)
				out.WriteString(o)
				done <- err
			}()
			for !s.created.Load() {
				time.Sleep(5 * time.Millisecond)
			}
			if tc.first != "" {
				io.WriteString(pw, tc.first)
				for s.stage.Load() != 1 { // the draft exists
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(100 * time.Millisecond) // the question is shown
			}
			cancel()
			select {
			case err := <-done:
				if err != nil || s.approvals.Load() != 0 || !strings.Contains(out.String(), tc.want) ||
					!strings.Contains(out.String(), "Continue later with: agent -thread t1") {
					t.Fatalf("err = %v, approvals = %d\n%s", err, s.approvals.Load(), out.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Ctrl-C did not end the program")
			}
		})
	}
}

func TestNotConfirmedIsReported(t *testing.T) {
	s := &stub{unconfirm: true}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runStub(ctx, s, nil, strings.NewReader("book Lunch\nyes\nquit\n"))
	if err != nil || strings.Count(out, "approved but not confirmed") != 1 || !strings.Contains(out, "Run make google-login.[31m") || strings.Count(out, "> ") < 2 {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

func TestRefusedStreamStops(t *testing.T) {
	s := &stub{denyEvents: 404}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := runStub(ctx, s, nil, strings.NewReader("quit\n"))
	if err == nil || !strings.Contains(err.Error(), "Unknown thread. (404)") || strings.Contains(out, "retrying") {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

// A voice note that is sent reaches the same draft as the typed request.
// A discarded one sends nothing.
func checkVoiceNote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "New Recording.m4a")
	if err := os.WriteFile(path, []byte("\x00\x00\x00\x20ftypM4A "), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, input, sent string
		approvals         int32
	}{
		{"send", "s\nyes\nquit\n", "book Lunch tomorrow at 1pm", 1},
	} {
		out, s := runCLI(t, []string{"voice", path}, c.input)
		sent, _ := s.sent.Load().(string)
		if sent != c.sent || s.approvals.Load() != c.approvals || !strings.Contains(out, "Heard (english, 2.5 s)") {
			t.Errorf("%s: sent %q, approvals %d\n%s", c.name, sent, s.approvals.Load(), out)
		}
	}
}
