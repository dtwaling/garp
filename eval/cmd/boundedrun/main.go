// boundedrun executes QA commands under a shared finite resource profile.
// An expected "exited" outcome includes nonzero parser rejection exits; it is
// not an assertion of product correctness. Raw output is retained in evidence.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"garp/eval/internal/boundedrun"
)

type paths []string

func (p *paths) String() string     { return fmt.Sprint([]string(*p)) }
func (p *paths) Set(s string) error { *p = append(*p, s); return nil }

type entry struct {
	Label    string             `json:"label"`
	Source   string             `json:"source"`
	Argv     []string           `json:"argv"`
	Dir      string             `json:"dir"`
	Fixtures []string           `json:"fixtures"`
	Expect   boundedrun.Outcome `json:"expect"`
}

func (e *entry) validate() error {
	if len(e.Argv) == 0 || e.Argv[0] == "" {
		return errors.New("entry requires a nonempty argv")
	}
	if e.Expect == "" {
		e.Expect = boundedrun.OutcomeExited
	}
	switch e.Expect {
	case boundedrun.OutcomeExited, boundedrun.OutcomeSignaled, boundedrun.OutcomeMemoryLimit, boundedrun.OutcomeTasksLimit, boundedrun.OutcomeOutputLimit, boundedrun.OutcomeDeadlineExceeded:
		return nil
	default:
		return fmt.Errorf("invalid expected outcome %q: setup, cancellation and cleanup failures cannot be expected successes", e.Expect)
	}
}
func readBatch(path string) ([]entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []entry
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var e entry
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("batch line %d: %w", len(entries)+1, err)
		}
		if err := e.validate(); err != nil {
			return nil, fmt.Errorf("batch line %d: %w", len(entries)+1, err)
		}
		entries = append(entries, e)
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("empty batch")
	}
	return entries, nil
}

func main() { os.Exit(run(os.Args[1:], os.Stderr)) }
func run(args []string, stderr io.Writer) (code int) {
	flags := flag.NewFlagSet("boundedrun", flag.ContinueOnError)
	flags.SetOutput(stderr)
	pf := boundedrun.BindProfileFlags(flags)
	evidence := flags.String("evidence", "", "durable evidence directory (default under TMPDIR)")
	concurrency := flags.Int("concurrency", 1, "maximum concurrent commands (1..64)")
	batch := flags.String("batch", "", "JSONL command batch (instead of -- command)")
	var fixtures paths
	flags.Var(&fixtures, "fixture", "input file to hash (repeatable)")
	source := flags.String("source", "", "command provenance")
	label := flags.String("label", "", "command label")
	expect := flags.String("expect", "exited", "expected outcome (exited includes nonzero exits)")
	systemd := flags.String("systemd-run", "", "diagnostic override of systemd-run path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	profile, err := pf.Resolve()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if *evidence == "" {
		*evidence = filepath.Join(os.TempDir(), fmt.Sprintf("garp-boundedrun-%s-%d", time.Now().UTC().Format("20060102T150405.000000000Z"), os.Getpid()))
	}
	ev, err := boundedrun.OpenEvidence(*evidence, true)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	summary := boundedrun.SessionSummary{Profile: profile, Concurrency: *concurrency}
	var rn *boundedrun.Runner
	var failure error
	// Cleanup precedes the session write. A late evidence-close error cannot
	// rewrite the exclusive session file, but always changes the process status.
	defer func() {
		report := func(err error) {
			if err != nil {
				failure = errors.Join(failure, err)
				fmt.Fprintf(stderr, "bounded execution cleanup failed: %v\n", err)
				if code != 3 {
					code = 2
				}
			}
		}
		if rn != nil {
			report(rn.Close())
			s := rn.Summary()
			summary.Backend = s.Backend
			summary.ScopeUnit = s.ScopeUnit
			summary.Runs = s.Runs
			summary.PeakMemoryBytes = s.PeakMemoryBytes
			summary.PeakTasks = s.PeakTasks
		}
		summary.ExitCode = code
		if failure != nil {
			summary.Error = failure.Error()
		}
		report(ev.WriteSession(summary))
		report(ev.Close())
	}()
	fail := func(err error) int { failure = err; fmt.Fprintln(stderr, err); return 2 }
	var entries []entry
	if *batch != "" {
		if flags.NArg() != 0 || len(fixtures) != 0 || *source != "" || *label != "" || *expect != "exited" {
			return fail(errors.New("batch cannot be combined with command or per-command flags"))
		}
		entries, err = readBatch(*batch)
		if err != nil {
			return fail(err)
		}
	} else {
		e := entry{Label: *label, Source: *source, Argv: flags.Args(), Fixtures: fixtures, Expect: boundedrun.Outcome(*expect)}
		if err = e.validate(); err != nil {
			return fail(err)
		}
		entries = []entry{e}
	}
	rn, err = boundedrun.New(boundedrun.Config{Profile: profile, Concurrency: *concurrency, Evidence: ev, SystemdRun: *systemd})
	if err != nil {
		return fail(err)
	}
	code, failure = execute(rn, entries, *concurrency, stderr)
	return code
}

// nonLimitError preserves evidence persistence failures joined to LimitError;
// matching an expected limit must never hide a failed evidence write.
func nonLimitError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*boundedrun.LimitError); ok {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var rest error
		for _, e := range joined.Unwrap() {
			rest = errors.Join(rest, nonLimitError(e))
		}
		return rest
	}
	return err
}

// execute schedules at most concurrency entries. Completion and replenishment
// share a lock: once a worker reports a breach, no queued entry is dispatched.
// The displayed run number is the batch input ordinal, not Evidence.Sequence
// (which is assigned by the shared writer in completion order).
func execute(rn *boundedrun.Runner, entries []entry, concurrency int, stderr io.Writer) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	next, code := 0, 0
	var failure error
	stopped := false
	for range min(concurrency, len(entries)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if stopped || next == len(entries) {
					mu.Unlock()
					return
				}
				i := next
				next++
				e := entries[i]
				mu.Unlock()
				res, err := rn.Run(ctx, boundedrun.Spec{Label: e.Label, Source: e.Source, Binary: e.Argv[0], Args: e.Argv[1:], Dir: e.Dir, Inputs: e.Fixtures, Expect: e.Expect})
				mu.Lock()
				unexpected := res.Outcome.IsResourceLimit() && res.Outcome != e.Expect
				if unexpected {
					code = 3
					stopped = true
					cancel()
					failure = errors.Join(failure, err)
					fmt.Fprintf(stderr, "run %d (%s): unexpected resource limit %s -- batch aborted\n", i+1, e.Label, res.Outcome)
				} else if other := nonLimitError(err); other != nil {
					if code != 3 {
						code = 2
					}
					stopped = true
					cancel()
					failure = errors.Join(failure, other)
					fmt.Fprintf(stderr, "run %d (%s): %v\n", i+1, e.Label, other)
				} else if res.Outcome != e.Expect {
					if code == 0 {
						code = 1
					}
					failure = errors.Join(failure, fmt.Errorf("run %d: expected %s, got %s", i+1, e.Expect, res.Outcome))
					fmt.Fprintf(stderr, "run %d (%s): expectation mismatch: expected %s, got %s\n", i+1, e.Label, e.Expect, res.Outcome)
				} else if res.Outcome.IsResourceLimit() {
					fmt.Fprintf(stderr, "run %d (%s): NEGATIVE CONTROL: expected %s, got %s -- not a product success\n", i+1, e.Label, e.Expect, res.Outcome)
				} else {
					fmt.Fprintf(stderr, "run %d (%s): expected %s, got %s (exit %d)\n", i+1, e.Label, e.Expect, res.Outcome, res.ExitCode)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return code, failure
}
