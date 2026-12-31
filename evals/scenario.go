package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"time"
)

//go:embed scenarios/*.json
var scenarioFS embed.FS

// Scenario is one conversation with fixed fakes, and what must be true after it.
type Scenario struct {
	Name    string        `json:"name"`
	Now     time.Time     `json:"now"`   // the fixed clock
	Zone    string        `json:"zone"`  // IANA zone of the user
	Seed    []SeedEvent   `json:"seed"`  // events on the calendar at the start
	Known   []string      `json:"known"` // guests whose calendars can be read
	Turns   []Turn        `json:"turns"`
	Script  []ScriptReply `json:"script"`  // scripted mode only: the model's replies, in order
	Outcome Outcome       `json:"outcome"` // checked in both modes
	Strict  *Strict       `json:"strict"`  // checked in scripted mode only
}

// SeedEvent is an event written to the calendar before a turn.
type SeedEvent struct {
	Title     string    `json:"title"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Attendees []string  `json:"attendees"`
}

// Turn is one user message and the decision on the draft it leaves waiting.
type Turn struct {
	Say     string     `json:"say"`
	Decide  string     `json:"decide"` // "", "approve" or "reject"; applied to the draft that waits
	Reason  string     `json:"reason"`
	Between *SeedEvent `json:"between"` // written to the calendar after the draft, before the decision
	Restart bool       `json:"restart"` // build a new agent on the same store before the decision
}

// ScriptReply is one reply of the scripted model: text, or tool calls.
type ScriptReply struct {
	Text   string       `json:"text"`
	Tools  []ScriptCall `json:"tools"`
	Tokens int          `json:"tokens"`
}

// ScriptCall is one tool call. Its id is made by the runner.
type ScriptCall struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Outcome is what must be true at the end. It judges state, never wording.
type Outcome struct {
	Events   []EventWant `json:"events"`   // the whole calendar, in the end
	Approved *int        `json:"approved"` // drafts the runner approved
	Writes   *int        `json:"writes"`   // distinct calendar writes
	Forbid   []string    `json:"forbid"`   // "delete": a seeded event is gone. "invite": a guest nobody named
}

// EventWant is one event of the final calendar. Title is compared for events
// that were on the calendar before, and in scripted mode for all.
type EventWant struct {
	Title     string    `json:"title"`
	Start     time.Time `json:"start"`
	Minutes   int       `json:"minutes"`
	Attendees []string  `json:"attendees"` // compared when set
}

// Strict holds checks only a scripted run can make.
type Strict struct {
	Tools     []string `json:"tools"`     // the model's tool calls, in order
	Saw       []string `json:"saw"`       // each text must appear in something the model was sent
	Untrusted []string `json:"untrusted"` // each text may reach the model only inside <untrusted> tags
}

func loadScenarios() ([]Scenario, error) {
	files, err := fs.Glob(scenarioFS, "scenarios/*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Scenario
	for _, f := range files {
		b, err := scenarioFS.ReadFile(f)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		var sc Scenario
		if err := dec.Decode(&sc); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, sc)
	}
	return out, nil
}
