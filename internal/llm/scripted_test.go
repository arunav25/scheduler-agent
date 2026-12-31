package llm

import (
	"context"
	"errors"
	"testing"
)

func TestScripted(t *testing.T) {
	m := NewScripted(
		Reply{Resp: Response{Message: Message{Role: Assistant, Text: "one"}}},
		Reply{Resp: Response{Message: Message{Role: Assistant, Text: "two"}}},
	)
	msgs := []Message{{Role: User, Text: "hi"}}
	for _, want := range []string{"one", "two"} {
		got, err := m.Complete(context.Background(), Request{Messages: msgs})
		if err != nil || got.Message.Text != want {
			t.Fatalf("got %q, %v; want %q", got.Message.Text, err, want)
		}
		msgs = append(msgs, got.Message)
	}
	if _, err := m.Complete(context.Background(), Request{}); !errors.Is(err, ErrScriptExhausted) {
		t.Fatalf("err = %v, want ErrScriptExhausted", err)
	}
	reqs := m.Requests()
	if len(reqs) != 3 || len(reqs[0].Messages) != 1 || len(reqs[1].Messages) != 2 {
		t.Fatalf("recorded requests do not keep their own messages: %+v", reqs)
	}
}
