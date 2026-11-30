// Package boundedrun defines OS-enforced subprocess resource containment for
// evaluation tooling, not a network or filesystem security sandbox.
package boundedrun

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"time"
)

var (
	ErrUnavailable    = errors.New("bounded subprocess containment unavailable")
	ErrInvalidProfile = errors.New("invalid bounded subprocess profile")
	ErrResourceLimit  = errors.New("subprocess resource limit exceeded")
)

// Profile specifies finite per-execution limits. Swap is always zero and has no
// override. Durations in evidence JSON are integer nanoseconds.
type Profile struct {
	MemoryBytes int64         `json:"memory_bytes"`
	MaxTasks    int           `json:"max_tasks"`
	CPUs        float64       `json:"cpus"`
	WallTime    time.Duration `json:"wall_time_ns"`
	StdoutBytes int64         `json:"stdout_bytes"`
	StderrBytes int64         `json:"stderr_bytes"`
}

// DefaultProfile returns initial proposed engineering defaults, not measured
// acceptance results. Callers must not automatically raise limits or retry.
func DefaultProfile() Profile {
	return Profile{MemoryBytes: 512 << 20, MaxTasks: 32, CPUs: 1, WallTime: 30 * time.Second, StdoutBytes: 8 << 20, StderrBytes: 1 << 20}
}

func (p Profile) Validate() error {
	switch {
	case p.MemoryBytes <= 0:
		return fmt.Errorf("%w: memory bytes must be positive", ErrInvalidProfile)
	case p.MaxTasks <= 0:
		return fmt.Errorf("%w: task count must be positive", ErrInvalidProfile)
	case math.IsNaN(p.CPUs) || math.IsInf(p.CPUs, 0) || p.CPUs < .01 || p.CPUs > 256:
		return fmt.Errorf("%w: CPUs must be finite and between 0.01 and 256", ErrInvalidProfile)
	case p.WallTime <= 0:
		return fmt.Errorf("%w: wall time must be positive", ErrInvalidProfile)
	case p.StdoutBytes <= 0 || p.StderrBytes <= 0:
		return fmt.Errorf("%w: stdout and stderr byte caps must be positive", ErrInvalidProfile)
	}
	return nil
}

// ProfileFlags holds flag values in CLI units until Resolve validates conversion.
type ProfileFlags struct {
	memoryMiB            int64
	tasks                int
	cpus                 float64
	wall                 time.Duration
	stdoutKiB, stderrKiB int64
}

func BindProfileFlags(fs *flag.FlagSet) *ProfileFlags {
	p := DefaultProfile()
	f := &ProfileFlags{}
	fs.Int64Var(&f.memoryMiB, "limit-memory-mib", p.MemoryBytes>>20, "finite memory limit in MiB (swap is zero)")
	fs.IntVar(&f.tasks, "limit-tasks", p.MaxTasks, "finite process/thread limit")
	fs.Float64Var(&f.cpus, "limit-cpus", p.CPUs, "CPU bandwidth limit (0.01 to 256 CPUs)")
	fs.DurationVar(&f.wall, "limit-wall", p.WallTime, "finite wall-clock deadline")
	fs.Int64Var(&f.stdoutKiB, "limit-stdout-kib", p.StdoutBytes>>10, "finite stdout cap in KiB")
	fs.Int64Var(&f.stderrKiB, "limit-stderr-kib", p.StderrBytes>>10, "finite stderr cap in KiB")
	return f
}

func (f *ProfileFlags) Resolve() (Profile, error) {
	// Check before multiplication: wrapped positive values must not become valid
	// small limits, and wrapped negative values must not evade validation.
	if f.memoryMiB <= 0 || f.memoryMiB > math.MaxInt64/(1<<20) ||
		f.stdoutKiB <= 0 || f.stdoutKiB > math.MaxInt64/(1<<10) ||
		f.stderrKiB <= 0 || f.stderrKiB > math.MaxInt64/(1<<10) {
		return Profile{}, fmt.Errorf("%w: memory/output limits must be positive and fit in int64 bytes", ErrInvalidProfile)
	}
	p := Profile{MemoryBytes: f.memoryMiB << 20, MaxTasks: f.tasks, CPUs: f.cpus, WallTime: f.wall, StdoutBytes: f.stdoutKiB << 10, StderrBytes: f.stderrKiB << 10}
	if err := p.Validate(); err != nil {
		return Profile{}, err
	}
	return p, nil
}

type Outcome string

const (
	OutcomeExited            Outcome = "exited"
	OutcomeSignaled          Outcome = "signaled"
	OutcomeMemoryLimit       Outcome = "memory_limit"
	OutcomeTasksLimit        Outcome = "tasks_limit"
	OutcomeOutputLimit       Outcome = "output_limit"
	OutcomeDeadlineExceeded  Outcome = "deadline_exceeded"
	OutcomeCanceled          Outcome = "canceled"
	OutcomeSetupFailed       Outcome = "setup_failed"
	OutcomeTerminationFailed Outcome = "termination_failed"
)

func (o Outcome) IsResourceLimit() bool {
	switch o {
	case OutcomeMemoryLimit, OutcomeTasksLimit, OutcomeOutputLimit, OutcomeDeadlineExceeded:
		return true
	}
	return false
}

// LimitError denotes a measured resource breach, not backend unavailability or
// invalid configuration. Result preserves the evidence for the failed run.
type LimitError struct {
	Label   string
	Binary  string
	Outcome Outcome
	Result  Result
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("resource limit %s for %q (%s): execution stopped; inspect bounded execution evidence before changing limits", e.Outcome, e.Label, e.Binary)
}
func (e *LimitError) Unwrap() error { return ErrResourceLimit }

type InputDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type Spec struct {
	Label  string
	Source string
	Binary string
	Args   []string
	Dir    string
	Env    []string
	Inputs []string
	Expect Outcome
}

type MemoryEvents struct {
	Low          uint64 `json:"low"`
	High         uint64 `json:"high"`
	Max          uint64 `json:"max"`
	OOM          uint64 `json:"oom"`
	OOMKill      uint64 `json:"oom_kill"`
	OOMGroupKill uint64 `json:"oom_group_kill"`
}

type CPUStat struct {
	UsageUsec     uint64 `json:"usage_usec"`
	UserUsec      uint64 `json:"user_usec"`
	SystemUsec    uint64 `json:"system_usec"`
	NrPeriods     uint64 `json:"nr_periods"`
	NrThrottled   uint64 `json:"nr_throttled"`
	ThrottledUsec uint64 `json:"throttled_usec"`
}

// Result excludes raw streams from JSON; Evidence stores retained bytes in
// separate bounded files. ExitCode should be -1 when no normal exit is known.
type Result struct {
	Stdout          []byte        `json:"-"`
	Stderr          []byte        `json:"-"`
	StdoutTruncated bool          `json:"stdout_truncated"`
	StderrTruncated bool          `json:"stderr_truncated"`
	Launched        bool          `json:"launched"`
	Outcome         Outcome       `json:"outcome"`
	ExitCode        int           `json:"exit_code"`
	Signal          string        `json:"signal,omitempty"`
	Elapsed         time.Duration `json:"elapsed_ns"`
	MemoryPeakBytes uint64        `json:"memory_peak_bytes"`
	MemoryEvents    MemoryEvents  `json:"memory_events"`
	PidsPeak        uint64        `json:"pids_peak"`
	PidsEventsMax   uint64        `json:"pids_events_max"`
	CPUStat         CPUStat       `json:"cpu_stat"`
	BinarySHA256    string        `json:"binary_sha256"`
	InputDigests    []InputDigest `json:"input_digests"`
	Backend         string        `json:"backend"`
	ScopeUnit       string        `json:"scope_unit"`
	LeafCgroup      string        `json:"leaf_cgroup"`
}
