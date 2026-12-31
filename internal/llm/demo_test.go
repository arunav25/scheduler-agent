package llm

import (
	"context"
	"strings"
	"testing"
)

// A tool error is repeated to the user. It is never read as an empty calendar.
func TestDemoRepeatsToolError(t *testing.T) {
	const msg = "The calendar is not signed in. Ask the user to run make google-login."
	errJSON := `{"error":{"code":"calendar_not_signed_in","message":"` + msg + `"}}`
	week := `{"kind":"resolved","range":{"start":"2026-06-08T04:00:00Z","end":"2026-06-15T04:00:00Z","zone":"UTC"}}`
	for _, c := range []struct {
		name, text string
		results    []toolRes
	}{
		{"list", "list tomorrow", []toolRes{{"resolve_time", week}, {"list_events", errJSON}}},
		{"book", "book Lunch tomorrow at 1pm", []toolRes{{"resolve_time", `{"kind":"resolved","range":{"start":"2026-06-11T17:00:00Z","end":"2026-06-11T17:00:00Z","zone":"UTC"}}`}, {"find_slots", errJSON}}},
		{"move", "move Lunch to friday at 2pm", []toolRes{{"resolve_time", week}, {"resolve_time", week}, {"resolve_time", week}, {"list_events", errJSON}}},
		{"cancel", "cancel Lunch", []toolRes{{"resolve_time", week}, {"resolve_time", week}, {"list_events", errJSON}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			msgs := []Message{{Role: User, Text: c.text}}
			var calls []ToolCall
			var tools []Message
			for i, r := range c.results {
				id := string(rune('a' + i))
				calls = append(calls, ToolCall{ID: id, Name: r.name})
				tools = append(tools, Message{Role: Tool, ToolCallID: id, Text: r.content})
			}
			msgs = append(append(msgs, Message{Role: Assistant, ToolCalls: calls}), tools...)
			resp, err := Demo{}.Complete(context.Background(), Request{Messages: msgs})
			if err != nil || !strings.Contains(resp.Message.Text, msg) {
				t.Fatalf("got %q, %v", resp.Message.Text, err)
			}
		})
	}
}
