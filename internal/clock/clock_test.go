package clock

import (
	"testing"
	"time"
)

func TestFakeSet(t *testing.T) {
	start := time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC)
	var c Clock = NewFake(start)
	if got := c.Now(); !got.Equal(start) {
		t.Fatalf("Now = %v, want %v", got, start)
	}
	next := start.Add(36 * time.Hour)
	c.(*Fake).Set(next)
	if got := c.Now(); !got.Equal(next) {
		t.Fatalf("Now after Set = %v, want %v", got, next)
	}
}
