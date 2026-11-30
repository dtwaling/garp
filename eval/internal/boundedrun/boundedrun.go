package boundedrun

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Config specifies finite containment. Concurrency must explicitly be 1..64;
// CLI callers default it to 1. Zero Grace selects five seconds. The last three
// fields are diagnostic/test seams, not alternatives to kernel containment.
// KillLeafHook, when supplied, must return promptly without blocking.
type Config struct {
	Profile      Profile
	Concurrency  int
	Grace        time.Duration
	Evidence     *Evidence
	SystemdRun   string
	CgroupRoot   string
	KillLeafHook func(leafDir string) error
}
type Summary struct {
	Backend         string
	ScopeUnit       string
	Profile         Profile
	Concurrency     int
	Runs            int
	PeakMemoryBytes uint64
	PeakTasks       uint64
}

// Runner owns one scope. Close must be checked and cancels active executions;
// it joins admitted execution cleanup and aggregate measurement collection before
// ending the holder. Preflight hashing and evidence writes are not joined, so
// callers must still join Run calls before closing their Evidence. No limit
// failure is retried. A cleanup failure poisons every subsequent launch.
type Runner struct {
	cfg              Config
	backend          *platformRunner
	slots            chan struct{}
	done             chan struct{}
	mu               sync.Mutex
	active           sync.WaitGroup // Add under mu after the closed check, after hashing.
	closed, poisoned bool
	sequence         uint64
	summary          Summary
	closeOnce        sync.Once
	closeErr         error
}

func New(cfg Config) (*Runner, error) {
	if err := cfg.Profile.Validate(); err != nil {
		return nil, err
	}
	if cfg.Concurrency < 1 || cfg.Concurrency > 64 {
		return nil, fmt.Errorf("%w: concurrency must be 1..64", ErrInvalidProfile)
	}
	if cfg.Grace == 0 {
		cfg.Grace = 5 * time.Second
	}
	if cfg.Grace < 0 || cfg.Grace > (time.Duration(math.MaxInt64)-cfg.Profile.WallTime)/3 {
		return nil, fmt.Errorf("%w: grace and wall duration overflow", ErrInvalidProfile)
	}
	if cfg.Profile.MemoryBytes > (math.MaxInt64-(32<<20))/int64(cfg.Concurrency) || cfg.Profile.MaxTasks > (math.MaxInt-16)/cfg.Concurrency {
		return nil, fmt.Errorf("%w: aggregate limits overflow", ErrInvalidProfile)
	}
	if cfg.SystemdRun == "" {
		cfg.SystemdRun = "systemd-run"
	}
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = "/sys/fs/cgroup"
	}
	r := &Runner{cfg: cfg, slots: make(chan struct{}, cfg.Concurrency), done: make(chan struct{})}
	b, err := newPlatform(cfg)
	if err != nil {
		return nil, err
	}
	r.backend = b
	r.summary = Summary{Backend: "linux-cgroup-v2", ScopeUnit: b.unitName(), Profile: cfg.Profile, Concurrency: cfg.Concurrency}
	return r, nil
}
func (r *Runner) Summary() Summary { r.mu.Lock(); defer r.mu.Unlock(); return r.summary }
func (r *Runner) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.done)
		r.mu.Unlock()
		r.active.Wait()
		r.closeErr = r.backend.close(r.cfg.Grace)
	})
	return r.closeErr
}

// Run resolves bare binary names using the harness PATH, like exec.Command;
// relative paths containing a slash are relative to Spec.Dir. The resolved
// absolute path is both hashed and launched; evidence preserves the supplied
// Spec. Relative input fixtures are likewise hashed as Spec.Dir-relative,
// matching the launched process's working directory; an empty Dir keeps
// harness-cwd behavior for both. Input digests keep the supplied path
// spelling: the record's Dir field carries the resolution base.
// Executables must remain unchanged during a run (not a security sandbox).
func (r *Runner) Run(ctx context.Context, spec Spec) (res Result, err error) {
	start := time.Now()
	admitted := false
	res = Result{ExitCode: -1, Outcome: OutcomeSetupFailed, Backend: "linux-cgroup-v2", ScopeUnit: r.backend.unitName()}
	defer func() {
		res.Elapsed = time.Since(start)
		if !res.Launched && ctx.Err() != nil {
			res.Outcome = OutcomeCanceled
			err = errors.Join(ctx.Err(), err)
		}
		if res.Outcome.IsResourceLimit() {
			err = &LimitError{Label: spec.Label, Binary: spec.Binary, Outcome: res.Outcome, Result: res}
		}
		var mem, tasks uint64
		if admitted {
			mem, tasks = r.backend.peaks()
		}
		r.mu.Lock()
		r.summary.Runs++
		r.summary.PeakMemoryBytes = max(r.summary.PeakMemoryBytes, mem)
		r.summary.PeakTasks = max(r.summary.PeakTasks, tasks)
		if res.Outcome == OutcomeTerminationFailed {
			r.poisoned = true
		}
		r.mu.Unlock()
		if admitted {
			r.active.Done()
		}
		if r.cfg.Evidence != nil {
			rec := Record{Label: spec.Label, Source: spec.Source, Binary: spec.Binary, Args: spec.Args, Dir: spec.Dir, Expected: spec.Expect, Profile: r.cfg.Profile, Result: res}
			if err != nil {
				rec.Error = err.Error()
			}
			err = errors.Join(err, r.cfg.Evidence.Write(rec, res.Stdout, res.Stderr))
		}
	}()
	// Do not start filesystem preflight for work already refused. This is not
	// execution admission: Close must not join potentially blocking file I/O.
	preflight := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed || r.poisoned {
			return fmt.Errorf("%w: runner closed or poisoned", ErrUnavailable)
		}
		return nil
	}
	if err = preflight(); err != nil {
		return
	}
	launch := spec
	if !strings.ContainsRune(launch.Binary, '/') {
		launch.Binary, err = exec.LookPath(launch.Binary)
		if err != nil {
			return
		}
		// Relative PATH entries are based on the harness cwd, not Spec.Dir.
		launch.Binary, err = filepath.Abs(launch.Binary)
		if err != nil {
			return
		}
	}
	if !filepath.IsAbs(launch.Binary) {
		launch.Binary, err = filepath.Abs(filepath.Join(spec.Dir, launch.Binary))
		if err != nil {
			return
		}
	}
	res.BinarySHA256, _, err = FileSHA256(launch.Binary)
	if err != nil {
		return
	}
	for _, path := range spec.Inputs {
		if err = preflight(); err != nil {
			return
		}
		// Prefix the working directory without lexical cleanup: symlink/..
		// must traverse the filesystem just as the unchanged input argv does.
		// Empty Dir and absolute inputs already have the correct base.
		hashPath := path
		if spec.Dir != "" && !filepath.IsAbs(hashPath) {
			hashPath = spec.Dir + string(filepath.Separator) + hashPath
		}
		hash, n, e := FileSHA256(hashPath)
		if e != nil {
			err = e
			return
		}
		res.InputDigests = append(res.InputDigests, InputDigest{Path: path, SHA256: hash, Bytes: n})
	}
	if ctx.Err() != nil {
		err = ctx.Err()
		return
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		err = ctx.Err()
		return
	case <-r.done:
		err = fmt.Errorf("%w: runner closed", ErrUnavailable)
		return
	}
	r.mu.Lock()
	if r.closed || r.poisoned {
		r.mu.Unlock()
		err = fmt.Errorf("%w: runner closed or poisoned", ErrUnavailable)
		return
	}
	r.sequence++
	seq := r.sequence
	r.active.Add(1)
	admitted = true
	r.mu.Unlock()
	err = r.backend.run(ctx, r, launch, seq, &res)
	return
}
