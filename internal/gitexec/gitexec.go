package gitexec

import (
	"bufio"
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
	// subprocess group is terminated and treated as a stalled connection.
	// Set to 0 to disable the stall watchdog.
	DefaultStallTimeout = 3 * time.Minute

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

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Kill the entire process group so git-remote-https, ssh, and
		// index-pack children are not orphaned holding congested connections.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = DefaultWaitDelay
}

// RunWithWatchdog executes git with ctx propagation, process-group SIGTERM
// cancellation, WaitDelay pipe cleanup, and a progress-reset stall watchdog.
func RunWithWatchdog(ctx context.Context, args []string, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	timeout := opts.StallTimeout

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var stalled atomic.Bool
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			stalled.Store(true)
			cancel()
		})
		defer timer.Stop()
	}

	cmd := exec.CommandContext(watchCtx, "git", args...)
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	configureProcessGroup(cmd)

	if opts.StdinData != "" {
		cmd.Stdin = strings.NewReader(opts.StdinData)
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return Result{ExitCode: -1, Output: err.Error()}, err
	}

	tail := newTailBuffer(maxCapturedBytes)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, err := pr.Read(tmp)
			if n > 0 {
				if timer != nil {
					timer.Reset(timeout)
				}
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
	if res.Output == "" {
		res.Output = waitErr.Error()
	}
	return res, waitErr
}

// RunStream executes git and streams stdout line-by-line to onLine without
// applying the 64 KiB tailBuffer truncation cap. Stderr is captured into Result.Output.
func RunStream(
	ctx context.Context,
	args []string,
	opts Options,
	onLine func(line string),
) (Result, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	timeout := opts.StallTimeout

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var stalled atomic.Bool
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			stalled.Store(true)
			cancel()
		})
		defer timer.Stop()
	}

	cmd := exec.CommandContext(watchCtx, "git", args...)
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = opts.Env
	}
	configureProcessGroup(cmd)

	if opts.StdinData != "" {
		cmd.Stdin = strings.NewReader(opts.StdinData)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{ExitCode: -1, Output: err.Error()}, err
	}
	errTail := newTailBuffer(maxCapturedBytes)
	cmd.Stderr = errTail

	if err := cmd.Start(); err != nil {
		return Result{ExitCode: -1, Output: err.Error()}, err
	}

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if timer != nil {
			timer.Reset(timeout)
		}
		if onLine != nil {
			onLine(scanner.Text())
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	res := Result{
		Output:  errTail.String(),
		Stalled: stalled.Load(),
	}
	if scanErr != nil && waitErr == nil {
		res.ExitCode = -1
		res.Output = scanErr.Error()
		return res, scanErr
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
	if res.Output == "" {
		res.Output = waitErr.Error()
	}
	return res, waitErr
}
