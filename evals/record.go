package main

import (
	"context"
	"sync"
	"time"

	"github.com/arunav25/scheduler-agent/internal/calendar"
)

// recorder logs the key of every write the agent makes to the calendar.
type recorder struct {
	calendar.Calendar
	mu   sync.Mutex
	keys map[string]bool
}

func newRecorder(c calendar.Calendar) *recorder {
	return &recorder{Calendar: c, keys: map[string]bool{}}
}

func (r *recorder) log(key string) {
	r.mu.Lock()
	r.keys[key] = true
	r.mu.Unlock()
}

// Writes returns the distinct keys written so far.
func (r *recorder) Writes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.keys))
	for k := range r.keys {
		out = append(out, k)
	}
	return out
}

func (r *recorder) Create(ctx context.Context, key string, e calendar.Event) (calendar.Event, error) {
	r.log(key)
	return r.Calendar.Create(ctx, key, e)
}

func (r *recorder) Move(ctx context.Context, key, id, version string, start, end time.Time) (calendar.Event, error) {
	r.log(key)
	return r.Calendar.Move(ctx, key, id, version, start, end)
}

func (r *recorder) Cancel(ctx context.Context, key, id, version string) error {
	r.log(key)
	return r.Calendar.Cancel(ctx, key, id, version)
}
