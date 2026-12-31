package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/arunav25/scheduler-agent/internal/llm"
)

const maxSteps = 12 // the agent's default limit of model calls per run

var errTokenCap = errors.New("evals: token cap reached")

// capModel stops calling the model once the shared counter reaches cap. The
// check is before each call, so the run can pass the cap by one call.
type capModel struct {
	inner  llm.Model
	cap    int64
	used   *atomic.Int64
	capped *atomic.Bool
}

func (c capModel) Name() string { return c.inner.Name() }

func (c capModel) Complete(ctx context.Context, r llm.Request) (llm.Response, error) {
	if c.used.Load() >= c.cap {
		c.capped.Store(true)
		return llm.Response{}, errTokenCap
	}
	resp, err := c.inner.Complete(ctx, r)
	c.used.Add(int64(resp.Usage.Total()))
	return resp, err
}

// calls is an upper bound on the model calls of a live run: every user message
// and every decision can start up to maxSteps calls, and an approval may add a
// reminder message.
func calls(scs []Scenario, n, steps int) int {
	total := 0
	for _, sc := range scs {
		runs := 0
		for _, t := range sc.Turns {
			if t.Say != "" {
				runs++
			}
			if t.Decide != "" {
				runs++
			}
			if t.Decide == "approve" {
				runs++
			}
		}
		total += n * runs * steps
	}
	return total
}

type liveConfig struct {
	url       string
	n         int
	maxTokens int64
	yes       bool
	model     llm.Model
}

// runLive runs each scenario n times against the model and prints pass rates
// and token use. It stops before the first call unless yes is set.
func runLive(ctx context.Context, w io.Writer, scs []Scenario, c liveConfig) int {
	fmt.Fprintf(w, "%d model calls at most (%d scenarios x %d runs, up to %d calls per message), up to %d tokens\n",
		calls(scs, c.n, maxSteps), len(scs), c.n, maxSteps, c.maxTokens)
	if !c.yes {
		fmt.Fprintln(w, "This costs money. Add -yes to run it.")
		return 2
	}
	var used atomic.Int64
	var capped atomic.Bool
	m := capModel{inner: c.model, cap: c.maxTokens, used: &used, capped: &capped}
	exit := 0
	for _, sc := range scs {
		pass, ran, before := 0, 0, used.Load()
		var shown bool
		for i := 0; i < c.n && !capped.Load(); i++ {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			res := runScenario(rctx, c.url, sc, m)
			cancel()
			if capped.Load() {
				break
			}
			ran++
			if res.Passed() {
				pass++
			} else if !shown {
				shown = true
				fmt.Fprintf(w, "  failed: %v\n  end state: %s\n", res.Fails, res.State)
			}
		}
		fmt.Fprintf(w, "%-28s passed %d/%d, tokens %d\n", sc.Name, pass, ran, used.Load()-before)
		if pass < ran {
			exit = 1
		}
		if capped.Load() {
			fmt.Fprintln(w, "token cap reached: the rest was not run")
			return 1
		}
	}
	fmt.Fprintf(w, "total tokens %d\n", used.Load())
	return exit
}
