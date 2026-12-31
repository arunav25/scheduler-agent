package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
)

const token = "test-token"

var (
	schemaSeq atomic.Int32
	testNow   = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC) // a Wednesday
)

// gateModel wraps the demo model. With a gate, each model call waits for one
// token (or ctx). With fail set, calls return an error.
type gateModel struct {
	gate chan struct{}
	fail atomic.Bool
}

// Name reports the demo model.
func (g *gateModel) Name() string { return "demo" }

func (g *gateModel) Complete(ctx context.Context, r llm.Request) (llm.Response, error) {
	if g.gate != nil {
		select {
		case <-g.gate:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	if g.fail.Load() {
		return llm.Response{}, io.ErrUnexpectedEOF
	}
	return llm.NewDemo().Complete(ctx, r)
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// newDB makes a private Postgres schema, so tests cannot clash with the
// other packages that share the database. It returns the URL.
func newDB(t *testing.T) string {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	base, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("server_test_%d_%d", os.Getpid(), schemaSeq.Add(1))
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		base.Close()
	})
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	return url + sep + "search_path=" + schema
}

type testApp struct {
	t      *testing.T
	s      *server
	ts     *httptest.Server
	logs   *syncBuf
	cancel context.CancelFunc
	pool   interface{ Close() }
}

// startApp boots a server on dbURL. A nil model means the demo model.
func startApp(t *testing.T, dbURL string, model llm.Model, mod func(*Config)) *testApp {
	t.Helper()
	cfg := Config{Fakes: true, APIToken: token, Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri",
		DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16}
	if mod != nil {
		mod(&cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	pool, err := openAndMigrate(ctx, dbURL, int32(cfg.DBMaxConns))
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	if model == nil && cfg.Fakes {
		model = llm.NewDemo()
	}
	s := newServer(ctx, cfg, clock.NewFake(testNow), model, pool, slog.New(slog.NewJSONHandler(logs, nil)))
	s.poll = 50 * time.Millisecond
	a := &testApp{t: t, s: s, ts: httptest.NewServer(s.handler()), logs: logs, cancel: cancel, pool: pool}
	t.Cleanup(a.stop)
	return a
}

// stop is a server shutdown: streams end, runs are cancelled and waited for.
func (a *testApp) stop() {
	if a.cancel == nil {
		return
	}
	close(a.s.done)
	a.ts.Close()
	ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
	defer c()
	a.s.mgr.Shutdown(ctx)
	a.cancel()
	a.pool.Close()
	a.cancel = nil
}

func (a *testApp) do(method, path, body string) (int, map[string]any) {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (a *testApp) thread() string {
	a.t.Helper()
	code, out := a.do("POST", "/threads", "")
	if code != 201 {
		a.t.Fatalf("create thread = %d", code)
	}
	return out["id"].(string)
}

func (a *testApp) post(thread, text string) (int, map[string]any) {
	b, _ := json.Marshal(map[string]string{"text": text})
	return a.do("POST", "/threads/"+thread+"/messages", string(b))
}

// view is the thread as GET /threads/{id} shows it.
type view struct {
	Messages []struct {
		ID           int64
		Kind, Text   string
		Tool, Status string
	}
	State struct {
		Status string
		Draft  *struct{ ID, Hash, Summary string }
		Last   *struct{ Status, Text string }
	}
}

func (a *testApp) view(thread string) view {
	a.t.Helper()
	req, _ := http.NewRequest("GET", a.ts.URL+"/threads/"+thread, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v view
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		a.t.Fatal(err)
	}
	return v
}

// until polls the thread until pred holds.
func (a *testApp) until(thread string, what string, pred func(view) bool) view {
	a.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		v := a.view(thread)
		if pred(v) {
			return v
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("timed out waiting for %s; state %+v", what, v.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ask posts a message and returns the thread once the run has ended or waits
// for approval.
func (a *testApp) ask(thread, text string) view {
	a.t.Helper()
	if code, out := a.post(thread, text); code != 202 {
		a.t.Fatalf("post = %d %v", code, out)
	}
	return a.until(thread, "the run to settle", func(v view) bool {
		return v.State.Status == "idle" || v.State.Status == "waiting_approval"
	})
}

func (a *testApp) approve(v view) {
	a.t.Helper()
	d := v.State.Draft
	if d == nil {
		a.t.Fatal("no draft to approve")
	}
	if code, out := a.do("POST", "/drafts/"+d.ID+"/approve", `{"hash":"`+d.Hash+`"}`); code != 202 {
		a.t.Fatalf("approve = %d %v", code, out)
	}
}

func lastText(v view) string {
	for i := len(v.Messages) - 1; i >= 0; i-- {
		if v.Messages[i].Kind == "assistant" {
			return v.Messages[i].Text
		}
	}
	return ""
}

// book books Lunch tomorrow at 1pm through the demo model and approves it.
func (a *testApp) book(thread, title string) {
	a.t.Helper()
	v := a.ask(thread, "book "+title+" tomorrow at 1pm for 30 minutes")
	a.approve(v)
	v = a.until(thread, "the booking", func(v view) bool { return v.State.Status == "idle" })
	if !strings.Contains(lastText(v), "created") {
		a.t.Fatalf("booking answer = %q", lastText(v))
	}
}

// sseEvent is one parsed event of a stream.
type sseEvent struct {
	id    int64
	name  string
	state string // the status of a state event
}

// stream reads /events until stop returns true, or fails after a timeout.
func (a *testApp) stream(thread string, lastID int64, stop func([]sseEvent) bool) []sseEvent {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", a.ts.URL+"/threads/"+thread+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastID > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(lastID, 10))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		a.t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var evs []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.id, _ = strconv.ParseInt(line[4:], 10, 64)
		case strings.HasPrefix(line, "event: "):
			cur.name = line[7:]
		case strings.HasPrefix(line, "data: ") && cur.name == "state":
			var st struct{ Status string }
			_ = json.Unmarshal([]byte(line[6:]), &st)
			cur.state = st.Status
		case line == "":
			if cur.name != "" {
				evs = append(evs, cur)
				if stop(evs) {
					return evs
				}
			}
			cur = sseEvent{}
		}
	}
	a.t.Fatalf("stream ended early: %+v (%v)", evs, sc.Err())
	return nil
}

func stateIs(status string) func([]sseEvent) bool {
	return func(evs []sseEvent) bool { e := evs[len(evs)-1]; return e.name == "state" && e.state == status }
}

func stepIDs(evs []sseEvent) []int64 {
	var ids []int64
	for _, e := range evs {
		if e.name == "step" {
			ids = append(ids, e.id)
		}
	}
	return ids
}

func TestCreateApproveAndSeeEvent(t *testing.T) {
	a := startApp(t, newDB(t), nil, nil)
	th := a.thread()
	v := a.ask(th, "book Lunch tomorrow at 1pm for 30 minutes")
	if v.State.Status != "waiting_approval" || !strings.Contains(v.State.Draft.Summary, "Create \"Lunch\"") {
		t.Fatalf("state = %+v", v.State)
	}
	a.approve(v)
	v = a.until(th, "the answer", func(v view) bool { return v.State.Status == "idle" })
	if !strings.Contains(lastText(v), "created") {
		t.Fatalf("answer = %q", lastText(v))
	}
	v = a.ask(th, "list tomorrow")
	if got := lastText(v); !strings.Contains(got, "Lunch") {
		t.Fatalf("list = %q", got)
	}
	if strings.Contains(a.logs.String(), `"level":"ERROR"`) || strings.Contains(a.logs.String(), "Lunch") {
		t.Fatalf("logs have an error or user text: %s", a.logs.String())
	}
}

func TestDemoModel(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{"ambiguous time", "book Lunch tomorrow at 3 for 30 minutes", "ambiguous"},
		{"not understood", "tell me a joke", "I am a demo model"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := startApp(t, newDB(t), nil, nil)
			th := a.thread()
			a.book(th, "Lunch") // tomorrow, Thursday; friday is another day
			v := a.ask(th, tc.text)
			got := lastText(v)
			if v.State.Draft != nil {
				got = v.State.Draft.Summary
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want it to contain %q", got, tc.want)
			}
		})
	}
	t.Run("slot taken", func(t *testing.T) {
		a := startApp(t, newDB(t), nil, nil)
		th := a.thread()
		a.book(th, "Lunch")
		if got := lastText(a.ask(th, "book Review tomorrow at 1pm")); !strings.Contains(got, "taken") {
			t.Fatalf("got %q", got)
		}
	})
}

func TestMoveAndCancelChangeTheCalendar(t *testing.T) {
	a := startApp(t, newDB(t), nil, nil)
	th := a.thread()
	a.book(th, "Lunch")
	v := a.ask(th, "move Lunch to friday at 2pm")
	a.approve(v)
	a.until(th, "the move", func(v view) bool { return v.State.Status == "idle" })
	if got := lastText(a.ask(th, "list tomorrow")); !strings.Contains(got, "Nothing") {
		t.Fatalf("after move, tomorrow = %q", got)
	}
	if got := lastText(a.ask(th, "list friday")); !strings.Contains(got, "Lunch") {
		t.Fatalf("after move, friday = %q", got)
	}
	v = a.ask(th, "cancel Lunch")
	a.approve(v)
	a.until(th, "the cancel", func(v view) bool { return v.State.Status == "idle" })
	if got := lastText(a.ask(th, "list friday")); !strings.Contains(got, "Nothing") {
		t.Fatalf("after cancel, friday = %q", got)
	}
}

func TestReplayAfterLastEventID(t *testing.T) {
	g := &gateModel{gate: make(chan struct{})}
	a := startApp(t, newDB(t), g, nil)
	th := a.thread()
	var first, second []sseEvent
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // follows live while the run writes steps
		defer wg.Done()
		first = a.stream(th, 0, stateIs("waiting_approval"))
	}()
	if code, _ := a.post(th, "book Lunch tomorrow at 1pm"); code != 202 {
		t.Fatalf("post = %d", code)
	}
	for i := 0; i < 3; i++ { // resolve_time, find_slots, propose_change
		g.gate <- struct{}{}
	}
	wg.Wait()
	ids := stepIDs(first)
	if len(ids) < 3 {
		t.Fatalf("live stream saw steps %v", ids)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("ids are not increasing: %v", ids)
		}
	}
	// A reconnect after the second step gets every later step once, then the state.
	second = a.stream(th, ids[1], stateIs("waiting_approval"))
	got, want := stepIDs(second), ids[2:]
	if fmt.Sprint(got) != fmt.Sprint(want) || second[len(second)-1].name != "state" {
		t.Fatalf("replay after %d = %v, want %v then state", ids[1], got, want)
	}
}

func TestRunSurvivesDisconnectAndKeepsFixedText(t *testing.T) {
	g := &gateModel{gate: make(chan struct{})}
	g.fail.Store(true)
	a := startApp(t, newDB(t), g, nil)
	th := a.thread()
	if code, _ := a.post(th, "book Lunch tomorrow at 1pm"); code != 202 {
		t.Fatal("post failed")
	}
	// No client is attached. The run goes on and fails with a fixed text.
	g.gate <- struct{}{}
	v := a.until(th, "the failed run", func(v view) bool { return v.State.Status == "idle" })
	if want := "model call failed"; !strings.Contains(lastText(v), want) || v.State.Last.Status != "failed" || !strings.Contains(v.State.Last.Text, want) {
		t.Fatalf("thread = %+v", v)
	}
	evs := a.stream(th, 0, stateIs("idle")) // a late client sees it too
	if n := len(stepIDs(evs)); n != 2 {
		t.Fatalf("late stream got %d steps, want the message and the fixed text", n)
	}
}

func TestPendingDraftAndRunningRunSurviveRestart(t *testing.T) {
	db := newDB(t)
	a := startApp(t, db, nil, nil)
	th := a.thread()
	v := a.ask(th, "book Lunch tomorrow at 1pm")
	draft := v.State.Draft.ID

	th2 := a.thread()
	if code, _ := a.post(th2, "list tomorrow"); code != 202 {
		t.Fatal("post failed")
	}
	a.until(th2, "the run to start", func(v view) bool { return v.State.Status == "running" })
	a.stop() // the demo run may or may not have ended; both must be fine

	b := startApp(t, db, nil, nil)
	b.s.mgr.Sweep(context.Background())
	v = b.view(th)
	if v.State.Status != "waiting_approval" || v.State.Draft.ID != draft {
		t.Fatalf("after restart: %+v", v.State)
	}
	b.approve(v)
	b.until(th, "the approval to finish", func(v view) bool { return v.State.Status == "idle" })
	b.until(th2, "the second thread to settle", func(v view) bool { return v.State.Status == "idle" })
}

func TestInterruptedRunResumes(t *testing.T) {
	db := newDB(t)
	g := &gateModel{gate: make(chan struct{})}
	a := startApp(t, db, g, nil)
	th := a.thread()
	a.post(th, "list tomorrow")
	g.gate <- struct{}{} // the first model call is done, the second blocks
	a.until(th, "a saved tool call", func(v view) bool { return len(v.Messages) >= 2 })
	a.stop()

	b := startApp(t, db, nil, nil)
	b.s.mgr.Sweep(context.Background())
	v := b.until(th, "the resumed run", func(v view) bool { return v.State.Status == "idle" })
	if got := lastText(v); !strings.Contains(got, "Nothing") {
		t.Fatalf("answer = %q", got)
	}
}

func TestConflictsAndNotFound(t *testing.T) {
	a := startApp(t, newDB(t), nil, nil)
	th := a.thread()
	v := a.ask(th, "book Lunch tomorrow at 1pm")
	old := v.State.Draft
	zero := "00000000-0000-0000-0000-000000000000"
	tests := []struct {
		name, method, path, body string
		want                     int
		code                     string
	}{
		{"wrong hash", "POST", "/drafts/" + old.ID + "/approve", `{"hash":"v1:nope"}`, 409, "hash_mismatch"},
		{"malformed draft id", "POST", "/drafts/abc/reject", `{}`, 404, "not_found"},
		{"unknown thread", "GET", "/threads/" + zero, "", 404, "not_found"},
	}
	for _, tc := range tests {
		code, out := a.do(tc.method, tc.path, tc.body)
		if e, _ := out["error"].(map[string]any); code != tc.want || e["code"] != tc.code {
			t.Errorf("%s: got %d %v, want %d %s", tc.name, code, out, tc.want, tc.code)
		}
	}

	a.approve(v)
	a.until(th, "approval", func(v view) bool { return v.State.Status == "idle" })
	// A decided draft, and a draft that a newer message replaced.
	v2 := a.ask(th, "cancel Lunch")
	stale := v2.State.Draft
	a.ask(th, "list tomorrow") // supersedes the cancel draft
	for _, tc := range []struct{ name, path, body, code string }{
		{"approved twice", "/drafts/" + old.ID + "/approve", `{"hash":"` + old.Hash + `"}`, "draft_decided"},
		{"outdated draft", "/drafts/" + stale.ID + "/approve", `{"hash":"` + stale.Hash + `"}`, "draft_superseded"},
	} {
		code, out := a.do("POST", tc.path, tc.body)
		if e, _ := out["error"].(map[string]any); code != 409 || e["code"] != tc.code {
			t.Errorf("%s: got %d %v, want 409 %s", tc.name, code, out, tc.code)
		}
	}
}

func TestBusyThreadAndRunCap(t *testing.T) {
	g := &gateModel{gate: make(chan struct{})}
	a := startApp(t, newDB(t), g, func(c *Config) { c.MaxRuns, c.DBMaxConns = 1, 4 })
	th, other := a.thread(), a.thread()
	if code, _ := a.post(th, "list tomorrow"); code != 202 {
		t.Fatal("first post failed")
	}
	// The one run slot is taken: another thread gets 503, and this thread 503 too (cap first).
	code, out := a.post(other, "list tomorrow")
	if e, _ := out["error"].(map[string]any); code != 503 || e["code"] != "busy" {
		t.Fatalf("over the cap: %d %v", code, out)
	}
	close(g.gate)
	a.until(th, "the run", func(v view) bool { return v.State.Status == "idle" })

	g2 := &gateModel{gate: make(chan struct{})}
	b := startApp(t, newDB(t), g2, nil)
	bt := b.thread()
	b.post(bt, "list tomorrow")
	code, out = b.post(bt, "list friday")
	if e, _ := out["error"].(map[string]any); code != 409 || e["code"] != "thread_busy" {
		t.Fatalf("second message while running: %d %v", code, out)
	}
}

func TestRequestChecks(t *testing.T) {
	a := startApp(t, newDB(t), nil, nil)
	th := a.thread()
	msgs := "/threads/" + th + "/messages"
	req := func(method, path, auth, ctype, host, body string) (int, string) {
		r, _ := http.NewRequest(method, a.ts.URL+path, strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		if host != "" {
			r.Host = host
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var e struct{ Error struct{ Code string } }
		_ = json.Unmarshal(b, &e)
		return resp.StatusCode, e.Error.Code
	}
	good, js := "Bearer "+token, "application/json"
	tests := []struct {
		name                                  string
		method, path, auth, ctype, host, body string
		want                                  int
		code                                  string
	}{
		{"no token", "GET", "/threads/" + th, "", "", "", "", 401, "unauthorized"},
		{"wrong token", "GET", "/threads/" + th, "Bearer nope", "", "", "", 401, "unauthorized"},
		{"health needs no token", "GET", "/health", "", "", "", "", 200, ""},
		{"bad host", "GET", "/health", "", "", "evil.example", "", 421, "bad_host"},
		{"wrong content type", "POST", msgs, good, "text/plain", "", `{"text":"hi"}`, 415, "unsupported_media_type"},
		{"unknown field", "POST", msgs, good, js, "", `{"text":"hi","x":1}`, 400, "bad_request"},
		{"body too large", "POST", msgs, good, js, "", `{"text":"` + strings.Repeat("a", 70<<10) + `"}`, 413, "body_too_large"},
		{"message too long", "POST", msgs, good, js, "", `{"text":"` + strings.Repeat("é", 4001) + `"}`, 400, "message_too_long"},
	}
	for _, tc := range tests {
		code, ec := req(tc.method, tc.path, tc.auth, tc.ctype, tc.host, tc.body)
		if code != tc.want || ec != tc.code {
			t.Errorf("%s: got %d %q, want %d %q", tc.name, code, ec, tc.want, tc.code)
		}
	}
	// Without a model, posting is refused before anything is created.
	n := startApp(t, newDB(t), nil, func(c *Config) { c.Fakes = false })
	nt := n.thread()
	if code, out := n.post(nt, "hi"); code != 503 || out["error"].(map[string]any)["code"] != "no_model" {
		t.Fatalf("no model: %d %v", code, out)
	}
}

func TestShutdownWithOpenStream(t *testing.T) {
	g := &gateModel{gate: make(chan struct{})}
	a := startApp(t, newDB(t), g, nil)
	th := a.thread()
	a.post(th, "list tomorrow") // blocks in the model

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, ln, a.s.handler(), 5*time.Second, func() { close(a.s.done) }, a.s.mgr.Shutdown)
	}()
	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/threads/"+th+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bufio.NewReader(resp.Body).ReadString('\n') // the stream is open

	start := time.Now()
	cancel() // like SIGTERM
	select {
	case err := <-served:
		if err != nil || time.Since(start) > 4*time.Second {
			t.Fatalf("serve = %v after %v", err, time.Since(start))
		}
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	a.cancel = nil // done is already closed
	run, err := a.s.store.ActiveRun(context.Background(), th)
	if err != nil || run.Status != store.RunRunning {
		t.Fatalf("interrupted run = %+v, %v; want it left running", run, err)
	}
	a.ts.Close()
	a.pool.Close()
}
