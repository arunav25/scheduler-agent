package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/arunav25/scheduler-agent/internal/agent"
)

// hub wakes every stream when something is saved. One channel is closed and
// replaced on each change, so waiting costs nothing and nothing leaks.
type hub struct {
	mu sync.Mutex
	ch chan struct{}
}

func newHub() *hub { return &hub{ch: make(chan struct{})} }

func (h *hub) notify() {
	h.mu.Lock()
	close(h.ch)
	h.ch = make(chan struct{})
	h.mu.Unlock()
}

func (h *hub) wait() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ch
}

// events streams a thread: the steps after Last-Event-ID, the current state,
// then every change as it is saved. Each loop takes the wake-up channel first,
// then reads, so a change during the read is never missed. Step ids come from
// the database and a thread has one writer at a time, so the ids read in order
// and each is sent once. No connection is held while waiting.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id, "thread") {
		return
	}
	if err := s.store.Thread(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	select {
	case s.streams <- struct{}{}:
		defer func() { <-s.streams }()
	default:
		writeError(w, http.StatusServiceUnavailable, "busy", "Too many open streams.")
		return
	}
	last, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if last < 0 {
		last = 0
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the server's timeouts must not cut a stream
	_ = rc.SetReadDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}

	poll, keep := time.NewTicker(s.poll), time.NewTicker(s.keepalive)
	defer poll.Stop()
	defer keep.Stop()
	var sentState string
	for {
		wake := s.hub.wait()
		// State first: an idle state implies its steps are already visible.
		state, err := s.agent.ThreadState(r.Context(), id)
		if err != nil {
			return
		}
		steps, err := s.store.StepsAfter(r.Context(), id, last)
		if err != nil {
			return
		}
		for _, st := range steps {
			last = st.ID
			v, ok := agent.ViewStep(st)
			if !ok {
				continue
			}
			b, _ := json.Marshal(v)
			if _, err := fmt.Fprintf(w, "id: %d\nevent: step\ndata: %s\n\n", st.ID, b); err != nil {
				return
			}
		}
		b, _ := json.Marshal(state)
		if cur := string(b); cur != sentState {
			sentState = cur
			if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", b); err != nil {
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
		select {
		case <-wake:
		case <-poll.C:
		case <-keep.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		}
	}
}
