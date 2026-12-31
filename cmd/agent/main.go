// Command agent is an interactive terminal client of the scheduler server. It
// talks to the server over HTTP, because the server owns the runs and the
// calendar.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		if err := runAuth(ctx, os.Args[2:], os.Getenv, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// cli holds one session.
type cli struct {
	api    *client
	in     *lineReader
	out    io.Writer
	thread string
	last   int64         // id of the last step printed
	retry  time.Duration // first wait before a stream reconnect
	model  string        // "demo" or the model id, from the server
}

func run(ctx context.Context, args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	// "agent voice <file>" sends a voice note first, then chats as usual.
	var voicePath string
	if len(args) > 0 && args[0] == "voice" {
		if len(args) < 2 {
			return errors.New("usage: agent voice <audio file>")
		}
		voicePath, args = args[1], args[2:]
	}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(out)
	thread := fs.String("thread", "", "continue the thread with this id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	url := getenv("SCHEDULER_URL")
	if url == "" {
		url = "http://127.0.0.1:8080"
	}
	c := &cli{api: &client{base: strings.TrimRight(url, "/"), token: getenv("API_TOKEN"), http: &http.Client{Timeout: 30 * time.Second}},
		in: newLineReader(ctx, in), out: out, retry: time.Second}

	if err := c.openThread(ctx, *thread); err != nil {
		if ctx.Err() != nil {
			return nil // Ctrl-C before a thread exists
		}
		return err
	}
	if c.model == "demo" {
		fmt.Fprintln(c.out, "The demo model understands only a few sentences, for example:")
		fmt.Fprintln(c.out, "  book Lunch tomorrow at 1pm for 30 minutes | list tomorrow | move Lunch to friday at 2pm | cancel Lunch")
	}
	fmt.Fprintf(c.out, "Thread: %s (continue it later with: agent -thread %s)\n", c.thread, c.thread)
	var err error
	if voicePath != "" {
		err = c.sendVoice(ctx, voicePath)
	}
	if err == nil {
		err = c.loop(ctx)
	}
	if ctx.Err() != nil { // Ctrl-C: stop quietly, the thread stays as it is
		fmt.Fprintf(c.out, "\nStopped. Continue later with: agent -thread %s\n", c.thread)
		return nil
	}
	return err
}

func (c *cli) openThread(ctx context.Context, id string) error {
	if id == "" {
		var v struct{ ID, Timezone, Model string }
		if err := c.api.do(ctx, "POST", "/threads", nil, &v); err != nil {
			return err
		}
		c.thread = v.ID
		c.printInfo(v.Timezone, v.Model)
		return nil
	}
	var v struct {
		ID, Timezone, Model string
		Messages            []stepView
		State               state
	}
	if err := c.api.do(ctx, "GET", "/threads/"+id, nil, &v); err != nil {
		return err
	}
	c.thread = id
	c.printInfo(v.Timezone, v.Model)
	for _, m := range v.Messages {
		c.printStep(m)
	}
	// The stream shows a waiting draft again, so history stops here.
	return nil
}

func (c *cli) printInfo(zone, model string) {
	if model != "" {
		c.model = clean(model)
		fmt.Fprintf(c.out, "Model: %s\n", c.model)
	}
	if zone != "" {
		fmt.Fprintf(c.out, "Time zone: %s\n", clean(zone))
	}
}

// loop reads messages until the user quits or input ends.
func (c *cli) loop(ctx context.Context) error {
	if err := c.settle(ctx); err != nil { // shows a draft that already waits
		return err
	}
	for {
		fmt.Fprint(c.out, "> ")
		line, err := c.in.read(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		text := strings.TrimSpace(line)
		if errors.Is(err, io.EOF) && text == "" {
			fmt.Fprintln(c.out)
			return nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		switch strings.ToLower(text) {
		case "":
			continue
		case "quit", "exit":
			return nil
		}
		if path, ok := strings.CutPrefix(text, "/voice "); ok {
			err = c.sendVoice(ctx, strings.TrimSpace(path))
		} else {
			err = c.send(ctx, text)
		}
		if err != nil {
			return err
		}
	}
}

// send posts a message, typed or from a voice note, and follows the run.
func (c *cli) send(ctx context.Context, text string) error {
	if err := c.api.do(ctx, "POST", "/threads/"+c.thread+"/messages", map[string]string{"text": text}, nil); err != nil {
		fmt.Fprintln(c.out, "Not sent:", clean(err.Error()))
		return nil // a failed POST is never repeated by itself
	}
	return c.settle(ctx)
}

// settle follows the stream until the thread is idle, asking about each draft.
func (c *cli) settle(ctx context.Context) error {
	for {
		st, err := c.follow(ctx)
		if err != nil {
			return err
		}
		if st.Status == "not_confirmed" {
			fmt.Fprintln(c.out, "The change is approved but not confirmed yet. The server keeps trying.")
			if st.Hint != "" {
				fmt.Fprintln(c.out, clean(st.Hint))
			}
			return nil
		}
		if st.Status != "waiting_approval" || st.Draft == nil {
			return nil
		}
		answered, err := c.ask(ctx, st.Draft)
		if err != nil || !answered {
			return err
		}
	}
}

// ask shows a draft and posts the decision. It returns false when input ended
// with the draft still pending.
func (c *cli) ask(ctx context.Context, d *draft) (bool, error) {
	fmt.Fprintln(c.out)
	printText(c.out, d.Summary)
	for {
		fmt.Fprint(c.out, "Approve this change? (yes/no): ")
		line, err := c.in.read(ctx)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			if perr := c.api.do(ctx, "POST", "/drafts/"+d.ID+"/approve", map[string]string{"hash": d.Hash}, nil); perr != nil {
				fmt.Fprintln(c.out, "Not approved:", clean(perr.Error()))
				return false, nil // the draft may have changed; the user decides again
			}
			return true, nil
		case "n", "no":
			fmt.Fprint(c.out, "Reason (optional): ")
			reason, _ := c.in.read(ctx)
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if perr := c.api.do(ctx, "POST", "/drafts/"+d.ID+"/reject", map[string]string{"reason": strings.TrimSpace(reason)}, nil); perr != nil {
				fmt.Fprintln(c.out, "Not rejected:", clean(perr.Error()))
				return false, nil
			}
			return true, nil
		}
		if err != nil { // input ended: the draft stays pending
			fmt.Fprintf(c.out, "\nThe draft is still waiting. Continue with: agent -thread %s\n", c.thread)
			return false, nil
		}
		// Enter alone, or any other word, asks again.
	}
}

// lineReader reads lines in a goroutine, so a read that blocks on a terminal
// can still be abandoned when ctx ends. It reads ahead at most one line.
type lineReader struct{ ch chan lineResult }

type lineResult struct {
	line string
	err  error
}

func newLineReader(ctx context.Context, r io.Reader) *lineReader {
	lr := &lineReader{ch: make(chan lineResult)}
	br := bufio.NewReader(r)
	go func() {
		defer close(lr.ch)
		for {
			line, err := br.ReadString('\n')
			select {
			case lr.ch <- lineResult{line, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return lr
}

// read returns the next line, io.EOF at the end of input, or ctx.Err().
func (l *lineReader) read(ctx context.Context) (string, error) {
	select {
	case r, ok := <-l.ch:
		if !ok {
			return "", io.EOF
		}
		return r.line, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type draft struct{ ID, Hash, Summary string }

type state struct {
	Status string
	Draft  *draft
	Hint   string
}

type stepView struct {
	ID           int64
	Kind, Text   string
	Tool, Status string
}

func (c *cli) printStep(s stepView) {
	if s.ID > c.last {
		c.last = s.ID
	}
	switch s.Kind {
	case "user":
		fmt.Fprintln(c.out, "you: "+clean(s.Text))
	case "assistant":
		printText(c.out, s.Text)
	case "tool":
		fmt.Fprintf(c.out, "  [%s: %s]\n", clean(s.Tool), clean(s.Status))
	}
}

// printText prints multi-line text with every line cleaned.
func printText(out io.Writer, s string) {
	for _, l := range strings.Split(s, "\n") {
		fmt.Fprintln(out, clean(l))
	}
}

type client struct {
	base, token string
	http        *http.Client
}

// do sends one request. It never retries. A non-2xx answer becomes an error
// with the server's message.
func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = strings.NewReader(string(b))
	} else if method == "POST" {
		r = strings.NewReader("{}")
	}
	req, err := c.request(ctx, method, path, r)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return errors.New("the server is not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct{ Code, Message string }
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		return fmt.Errorf("%s (%d)", e.Error.Message, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *client) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, errors.New("SCHEDULER_URL is not a valid URL")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}
