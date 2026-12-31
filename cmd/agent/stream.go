package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// follow reads the event stream until the server reports a state that needs
// the user (a waiting draft) or an idle thread. It prints each step once. A
// dropped connection reconnects with Last-Event-ID, with a wait of 1 to 5 s.
func (c *cli) follow(ctx context.Context) (state, error) {
	wait := c.retry
	for {
		st, ok, err := c.readStream(ctx)
		if ctx.Err() != nil {
			return state{}, ctx.Err()
		}
		var refused refusedError
		if errors.As(err, &refused) {
			return state{}, refused
		}
		if ok {
			return st, nil
		}
		if err != nil {
			fmt.Fprintln(c.out, "(connection lost, retrying)")
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return state{}, ctx.Err()
		}
		wait = min(wait*2, 5*time.Second)
	}
}

// refusedError is a stream refusal that a retry cannot fix.
type refusedError string

func (e refusedError) Error() string { return string(e) }

// readStream makes one connection. ok is true when it ended on a final state.
func (c *cli) readStream(ctx context.Context) (st state, ok bool, err error) {
	req, err := c.api.request(ctx, "GET", "/threads/"+c.thread+"/events", nil)
	if err != nil {
		return st, false, err
	}
	if c.last > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(c.last, 10))
	}
	hc := &http.Client{} // no timeout: the stream is long-lived
	resp, err := hc.Do(req)
	if err != nil {
		return st, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		var e struct {
			Error struct{ Message string }
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		return st, false, refusedError(fmt.Sprintf("%s (%d)", clean(e.Error.Message), resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return st, false, fmt.Errorf("stream answered %d", resp.StatusCode)
	}
	var name string
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			data := []byte(line[len("data: "):])
			switch name {
			case "step":
				var s stepView
				if json.Unmarshal(data, &s) == nil {
					c.printStep(s)
				}
			case "state":
				var s state
				if json.Unmarshal(data, &s) == nil && (s.Status == "idle" || s.Status == "waiting_approval" || s.Status == "not_confirmed") {
					return s, true, nil
				}
			}
		}
	}
	return st, false, sc.Err()
}

// clean removes control, escape, bidirectional and zero-width characters from
// text that came from the server, because titles and model text are untrusted.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), // C0, DEL, C1 and ESC
			r == 0x061C, r == 0x200E, r == 0x200F, r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF,
			r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x2028, r == 0x2029:
			return -1
		}
		return r
	}, s)
}
