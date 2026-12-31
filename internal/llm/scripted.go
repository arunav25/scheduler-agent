package llm

import (
	"context"
	"errors"
	"sync"
)

// ErrScriptExhausted means the scripted model was called more often than it
// has replies.
var ErrScriptExhausted = errors.New("llm: scripted model has no more replies")

// Reply is one scripted answer. With Block set the call waits for ctx to end
// and returns its error, which tests use to trigger timeouts.
type Reply struct {
	Resp  Response
	Block bool
}

// Scripted is a Model for tests. It replays replies in order and records each
// request.
type Scripted struct {
	mu       sync.Mutex
	replies  []Reply
	requests []Request
}

// NewScripted returns a model that replays replies in order.
func NewScripted(replies ...Reply) *Scripted { return &Scripted{replies: replies} }

// Complete records r and returns the next reply.
func (s *Scripted) Complete(ctx context.Context, r Request) (Response, error) {
	s.mu.Lock()
	s.requests = append(s.requests, copyRequest(r))
	if len(s.replies) == 0 {
		s.mu.Unlock()
		return Response{}, ErrScriptExhausted
	}
	next := s.replies[0]
	s.replies = s.replies[1:]
	s.mu.Unlock()

	if next.Block {
		<-ctx.Done()
		return Response{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	return next.Resp, nil
}

// Requests returns the requests received so far.
func (s *Scripted) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func copyRequest(r Request) Request {
	r.Messages = append([]Message(nil), r.Messages...)
	for i, m := range r.Messages {
		r.Messages[i].ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
	}
	return r
}

// Name returns "scripted".
func (*Scripted) Name() string { return "scripted" }
