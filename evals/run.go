package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/arunav25/scheduler-agent/internal/agent"
	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
)

// nudge is sent once when a live model asks a question where a draft was due.
const nudge = "Yes, go ahead with the best option that fits what I asked."

// Result is the outcome of one run of one scenario.
type Result struct {
	Name    string
	Fails   []string
	State   string // the end state, set when the run failed
	Skipped bool
}

func (r Result) Passed() bool { return !r.Skipped && len(r.Fails) == 0 }

var schemaSeq atomic.Int32

// newStore opens a throwaway schema in the database. The caller calls done.
func newStore(ctx context.Context, url string, now time.Time) (st *store.Store, done func(), err error) {
	base, err := store.Open(ctx, url)
	if err != nil {
		return nil, nil, err
	}
	schema := fmt.Sprintf("evals_%d_%d", os.Getpid(), schemaSeq.Add(1))
	drop := func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		base.Close()
	}
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		base.Close()
		return nil, nil, fmt.Errorf("create schema: %w", err)
	}
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	pool, err := store.Open(ctx, url+sep+"search_path="+schema)
	if err != nil {
		drop()
		return nil, nil, err
	}
	if err := store.Migrate(ctx, pool); err != nil {
		pool.Close()
		drop()
		return nil, nil, err
	}
	return store.New(pool, clock.NewFake(now)), func() { pool.Close(); drop() }, nil
}

func (e SeedEvent) event(zone string) calendar.Event {
	return calendar.Event{Title: e.Title, Start: e.Start, End: e.End, Zone: zone, Attendees: e.Attendees}
}

// scriptedModel turns a scenario's script into replies. Tool call ids are made here.
func scriptedModel(sc Scenario) *llm.Scripted {
	var replies []llm.Reply
	n := 0
	for _, r := range sc.Script {
		tokens := r.Tokens
		if tokens == 0 {
			tokens = 10
		}
		msg := llm.Message{Role: llm.Assistant, Text: r.Text}
		stop := llm.StopEndTurn
		for _, c := range r.Tools {
			n++
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{ID: fmt.Sprintf("c%d", n), Name: c.Name, Input: c.Input})
			stop = llm.StopToolUse
		}
		replies = append(replies, llm.Reply{Resp: llm.Response{Message: msg, Stop: stop, Usage: llm.Usage{InputTokens: tokens}}})
	}
	return llm.NewScripted(replies...)
}

// runScenario runs sc once against a fresh schema. With m nil it uses the
// scripted model and the strict checks; otherwise it runs live.
func runScenario(ctx context.Context, url string, sc Scenario, m llm.Model) (res Result) {
	res.Name = sc.Name
	fail := func(format string, args ...any) { res.Fails = append(res.Fails, fmt.Sprintf(format, args...)) }
	live := m != nil
	st, done, err := newStore(ctx, url, sc.Now)
	if err != nil {
		fail("setup: %v", err)
		return res
	}
	defer done()
	thread, err := st.CreateThread(ctx)
	if err != nil {
		fail("setup: %v", err)
		return res
	}

	var scripted *llm.Scripted
	if !live {
		scripted = scriptedModel(sc)
		m = scripted
	}
	fake := calendar.NewFake(calendar.WithKnown(sc.Known...))
	for _, e := range sc.Seed {
		if _, err := fake.Create(ctx, "seed-"+e.Title, e.event(sc.Zone)); err != nil {
			fail("setup: %v", err)
			return res
		}
	}
	rec := newRecorder(fake)
	build := func() *agent.Agent {
		return agent.New(agent.Agent{Model: m, Calendar: rec, Clock: clock.NewFake(sc.Now), Store: st, Zone: sc.Zone,
			Sleep: func(context.Context, time.Duration) error { return nil }})
	}
	a := build()

	var cur *agent.Proposal       // the draft that waits
	approved := map[string]bool{} // idempotency keys of approved drafts
	nApproved := 0
	take := func(out agent.Outcome, err error) bool {
		cur = nil
		if err != nil {
			fail("run: %v", err)
			return false
		}
		if out.Status != agent.StatusDone && out.Status != agent.StatusWaiting {
			fail("run ended with status %s: %s", out.Status, cleanAnswer(out.Answer))
			return false
		}
		cur = out.Draft
		return true
	}
turns:
	for i, t := range sc.Turns {
		if t.Say != "" && !take(a.Run(ctx, thread, t.Say)) {
			break
		}
		if t.Decide == "" {
			continue
		}
		if cur == nil && live && t.Decide == "approve" {
			if !take(a.Run(ctx, thread, nudge)) {
				break
			}
		}
		if cur == nil {
			if !live {
				fail("turn %d: no draft waits for a decision", i+1)
				break
			}
			continue
		}
		if t.Between != nil {
			if _, err := fake.Create(ctx, "between", t.Between.event(sc.Zone)); err != nil {
				fail("setup: %v", err)
				break
			}
		}
		if t.Restart {
			a = build()
			if err := a.Recover(ctx); err != nil {
				fail("recover: %v", err)
				break
			}
		}
		d, err := st.Draft(ctx, cur.DraftID)
		if err != nil {
			fail("run: %v", err)
			break
		}
		id, hash := cur.DraftID, cur.Hash
		switch t.Decide {
		case "approve":
			approved[d.IdempotencyKey] = true
			nApproved++
			if !take(a.Approve(ctx, id, hash)) {
				break turns
			}
		case "reject":
			if !take(a.Reject(ctx, id, t.Reason)) {
				break turns
			}
		default:
			fail("turn %d: unknown decision %q", i+1, t.Decide)
			break turns
		}
	}

	got, err := fake.ListEvents(ctx, wide(sc))
	if err != nil {
		fail("read calendar: %v", err)
		return res
	}
	res.Fails = append(res.Fails, checkOutcome(sc, got, rec.Writes(), approved, nApproved, live)...)
	if !live {
		steps, err := st.ThreadSteps(ctx, thread)
		if err != nil {
			fail("read steps: %v", err)
			return res
		}
		res.Fails = append(res.Fails, checkStrict(sc, steps, scripted)...)
	}
	if len(res.Fails) > 0 {
		res.State = describe(got)
	}
	return res
}

// modelCalls reads the tool names of the model's replies, in order.
func toolNames(steps []store.Step) []string {
	names := []string{}
	for _, s := range steps {
		if s.Kind != store.StepModelReply {
			continue
		}
		var p struct {
			ToolCalls []struct {
				Name string `json:"name"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(s.Payload, &p) != nil {
			continue
		}
		for _, c := range p.ToolCalls {
			names = append(names, c.Name)
		}
	}
	return names
}

// cleanAnswer makes the agent's reply safe for one terminal line: control
// characters go, lines are joined, and it is cut to 300 runes.
func cleanAnswer(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}
