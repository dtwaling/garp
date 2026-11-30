package boundedrun

import (
	"bytes"
	"sync"
)

// limitedBuffer retains a prefix and accepts/discards the rest so io.Copy can
// drain a pipe after a breach. Use one writer per stream and read its fields only
// after that writer finishes. capBytes must be positive (Profile.Validate).
// onExceed must return promptly; it requests termination, not waits for exit.
type limitedBuffer struct {
	capBytes  int64
	onExceed  func()
	buf       bytes.Buffer
	truncated bool
	once      sync.Once
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.capBytes - int64(b.buf.Len())
	keep := n
	if int64(keep) > remaining {
		keep = int(remaining)
	}
	if keep > 0 {
		_, _ = b.buf.Write(p[:keep])
	}
	if keep < n {
		b.truncated = true
		b.once.Do(func() {
			if b.onExceed != nil {
				b.onExceed()
			}
		})
	}
	return n, nil
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }
