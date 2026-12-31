// Command evals runs the scheduling scenarios. By default it uses a scripted
// model, so it checks the code (approval, recheck, untrusted text, the
// calendar's end state) and says nothing about how well a real model does.
// With -live it runs the same scenarios against Claude, which costs money.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/arunav25/scheduler-agent/internal/llm"
)

// newModel builds the live model. Tests replace it.
var newModel = func(key, model string) llm.Model {
	return llm.NewAnthropic(llm.AnthropicConfig{APIKey: key, Model: model})
}

func main() {
	os.Exit(run(context.Background(), os.Stdout, os.Args[1:], os.Getenv))
}

func run(ctx context.Context, w io.Writer, args []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("evals", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	live := fs.Bool("live", false, "run against the real model (costs money; needs ANTHROPIC_API_KEY)")
	yes := fs.Bool("yes", false, "with -live: confirm the cost")
	n := fs.Int("n", 1, "with -live: runs per scenario")
	maxTokens := fs.Int64("max-tokens", 500000, "with -live: token limit for the whole run")
	only := fs.String("only", "", "run one scenario by name")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	key := getenv("ANTHROPIC_API_KEY")
	if *live && key == "" {
		fmt.Fprintln(os.Stderr, "-live needs ANTHROPIC_API_KEY")
		return 2
	}
	url := getenv("TEST_DATABASE_URL")
	if url == "" {
		fmt.Fprintln(os.Stderr, "evals need TEST_DATABASE_URL (use make evals)")
		return 2
	}
	if *n < 1 || *maxTokens < 1 {
		fmt.Fprintln(os.Stderr, "-n and -max-tokens must be at least 1")
		return 2
	}
	all, err := loadScenarios()
	if err != nil {
		fmt.Fprintln(os.Stderr, "scenarios:", err)
		return 2
	}
	var scs []Scenario
	for _, sc := range all {
		if *only == "" || sc.Name == *only {
			scs = append(scs, sc)
		}
	}
	if len(scs) == 0 {
		fmt.Fprintln(os.Stderr, "no scenario matches -only")
		return 2
	}
	if *live {
		return runLive(ctx, w, scs, liveConfig{url: url, n: *n, maxTokens: *maxTokens, yes: *yes, model: newModel(key, getenv("ANTHROPIC_MODEL"))})
	}

	fmt.Fprintln(w, "This checks the code, not the model. It is not a measure of how well Claude does.")
	failed := 0
	for _, sc := range scs {
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		res := runScenario(rctx, url, sc, nil)
		cancel()
		if res.Passed() {
			fmt.Fprintf(w, "PASS %s\n", sc.Name)
			continue
		}
		failed++
		fmt.Fprintf(w, "FAIL %s\n", sc.Name)
		for _, f := range res.Fails {
			fmt.Fprintf(w, "     %s\n", f)
		}
		fmt.Fprintf(w, "     end state: %s\n", res.State)
	}
	fmt.Fprintf(w, "%d of %d scenarios passed\n", len(scs)-failed, len(scs))
	if failed > 0 {
		return 1
	}
	return 0
}
