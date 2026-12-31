package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Demo is a small rule-based Model for SCHEDULER_FAKES=1. It reads one
// sentence, calls the real tools, and answers from their results. It keeps no
// state: it reads the last user message and the tool results after it.
//
// Sentences: "book Lunch tomorrow at 1pm for 30 minutes" (also "schedule"),
// "list tomorrow" ("what's on tomorrow"), "move Lunch to friday at 2pm",
// "cancel Lunch". Times must be exact. Move and cancel look for the title in
// this week and next week.
type Demo struct{}

// NewDemo returns the demo model.
func NewDemo() *Demo { return &Demo{} }

const demoHelp = "I am a demo model. I understand: \"book Lunch tomorrow at 1pm for 30 minutes\", " +
	"\"list tomorrow\", \"move Lunch to friday at 2pm\" and \"cancel Lunch\"."

const whenWords = `(?:today|tomorrow|monday|tuesday|wednesday|thursday|friday|saturday|sunday|mon|tue|wed|thu|fri|sat|sun|next|this|in|on|at|noon|\d)`

var (
	reBook   = regexp.MustCompile(`(?i)^(?:book|schedule)\s+(.+?)\s+(` + whenWords + `\b.*?)(?:\s+for\s+(an?\s+hour|\d+\s*(?:minutes?|mins?|hours?|hrs?)))?\s*[.!]?$`)
	reList   = regexp.MustCompile(`(?i)^(?:list(?:\s+events)?|what'?s\s+on)\s+(.+?)\s*[?.!]?$`)
	reMove   = regexp.MustCompile(`(?i)^move\s+(.+?)\s+to\s+(.+?)\s*[.!]?$`)
	reCancel = regexp.MustCompile(`(?i)^cancel\s+(.+?)\s*[.!]?$`)
	reAmount = regexp.MustCompile(`(?i)(\d+)\s*(h|m)`)
)

type toolRes struct{ name, content string }

// toolError reads the message of a tool result that is an error. The agent
// writes these messages itself, so they are safe to repeat to the user.
func toolError(content string) (msg string, ok bool) {
	var v struct {
		Error *struct{ Message string } `json:"error"`
	}
	if json.Unmarshal([]byte(content), &v) != nil || v.Error == nil {
		return "", false
	}
	return v.Error.Message, true
}

// Complete answers one request.
func (Demo) Complete(ctx context.Context, r Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	u := -1
	for i, m := range r.Messages {
		if m.Role == User {
			u = i
		}
	}
	if u < 0 {
		return say(demoHelp), nil
	}
	text := r.Messages[u].Text
	if t, ok := strings.CutPrefix(text, TimePrefix); ok { // the agent's time line is not part of the sentence
		_, text, _ = strings.Cut(t, "\n")
	}
	text = strings.TrimSpace(text)
	var results []toolRes
	var calls []ToolCall // every call after the user message, in order
	names := map[string]string{}
	for _, m := range r.Messages[u+1:] {
		for _, c := range m.ToolCalls {
			names[c.ID] = c.Name
			calls = append(calls, c)
		}
		if m.Role == Tool {
			results = append(results, toolRes{names[m.ToolCallID], m.Text})
		}
	}
	d := demoRun{results: results, calls: calls, turn: len(calls)}

	switch {
	case reBook.MatchString(text):
		g := reBook.FindStringSubmatch(text)
		return d.book(g[1], g[2], g[3]), nil
	case reMove.MatchString(text):
		g := reMove.FindStringSubmatch(text)
		return d.change("move", g[1], g[2]), nil
	case reCancel.MatchString(text):
		return d.change("cancel", reCancel.FindStringSubmatch(text)[1], ""), nil
	case reList.MatchString(text):
		return d.list(reList.FindStringSubmatch(text)[1]), nil
	}
	return say(demoHelp), nil
}

type demoRun struct {
	results []toolRes
	calls   []ToolCall
	turn    int // calls so far, so ids never repeat in a run
}

func say(text string) Response {
	return Response{Message: Message{Role: Assistant, Text: text}, Stop: StopEndTurn, Usage: Usage{InputTokens: 10, OutputTokens: 10}}
}

func (d demoRun) call(name string, inputs ...any) Response {
	var cs []ToolCall
	for i, in := range inputs {
		b, _ := json.Marshal(in)
		cs = append(cs, ToolCall{ID: fmt.Sprintf("demo-%d", d.turn+i+1), Name: name, Input: b})
	}
	return Response{Message: Message{Role: Assistant, ToolCalls: cs}, Stop: StopToolUse, Usage: Usage{InputTokens: 10, OutputTokens: 10}}
}

func (d demoRun) of(name string) []string {
	var out []string
	for _, r := range d.results {
		if r.name == name {
			out = append(out, r.content)
		}
	}
	return out
}

type span struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Zone  string `json:"zone"`
}

// resolved reads a resolve_time result. problem is a reply for the user when
// the time cannot be used.
func resolved(content string) (s span, problem string) {
	var v struct {
		Kind    string `json:"kind"`
		Range   *span  `json:"range"`
		Options []struct {
			Label string `json:"label"`
		} `json:"options"`
	}
	if msg, ok := toolError(content); ok {
		return s, msg
	}
	if json.Unmarshal([]byte(content), &v) != nil {
		return s, "I could not understand that time. Try something like \"tomorrow at 1pm\"."
	}
	if v.Kind == "ambiguous" {
		var labels []string
		for _, o := range v.Options {
			labels = append(labels, o.Label)
		}
		return s, "That time is ambiguous: " + strings.Join(labels, " or ") + ". Please say it again with am or pm, or with the full date."
	}
	if v.Range == nil || v.Range.Start != v.Range.End {
		return s, "Please give an exact time, such as \"tomorrow at 1pm\"."
	}
	return *v.Range, ""
}

func (d demoRun) book(title, when, length string) Response {
	minutes := 30
	if length != "" {
		minutes = durationMinutes(length)
	}
	switch {
	case len(d.results) == 0:
		return d.call("resolve_time", map[string]string{"expression": when})
	}
	last := d.results[len(d.results)-1]
	switch last.name {
	case "resolve_time":
		s, problem := resolved(last.content)
		if problem != "" {
			return say(problem)
		}
		return d.call("find_slots", map[string]any{"duration_minutes": minutes, "start": s.Start, "end": s.End, "zone": s.Zone})
	case "find_slots":
		if msg, ok := toolError(last.content); ok {
			return say(msg)
		}
		var v struct {
			Exact *struct{ Free bool } `json:"exact"`
		}
		if json.Unmarshal([]byte(last.content), &v) != nil || v.Exact == nil {
			return say("I could not check that time.")
		}
		if !v.Exact.Free {
			return say("That time is taken. Please pick another time.")
		}
		s, _ := resolved(d.of("resolve_time")[0])
		return d.call("propose_change", map[string]any{"action": "create", "title": title, "start": s.Start,
			"duration_minutes": minutes, "zone": s.Zone})
	}
	return d.outcome()
}

func durationMinutes(s string) int {
	s = strings.ToLower(s)
	if strings.HasPrefix(s, "an") || strings.HasPrefix(s, "a ") {
		return 60
	}
	m := reAmount.FindStringSubmatch(s)
	if m == nil {
		return 30
	}
	n, _ := strconv.Atoi(m[1])
	if m[2] == "h" {
		n *= 60
	}
	return max(1, min(n, 480))
}

func (d demoRun) list(when string) Response {
	if len(d.results) == 0 {
		return d.call("resolve_time", map[string]string{"expression": when})
	}
	last := d.results[len(d.results)-1]
	switch last.name {
	case "resolve_time":
		var v struct {
			Kind  string `json:"kind"`
			Range *span  `json:"range"`
		}
		if json.Unmarshal([]byte(last.content), &v) != nil || v.Kind != "resolved" || v.Range == nil {
			_, problem := resolved(last.content)
			if problem == "" || strings.HasPrefix(problem, "Please give an exact") {
				problem = "I could not understand that time. Try something like \"tomorrow\"."
			}
			return say(problem)
		}
		return d.call("list_events", v.Range)
	case "list_events":
		if msg, ok := toolError(last.content); ok {
			return say(msg)
		}
		evs := events(last.content)
		if len(evs) == 0 {
			return say("Nothing is scheduled then.")
		}
		var lines []string
		for i, e := range evs {
			if i == 10 {
				lines = append(lines, "…")
				break
			}
			lines = append(lines, e.LocalStart+" "+e.Title)
		}
		return say("You have " + strconv.Itoa(len(evs)) + " event(s):\n" + strings.Join(lines, "\n"))
	}
	return say(demoHelp)
}

type event struct {
	ID         string `json:"id"`
	Start      string `json:"start"`
	End        string `json:"end"`
	LocalStart string `json:"local_start"`
	Title      string `json:"title"`
}

// events reads a list_events result. Each entry is JSON inside untrusted tags.
func events(content string) []event {
	var v struct {
		Events []string `json:"events"`
	}
	if json.Unmarshal([]byte(content), &v) != nil {
		return nil
	}
	var out []event
	for _, s := range v.Events {
		s = strings.TrimSuffix(strings.TrimPrefix(s[strings.Index(s, ">")+1:], ""), "</untrusted>")
		var e event
		if json.Unmarshal([]byte(s), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// change handles move and cancel. The event may be on another day than the
// target, so it looks through this week and next week.
func (d demoRun) change(action, title, when string) Response {
	if len(d.results) == 0 {
		in := []any{map[string]string{"expression": "this week"}, map[string]string{"expression": "next week"}}
		if action == "move" {
			in = append(in, map[string]string{"expression": when})
		}
		return d.call("resolve_time", in...)
	}
	if len(d.of("propose_change")) > 0 {
		return d.outcome()
	}
	if len(d.of("list_events")) == 0 {
		rs := d.of("resolve_time")
		var weeks []any
		for _, c := range rs[:2] {
			var v struct{ Range *span }
			if msg, ok := toolError(c); ok {
				return say(msg)
			}
			if json.Unmarshal([]byte(c), &v) != nil || v.Range == nil {
				return say("I could not look at your calendar.")
			}
			weeks = append(weeks, v.Range)
		}
		if action == "move" {
			if _, problem := resolved(rs[2]); problem != "" {
				return say(problem)
			}
		}
		return d.call("list_events", weeks...)
	}
	var match []event
	seen := map[string]bool{}
	for _, c := range d.of("list_events") {
		if msg, ok := toolError(c); ok {
			return say(msg)
		}
		for _, e := range events(c) {
			if !seen[e.ID] && strings.Contains(strings.ToLower(e.Title), strings.ToLower(title)) {
				seen[e.ID] = true
				match = append(match, e)
			}
		}
	}
	switch len(match) {
	case 0:
		return say("I could not find an event called \"" + title + "\" this week or next week.")
	case 1:
	default:
		return say("I found " + strconv.Itoa(len(match)) + " events that match \"" + title + "\". Please use the full title.")
	}
	in := map[string]any{"action": action, "event_id": match[0].ID}
	if action == "move" {
		s, _ := resolved(d.of("resolve_time")[2])
		in["start"], in["zone"] = s.Start, s.Zone
	}
	return d.call("propose_change", in)
}

// outcome answers from the result of propose_change.
func (d demoRun) outcome() Response {
	var in struct{ Action string }
	for _, c := range d.calls {
		if c.Name == "propose_change" {
			_ = json.Unmarshal(c.Input, &in)
		}
	}
	rs := d.of("propose_change")
	if len(rs) == 0 {
		return say(demoHelp)
	}
	var v struct {
		Status, Reason, Message string
		Error                   *struct{ Message string }
	}
	if json.Unmarshal([]byte(rs[len(rs)-1]), &v) != nil {
		return say("I could not read the result.")
	}
	switch {
	case v.Error != nil:
		return say("I could not prepare that change: " + v.Error.Message)
	case v.Status == "committed":
		past := map[string]string{"create": "created", "move": "moved", "cancel": "cancelled"}[in.Action]
		return say("Done: the event was " + past + ".")
	case v.Status == "rejected":
		out := "OK, I left it unchanged."
		if v.Reason != "" {
			out += " Reason: " + v.Reason
		}
		return say(out)
	case v.Status == "failed":
		return say("That change was not made: " + v.Message)
	}
	return say("That change is no longer open.")
}

// Name returns "demo".
func (Demo) Name() string { return "demo" }
