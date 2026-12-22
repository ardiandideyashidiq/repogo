package gitexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// DefaultStallTimeout is the default inactivity window before a git
	// subprocess is terminated and treated as a stalled connection.
	DefaultStallTimeout = 45 * time.Second

	// DefaultWaitDelay caps how long Go waits to close inherited pipes after
	// canceling a subprocess.
	DefaultWaitDelay = 3 * time.Second

	maxCapturedBytes = 64 * 1024
)

// Options configures a single git command invocation.
type Options struct {
	Dir          string
	Env          []string
	StdinData    string
	StallTimeout time.Duration
	OnProgress   func(chunk []byte)
}

// Result holds the outcome of a git command invocation.
type Result struct {
	ExitCode int
	Output   string
	Stalled  bool
}

// tailBuffer keeps at most the last maxBytes written so noisy progress output
// cannot grow memory unboundedly across hundreds of concurrent workers.
type tailBuffer struct {
	mu       sync.Mutex
	buf      []byte
	maxBytes int
}

func newTailBuffer(maxBytes int) *tailBuffer {
	return &tailBuffer{maxBytes: maxBytes}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.maxBytes {
		b.buf = append(b.buf[:0], p[len(p)-b.maxBytes:]...)
		return len(p), nil
	}
	total := len(b.buf) + len(p)
	if total > b.maxBytes {
		drop := total - b.maxBytes
		copy(b.buf, b.buf[drop:])
		b.buf = b.buf[:len(b.buf)-drop]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.TrimSpace(b.buf))
}

// RunWithWatchdog executes git with ctx propagation, graceful SIGTERM
// cancellation, WaitDelay pipe cleanup, and a progress-reset stall watchdog.
func RunWithWatchdog(ctx context.Context, args []string, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	timeout := opts.StallTimeout
	if timeout <= 0 {
		timeout = DefaultStallTimeout
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var stalled atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer timer.Stop()

	cmd := exec.CommandContext(watchCtx, "git", args...)
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = DefaultWaitDelay

	if opts.StdinData != "" {
		cmd.Stdin = strings.NewReader(opts.StdinData)
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return Result{ExitCode: -1}, err
	}

	tail := newTailBuffer(maxCapturedBytes)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, err := pr.Read(tmp)
			if n > 0 {
				timer.Reset(timeout)
				_, _ = tail.Write(tmp[:n])
				if opts.OnProgress != nil {
					opts.OnProgress(tmp[:n])
				}
			}
			if err != nil {
				break
			}
		}
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-readDone
	_ = pr.Close()

	res := Result{
		Output:  tail.String(),
		Stalled: stalled.Load(),
	}

	if waitErr == nil {
		res.ExitCode = 0
		return res, nil
	}

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, waitErr
	}
	res.ExitCode = -1
	return res, waitErr
}
