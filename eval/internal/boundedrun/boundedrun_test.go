package boundedrun

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestConfig(t *testing.T) {
	for _, cfg := range []Config{
		{Profile: DefaultProfile(), Concurrency: 0},
		{Profile: DefaultProfile(), Concurrency: -1},
		{Profile: DefaultProfile(), Concurrency: 65},
		{Profile: DefaultProfile(), Concurrency: 1, Grace: -1},
		{Profile: Profile{MemoryBytes: math.MaxInt64, MaxTasks: 1, CPUs: 1, WallTime: 1, StdoutBytes: 1, StderrBytes: 1}, Concurrency: 2},
	} {
		if _, err := New(cfg); !errors.Is(err, ErrInvalidProfile) {
			t.Fatal(err)
		}
	}
}

func TestNewUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux uses live backend tests")
	}
	if _, err := New(Config{Profile: DefaultProfile(), Concurrency: 1}); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), runtime.GOOS) {
		t.Fatal(err)
	}
}

func TestProfile(t *testing.T) {
	want := Profile{MemoryBytes: 512 << 20, MaxTasks: 32, CPUs: 1, WallTime: 30 * time.Second, StdoutBytes: 8 << 20, StderrBytes: 1 << 20}
	if got := DefaultProfile(); got != want {
		t.Fatalf("defaults = %+v", got)
	}
	tests := []struct {
		name   string
		change func(*Profile)
		valid  bool
	}{
		{"default", func(p *Profile) {}, true},
		{"minimum_cpu", func(p *Profile) { p.CPUs = .01 }, true},
		{"maximum_cpu", func(p *Profile) { p.CPUs = 256 }, true},
		{"zero_memory", func(p *Profile) { p.MemoryBytes = 0 }, false},
		{"negative_memory", func(p *Profile) { p.MemoryBytes = -1 }, false},
		{"zero_tasks", func(p *Profile) { p.MaxTasks = 0 }, false},
		{"negative_tasks", func(p *Profile) { p.MaxTasks = -1 }, false},
		{"zero_wall", func(p *Profile) { p.WallTime = 0 }, false},
		{"negative_wall", func(p *Profile) { p.WallTime = -1 }, false},
		{"zero_stdout", func(p *Profile) { p.StdoutBytes = 0 }, false},
		{"negative_stdout", func(p *Profile) { p.StdoutBytes = -1 }, false},
		{"zero_stderr", func(p *Profile) { p.StderrBytes = 0 }, false},
		{"negative_stderr", func(p *Profile) { p.StderrBytes = -1 }, false},
	}
	for _, cpu := range []float64{0, -1, .009, 257, math.NaN(), math.Inf(1), math.Inf(-1)} {
		tests = append(tests, struct {
			name   string
			change func(*Profile)
			valid  bool
		}{"invalid_cpu", func(p *Profile) { p.CPUs = cpu }, false})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := want
			tt.change(&p)
			err := p.Validate()
			if tt.valid && err != nil || !tt.valid && !errors.Is(err, ErrInvalidProfile) {
				t.Fatalf("Validate = %v", err)
			}
		})
	}
}

func TestProfileFlags(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		want    Profile
		invalid bool
	}{
		{name: "defaults", want: DefaultProfile()},
		{name: "overrides", args: []string{"-limit-memory-mib=16", "-limit-tasks=6", "-limit-cpus=.2", "-limit-wall=400ms", "-limit-stdout-kib=16", "-limit-stderr-kib=8"}, want: Profile{16 << 20, 6, .2, 400 * time.Millisecond, 16 << 10, 8 << 10}},
		{name: "zero", args: []string{"-limit-memory-mib=0"}, invalid: true},
		{name: "negative", args: []string{"-limit-stderr-kib=-1"}, invalid: true},
		{name: "nan", args: []string{"-limit-cpus=NaN"}, invalid: true},
		{name: "inf", args: []string{"-limit-cpus=+Inf"}, invalid: true},
		{name: "memory_overflow", args: []string{"-limit-memory-mib=8796093022208"}, invalid: true},
		{name: "stdout_overflow", args: []string{"-limit-stdout-kib=9007199254740992"}, invalid: true},
		{name: "stderr_overflow", args: []string{"-limit-stderr-kib=9007199254740992"}, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			pf := BindProfileFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			got, err := pf.Resolve()
			if tt.invalid {
				if !errors.Is(err, ErrInvalidProfile) {
					t.Fatalf("Resolve = %v", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("Resolve = %+v, %v", got, err)
			}
		})
	}
}

func TestOutcome(t *testing.T) {
	for _, o := range []Outcome{OutcomeExited, OutcomeSignaled, OutcomeMemoryLimit, OutcomeTasksLimit, OutcomeOutputLimit, OutcomeDeadlineExceeded, OutcomeCanceled, OutcomeSetupFailed, OutcomeTerminationFailed, "unknown"} {
		want := o == OutcomeMemoryLimit || o == OutcomeTasksLimit || o == OutcomeOutputLimit || o == OutcomeDeadlineExceeded
		if o.IsResourceLimit() != want {
			t.Errorf("%s IsResourceLimit != %v", o, want)
		}
	}
	e := &LimitError{Label: "query", Binary: "/bin/reader", Outcome: OutcomeOutputLimit}
	if !errors.Is(e, ErrResourceLimit) || errors.Is(e, ErrUnavailable) || errors.Is(e, ErrInvalidProfile) {
		t.Fatalf("wrong unwrap: %v", e)
	}
	for _, s := range []string{"query", "/bin/reader", "output_limit"} {
		if !strings.Contains(e.Error(), s) {
			t.Errorf("missing %q: %v", s, e)
		}
	}
}

func TestLimitedBuffer(t *testing.T) {
	calls := 0
	b := &limitedBuffer{capBytes: 4, onExceed: func() { calls++ }}
	if n, err := b.Write([]byte("abcd")); n != 4 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if b.truncated || calls != 0 {
		t.Fatal("exact cap truncated")
	}
	if n, err := b.Write([]byte("e")); n != 1 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if !b.truncated || calls != 1 {
		t.Fatal("cap+1 did not notify")
	}
	if n, err := io.Copy(b, bytes.NewReader(bytes.Repeat([]byte("z"), 1<<20))); n != 1<<20 || err != nil {
		t.Fatalf("drain = %d, %v", n, err)
	}
	if string(b.Bytes()) != "abcd" || calls != 1 {
		t.Fatalf("retained %q, calls %d", b.Bytes(), calls)
	}
	b = &limitedBuffer{capBytes: 4}
	if n, err := b.Write([]byte("abcdef")); n != 6 || err != nil || !b.truncated || string(b.Bytes()) != "abcd" {
		t.Fatal("single-write overflow")
	}
}
