//go:build !linux

package boundedrun

import (
	"context"
	"fmt"
	"runtime"
	"time"
)

type platformRunner struct{}

func unsupported() error {
	return fmt.Errorf("%w: bounded subprocess containment requires Linux cgroup v2 (current GOOS=%s)", ErrUnavailable, runtime.GOOS)
}
func newPlatform(Config) (*platformRunner, error) { return nil, unsupported() }
func (*platformRunner) unitName() string          { return "" }
func (*platformRunner) close(time.Duration) error { return unsupported() }
func (*platformRunner) peaks() (uint64, uint64)   { return 0, 0 }
func (*platformRunner) run(context.Context, *Runner, Spec, uint64, *Result) error {
	return unsupported()
}
