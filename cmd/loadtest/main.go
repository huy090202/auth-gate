// Command loadtest measures AuthGate's verification flow at fixed arrival rates
// (an open model): it starts verifications on a clock and never waits for
// earlier ones, so a slow server cannot hide its latency. It creates its own
// client and subjects, and removes them on every exit path.
//
//	ADMIN_KEY=... go run ./cmd/loadtest -base-url https://auth.example.com
//	ADMIN_KEY=... go run ./cmd/loadtest -base-url https://auth.example.com -cleanup
//
// The admin key comes from $ADMIN_KEY only, never argv. The client key, the
// subjects, their PINs and recovery codes stay in memory and are never printed.
// The -max-* caps bound what one run can cost; scripts/perf/loadtest.sh lifts
// them only with --i-know.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config is the parsed command line.
type Config struct {
	BaseURL     string
	Rates       []int
	Step        time.Duration
	Ramp        bool
	Subjects    int
	Out         string
	Cleanup     bool
	MaxRate     int
	MaxStep     time.Duration
	MaxRequests int64
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := run(ctx, os.Args[1:], Deps{
		AdminKey: os.Getenv("ADMIN_KEY"),
		Clock:    realClock{},
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
	})
	stop()
	os.Exit(code)
}

// errUsage marks a command line that is wrong or over a cap: exit 2.
var errUsage = errors.New("usage")

// parseConfig reads args and checks them against the caps, so a run over a
// cap is refused before anything is created.
func parseConfig(args []string, stderr io.Writer) (Config, error) {
	var c Config
	fs := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.BaseURL, "base-url", "", "auth-gate base URL (required)")
	rates := fs.String("rates", "5,10,20", "fixed arrival rates, verifications per second, comma separated")
	fs.DurationVar(&c.Step, "step", 3*time.Minute, "how long each fixed rate runs")
	fs.BoolVar(&c.Ramp, "ramp", false, "after the fixed rates, add 5 per second each minute until the server degrades or a cap is reached")
	fs.IntVar(&c.Subjects, "subjects", 200, "subjects to seed")
	fs.StringVar(&c.Out, "out", "loadtest.json", "JSON results file")
	fs.BoolVar(&c.Cleanup, "cleanup", false, "only delete every client named loadtest-*, for a run that was killed hard")
	fs.IntVar(&c.MaxRate, "max-rate", 50, "cap: highest rate, verifications per second")
	fs.DurationVar(&c.MaxStep, "max-step", 5*time.Minute, "cap: longest -step")
	fs.Int64Var(&c.MaxRequests, "max-requests", 200000, "cap: verifications started in one run")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	bad := func(format string, a ...any) (Config, error) {
		return c, fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
	}
	if fs.NArg() > 0 {
		return bad("unexpected argument %q", fs.Arg(0))
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.BaseURL == "" {
		return bad("-base-url is required")
	}
	if c.Cleanup {
		return c, nil
	}
	for f := range strings.SplitSeq(*rates, ",") {
		r, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || r < 1 {
			return bad("-rates: %q is not a positive whole number", f)
		}
		c.Rates = append(c.Rates, r)
	}
	switch {
	case c.Step <= 0:
		return bad("-step must be above 0")
	case c.Subjects < 1:
		return bad("-subjects must be at least 1")
	}
	for _, r := range c.Rates {
		if r > c.MaxRate {
			return bad("rate %d is above -max-rate %d", r, c.MaxRate)
		}
	}
	if c.Step > c.MaxStep {
		return bad("-step %s is above -max-step %s", c.Step, c.MaxStep)
	}
	// Ruling A: the planned total counts the fixed rates; the ramp checks the
	// cap as it goes.
	var planned int64
	for _, r := range c.Rates {
		planned += starts(r, c.Step)
	}
	if planned > c.MaxRequests {
		return bad("%d planned verifications are above -max-requests %d", planned, c.MaxRequests)
	}
	return c, nil
}

// starts is how many verifications rate starts over d.
func starts(rate int, d time.Duration) int64 {
	return int64(float64(rate) * d.Seconds())
}
