package agent

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/when"
)

// maxHistoryBytes bounds the earlier runs sent to the model, counted as the
// text sent, without opaque provider data. Whole runs are dropped, oldest
// first. The current run is always kept whole. Earlier runs cannot change once
// a later run exists, so each request of a run starts with the bytes of the last.
const maxHistoryBytes = 40 << 10

type indexedCall struct {
	index int // position in the reply, for the per-reply cap
	call  llm.ToolCall
}

// ownSteps is the state of the run being driven, read from its saved steps.
type ownSteps struct {
	steps      []store.Step
	reply      *replyPayload // the latest model reply, nil if none
	results    map[string]bool
	modelCalls int
	tokens     int
}

func (l *loop) ownSteps() (ownSteps, error) {
	o := ownSteps{results: map[string]bool{}}
	for _, st := range l.thread {
		if st.RunID != l.run.ID {
			continue
		}
		o.steps = append(o.steps, st)
		switch st.Kind {
		case store.StepModelReply:
			var r replyPayload
			if err := json.Unmarshal(st.Payload, &r); err != nil {
				return o, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
			}
			o.reply, o.results = &r, map[string]bool{}
			o.modelCalls++
			o.tokens += r.Usage.Total()
		case store.StepToolResult:
			var r resultPayload
			if err := json.Unmarshal(st.Payload, &r); err != nil {
				return o, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
			}
			o.results[r.CallID] = true
		}
	}
	return o, nil
}

// pending lists the calls of the latest reply that have no saved result.
func (o ownSteps) pending() []indexedCall {
	var out []indexedCall
	if o.reply == nil {
		return nil
	}
	for i, c := range o.reply.ToolCalls {
		if !o.results[c.ID] {
			out = append(out, indexedCall{i, c})
		}
	}
	return out
}

const notRun = `{"error":{"code":"not_run","message":"This call did not run because the run ended first.","try_instead":"Call it again if it is still needed."}}`

// buildMessages turns saved steps into the model's messages. A tool result is
// placed right after the reply that asked for it. A call without a result,
// which only a stopped run can leave, gets a not_run result, so no call is
// ever left unanswered. Each user message starts with the time line of its run.
// A reply keeps its provider data (Raw) only when it belongs to runID and was
// made with the same replay key: reasoning is replayed within a run only.
func buildMessages(thread []store.Step, runID string, loc *time.Location, key string) ([]llm.Message, error) {
	var runs [][]store.Step
	for _, st := range thread {
		if n := len(runs); n > 0 && runs[n-1][0].RunID == st.RunID {
			runs[n-1] = append(runs[n-1], st)
		} else {
			runs = append(runs, []store.Step{st})
		}
	}
	cur := len(runs) // runs[cur:] is the current run, or empty
	if cur > 0 && runs[cur-1][0].RunID == runID {
		cur--
	}
	first, size := cur, 0
	for first > 0 {
		n, err := runSize(runs[first-1])
		if err != nil {
			return nil, err
		}
		if size += n; size > maxHistoryBytes {
			break
		}
		first--
	}

	var msgs []llm.Message
	for _, run := range runs[first:] {
		results := map[string]string{}
		for _, st := range run {
			if st.Kind != store.StepToolResult {
				continue
			}
			var r resultPayload
			if err := json.Unmarshal(st.Payload, &r); err != nil {
				return nil, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
			}
			results[r.CallID] = r.Content
		}
		for _, st := range run {
			switch st.Kind {
			case store.StepUserMessage:
				var p userPayload
				if err := json.Unmarshal(st.Payload, &p); err != nil {
					return nil, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
				}
				msgs = append(msgs, llm.Message{Role: llm.User, Text: timeLine(st.CreatedAt, loc) + "\n" + p.Text})
			case store.StepModelReply:
				var p replyPayload
				if err := json.Unmarshal(st.Payload, &p); err != nil {
					return nil, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
				}
				m := llm.Message{Role: llm.Assistant, Text: p.Text, ToolCalls: p.ToolCalls}
				if st.RunID == runID && p.Key == key {
					m.Raw = p.Raw
				}
				msgs = append(msgs, m)
				for _, c := range p.ToolCalls {
					content, ok := results[c.ID]
					if !ok {
						content = notRun
					}
					msgs = append(msgs, llm.Message{Role: llm.Tool, ToolCallID: c.ID, Text: content})
				}
			}
		}
	}
	return msgs, nil
}

// runSize counts the text of a run that buildMessages would send.
func runSize(run []store.Step) (int, error) {
	n := 0
	for _, st := range run {
		var p struct {
			Text      string         `json:"text"`
			Content   string         `json:"content"`
			ToolCalls []llm.ToolCall `json:"tool_calls"`
		}
		if err := json.Unmarshal(st.Payload, &p); err != nil {
			return 0, fmt.Errorf("agent: step %d of run %s: %w", st.Seq, st.RunID, err)
		}
		n += len(p.Text) + len(p.Content)
		for _, c := range p.ToolCalls {
			n += len(c.Name) + len(c.Input)
		}
	}
	return n, nil
}

type rng struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func (r rng) when() when.Range { return when.Range{Start: r.Start, End: r.End} }

// threadFacts reads what the thread's tool results established. runID is the
// run being driven: options of an ambiguous time count for propose_change
// only when they were returned in an earlier run, so the user has chosen.
func threadFacts(thread []store.Step, runID string) (resolved, proposable []when.Range, slotStarts map[int64]bool) {
	slotStarts = map[int64]bool{}
	for _, st := range thread {
		if st.Kind != store.StepToolResult {
			continue
		}
		var p resultPayload
		if json.Unmarshal(st.Payload, &p) != nil {
			continue
		}
		switch p.Name {
		case "resolve_time":
			var res struct {
				Range   *rng `json:"range"`
				Options []struct {
					Range rng `json:"range"`
				} `json:"options"`
			}
			if json.Unmarshal([]byte(p.Content), &res) != nil {
				continue
			}
			if res.Range != nil {
				resolved = append(resolved, res.Range.when())
				proposable = append(proposable, res.Range.when())
			}
			for _, o := range res.Options {
				resolved = append(resolved, o.Range.when())
				if st.RunID != runID {
					proposable = append(proposable, o.Range.when())
				}
			}
		case "find_slots":
			var res struct {
				Slots []struct {
					Start time.Time `json:"start"`
				} `json:"slots"`
			}
			if json.Unmarshal([]byte(p.Content), &res) == nil {
				for _, s := range res.Slots {
					slotStarts[s.Start.Unix()] = true
				}
			}
		}
	}
	return resolved, proposable, slotStarts
}
