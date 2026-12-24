package resumable

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
)

const (
	DefaultHistoryStep = 64
	MinHistoryStep     = 1
	MaxHistoryStep     = 16384

	DefaultBlobBatch = 512
	MinBlobBatch     = 1
	MaxBlobBatch     = 16384
	BlobWorkers      = 4

	InitialBackoff = 1 * time.Second
	MaxBackoff     = 30 * time.Second
	JitterRatio    = 0.15
)

// Runner abstracts git command execution for testing.
type Runner func(ctx context.Context, args []string, opts gitexec.Options) (gitexec.Result, error)

// StreamRunner abstracts line-streaming git commands for testing.
type StreamRunner func(ctx context.Context, args []string, opts gitexec.Options, onLine func(string)) (gitexec.Result, error)

// Config configures a single project's resumable fetch.
type Config struct {
	ProjectName  string
	GitDir       string
	ObjDir       string
	RemoteName   string
	RefSpecs     []string
	Depth        int  // 0 = full history
	UseFilter    bool // true = --filter=blob:none during init/history
	WantBlobless bool // true = skip Phase 3 blob download
	Tags         bool
	Force        bool
	Prune        bool
	StallTimeout time.Duration
	MaxRetries   int // 0 = unlimited transient retries
	Quiet        bool
	Verbose      bool
	LogWriter    io.Writer
	Runner       Runner
	StreamRunner StreamRunner
	SpeedStats   *SpeedStats
	OnRetry      func()
}

// Fetch executes the 4-phase sabr-inspired resumable fetch for one project.
// The returned State includes TargetOID captured before Phase 3 so callers
// never rely on FETCH_HEAD after blob-only fetches.
func Fetch(ctx context.Context, cfg Config) (*State, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	if cfg.LogWriter == nil {
		cfg.LogWriter = io.Discard
	}
	// StallTimeout <= 0 disables the stall watchdog.
	if cfg.StallTimeout < 0 {
		cfg.StallTimeout = 0
	}
	execFn := cfg.Runner
	if execFn == nil {
		execFn = gitexec.RunWithWatchdog
	}
	streamFn := cfg.StreamRunner
	if streamFn == nil {
		streamFn = gitexec.RunStream
	}

	// Store resumable state inside the project's own .git directory so
	// multiple checkouts sharing a remote project name never race.
	statePath := filepath.Join(cfg.GitDir, StateFilename)
	env := buildGitEnv(cfg.GitDir, filepath.Join(cfg.ObjDir, "objects"), cfg.StallTimeout)

	st := LoadState(statePath, cfg.RemoteName, cfg.Depth, cfg.UseFilter)
	// Handle depth target changes cleanly so Phase stays consistent.
	if cfg.Depth != st.DepthTarget {
		oldTarget := st.DepthTarget
		st.DepthTarget = cfg.Depth
		if st.Phase == PhaseBlobs || st.Phase == PhaseDone {
			if cfg.Depth == 0 || (oldTarget > 0 && cfg.Depth > oldTarget) {
				st.Phase = PhaseHistory
			}
		} else if st.Phase == PhaseHistory && cfg.Depth > 0 && st.CurrentDepth >= cfg.Depth {
			if cfg.WantBlobless || !st.UseFilter {
				st.Phase = PhaseDone
			} else {
				st.Phase = PhaseBlobs
			}
		}
		_ = st.Save(statePath)
	}
	if !cfg.UseFilter {
		st.UseFilter = false
	}

	logf := func(format string, args ...any) {
		if !cfg.Quiet {
			_, _ = fmt.Fprintf(cfg.LogWriter, "[%s] "+format+"\n", append([]any{cfg.ProjectName}, args...)...)
		}
	}
	vlogf := func(format string, args ...any) {
		if cfg.Verbose && !cfg.Quiet {
			_, _ = fmt.Fprintf(cfg.LogWriter, "[%s] [v] "+format+"\n", append([]any{cfg.ProjectName}, args...)...)
		}
	}
	var progressCb func([]byte)
	if (cfg.Verbose && !cfg.Quiet) || cfg.SpeedStats != nil {
		progressCb = func(chunk []byte) {
			if cfg.SpeedStats != nil {
				cfg.SpeedStats.Observe(chunk)
			}
			if cfg.Verbose && !cfg.Quiet {
				_, _ = cfg.LogWriter.Write(chunk)
			}
		}
	}

	vlogf("state=%s objdir=%s depth_target=%d filter=%t blobless=%t stall=%s retries=%d",
		statePath, cfg.ObjDir, st.DepthTarget, st.UseFilter, cfg.WantBlobless, cfg.StallTimeout, cfg.MaxRetries)

	// Configure partial-clone promisor settings when using --filter=blob:none.
	if st.UseFilter && cfg.Runner == nil {
		vlogf("configuring partialclone/promisor for remote %s", cfg.RemoteName)
		configurePromisor(ctx, execFn, env, cfg.RemoteName, true)
	}

	buildFetchArgs := func(useFilter bool, stepDepth int) []string {
		args := []string{"fetch", "--progress", "--no-auto-gc"}
		if useFilter {
			args = append(args, "--filter=blob:none")
		}
		if stepDepth > 0 {
			args = append(args, "--depth="+strconv.Itoa(stepDepth))
		}
		args = append(args, "--update-head-ok")
		if cfg.Force {
			args = append(args, "--force")
		}
		if cfg.Prune {
			args = append(args, "--prune")
		}
		args = append(args, "--recurse-submodules=no")
		if cfg.Tags {
			args = append(args, "--tags")
		} else {
			args = append(args, "--no-tags")
		}
		args = append(args, cfg.RemoteName)
		args = append(args, cfg.RefSpecs...)
		return args
	}

	runRetry := func(label string, buildArgs func() []string, stdinData string, onDrop func(), allowNoFilter bool) error {
		backoff := InitialBackoff
		attempts := 0
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			cmdArgs := buildArgs()
			vlogf("> git %s", strings.Join(cmdArgs, " "))
			cmdStart := time.Now()
			res, runErr := execFn(ctx, cmdArgs, gitexec.Options{
				Env:          env,
				StdinData:    stdinData,
				StallTimeout: cfg.StallTimeout,
				OnProgress:   progressCb,
			})
			vlogf("< exit=%d stalled=%t elapsed=%s", res.ExitCode, res.Stalled, time.Since(cmdStart).Round(time.Millisecond))
			if ctx.Err() != nil && !res.Stalled {
				return ctx.Err()
			}
			if res.ExitCode == 0 {
				return nil
			}

			var kind ErrorKind
			var reason string
			shrinkBatch := true
			if res.Stalled {
				kind = KindTransient
				reason = fmt.Sprintf("stalled after %s", cfg.StallTimeout.Round(time.Second))
			} else {
				outMsg := res.Output
				if outMsg == "" && runErr != nil {
					outMsg = runErr.Error()
				}
				kind = Classify(outMsg, res.ExitCode)
				reason = lastLine(outMsg, res.ExitCode)
				if IsConnectError(outMsg) {
					shrinkBatch = false
				}
				if cfg.Verbose && outMsg != "" && !cfg.Quiet {
					_, _ = fmt.Fprintf(cfg.LogWriter, "[%s] [v] output:\n%s\n", cfg.ProjectName, outMsg)
				}
			}

			if kind == KindNoFilter && allowNoFilter && st.UseFilter {
				logf("remote does not support --filter=blob:none; falling back to full history steps")
				st.UseFilter = false
				if cfg.Runner == nil {
					configurePromisor(ctx, execFn, env, cfg.RemoteName, false)
				}
				_ = st.Save(statePath)
				continue
			}
			if kind == KindFatal {
				logf("fatal error during %s: %s", label, reason)
				return fmt.Errorf("%s: %s", label, reason)
			}

			// Remove stale lock files left by killed/stalled git processes so
			// the retry does not loop forever on "cannot lock ref".
			vlogf("cleaning stale git lock files in %s", cfg.GitDir)
			cleanupStaleLocks(cfg.GitDir)

			attempts++
			st.DropsSurvived++
			if cfg.OnRetry != nil {
				cfg.OnRetry()
			}
			if onDrop != nil && shrinkBatch {
				onDrop()
			} else if !shrinkBatch {
				vlogf("connect/TLS error; keeping step/batch size unchanged")
			}
			_ = st.Save(statePath)

			if cfg.MaxRetries > 0 && attempts >= cfg.MaxRetries {
				logf("exceeded %d retries during %s: %s", cfg.MaxRetries, label, reason)
				return fmt.Errorf("%s: exceeded %d retries (%s)", label, cfg.MaxRetries, reason)
			}

			logf("%s interrupted (%s); retrying in %s (drops survived: %d)",
				label, reason, backoff.Round(100*time.Millisecond), st.DropsSurvived)
			if err := sleepContext(ctx, backoff); err != nil {
				return err
			}
			backoff = NextBackoff(backoff)
		}
	}

	// Phase 1: Shallow blobless bootstrap (1 commit, metadata only).
	if st.Phase == PhaseInit {
		logf("phase 1/3: latest commit metadata")
		if err := runRetry(
			"initial commit fetch",
			func() []string { return buildFetchArgs(st.UseFilter, 1) },
			"",
			nil,
			true,
		); err != nil {
			return st, err
		}
		if st.CurrentDepth < 1 {
			st.CurrentDepth = 1
		}
		captureTargetOID(ctx, execFn, env, st)
		vlogf("captured TargetOID=%s", st.TargetOID)
		if st.DepthTarget == 1 {
			if cfg.WantBlobless || !st.UseFilter {
				st.Phase = PhaseDone
			} else {
				st.Phase = PhaseBlobs
			}
		} else {
			st.Phase = PhaseHistory
		}
		_ = st.Save(statePath)
	}

	// Phase 2: Adaptive history stepping (absolute growing depth).
	if st.Phase == PhaseHistory {
		logf("phase 2/3: history steps (depth=%d, step=%d)", st.CurrentDepth, st.HistoryStep)
		for {
			nextDepth := st.CurrentDepth + st.HistoryStep
			if st.DepthTarget > 0 && nextDepth > st.DepthTarget {
				nextDepth = st.DepthTarget
			}
			err := runRetry(
				fmt.Sprintf("history depth=%d (step=%d)", nextDepth, st.HistoryStep),
				func() []string { return buildFetchArgs(st.UseFilter, nextDepth) },
				"",
				func() {
					st.HistoryStep = max(MinHistoryStep, st.HistoryStep/2)
				},
				true,
			)
			if err != nil {
				return st, err
			}

			st.CurrentDepth = nextDepth
			st.HistoryStep = min(MaxHistoryStep, st.HistoryStep*2)
			captureTargetOID(ctx, execFn, env, st)
			_ = st.Save(statePath)

			if st.DepthTarget > 0 && st.CurrentDepth >= st.DepthTarget {
				break
			}
			if !isRepoShallow(ctx, execFn, cfg.GitDir, env) {
				break
			}
			if st.HistoryStep >= MaxHistoryStep {
				err := runRetry(
					"final unshallow",
					func() []string { return buildFetchArgs(st.UseFilter, 0) },
					"",
					func() {
						st.HistoryStep = max(MinHistoryStep, st.HistoryStep/2)
					},
					true,
				)
				if err != nil {
					return st, err
				}
				captureTargetOID(ctx, execFn, env, st)
				break
			}
		}
		if cfg.WantBlobless || !st.UseFilter {
			st.Phase = PhaseDone
		} else {
			st.Phase = PhaseBlobs
		}
		_ = st.Save(statePath)
	}

	// Phase 3: Fetch missing blobs in adaptive batches via streaming rev-list +
	// `git fetch --stdin`. Uses st.TargetOID when available so FETCH_HEAD
	// overwrites cannot affect checkout.
	if st.Phase == PhaseBlobs {
		refs := []string{}
		if st.TargetOID != "" {
			refs = append(refs, st.TargetOID)
		} else {
			refs = localRefsFromSpecs(cfg.RefSpecs)
			if len(refs) == 0 {
				refs = []string{"FETCH_HEAD"}
			}
		}
		vlogf("listing missing blobs for refs=%v", refs)
		listStart := time.Now()
		missing, err := listMissingBlobs(ctx, streamFn, env, refs, cfg.StallTimeout)
		if err != nil {
			return st, fmt.Errorf("list missing blobs: %w", err)
		}
		vlogf("found %d missing blobs in %s", len(missing), time.Since(listStart).Round(time.Millisecond))
		if len(missing) > 0 {
			logf("phase 3/3: %d missing blobs (batch=%d, workers=%d)", len(missing), st.BlobBatch, min(BlobWorkers, max(1, (len(missing)+st.BlobBatch-1)/st.BlobBatch)))
			total := len(missing)
			var mu sync.Mutex
			nextIdx := 0
			var firstErr error
			batchCtx, cancelBatch := context.WithCancel(ctx)
			defer cancelBatch()

			workers := min(BlobWorkers, max(1, (total+st.BlobBatch-1)/st.BlobBatch))
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						mu.Lock()
						if firstErr != nil || nextIdx >= total {
							mu.Unlock()
							return
						}
						idx := nextIdx
						batchSize := min(st.BlobBatch, total-idx)
						nextIdx += batchSize
						batch := missing[idx : idx+batchSize]
						mu.Unlock()

						payload := strings.Join(batch, "\n") + "\n"
						label := fmt.Sprintf("blob batch %d-%d/%d", idx+1, idx+batchSize, total)
						backoff := InitialBackoff
						attempts := 0
						for {
							if err := batchCtx.Err(); err != nil {
								mu.Lock()
								if firstErr == nil {
									firstErr = err
								}
								mu.Unlock()
								return
							}
							// Use noop negotiation (same as mrzroot/sabr): without it git
							// advertises commits already fetched in Phase 1/2 and the
							// server omits blobs reachable from them, causing "Total 0" /
							// "did not send all necessary objects".
							args := []string{
								"-c", "fetch.negotiationAlgorithm=noop",
								"-c", "gc.auto=0",
								"-c", "maintenance.auto=false",
								"fetch", "--progress", "--no-write-fetch-head",
								"--no-tags", "--recurse-submodules=no",
							}
							mu.Lock()
							useFilter := st.UseFilter
							mu.Unlock()
							if useFilter {
								args = append(args, "--filter=blob:none")
							}
							args = append(args, "--stdin", cfg.RemoteName)

							vlogf("> git %s", strings.Join(args, " "))
							cmdStart := time.Now()
							res, runErr := execFn(batchCtx, args, gitexec.Options{
								Env:          env,
								StdinData:    payload,
								StallTimeout: cfg.StallTimeout,
								OnProgress:   progressCb,
							})
							vlogf("< exit=%d stalled=%t elapsed=%s", res.ExitCode, res.Stalled, time.Since(cmdStart).Round(time.Millisecond))
							if batchCtx.Err() != nil && !res.Stalled {
								mu.Lock()
								if firstErr == nil {
									firstErr = batchCtx.Err()
								}
								mu.Unlock()
								return
							}
							if res.ExitCode == 0 {
								mu.Lock()
								st.BlobsFetched += batchSize
								st.BlobBatch = min(MaxBlobBatch, st.BlobBatch*2)
								_ = st.Save(statePath)
								mu.Unlock()
								break
							}

							var kind ErrorKind
							var reason string
							shrinkBatch := true
							if res.Stalled {
								kind = KindTransient
								reason = fmt.Sprintf("stalled after %s", cfg.StallTimeout.Round(time.Second))
							} else {
								outMsg := res.Output
								if outMsg == "" && runErr != nil {
									outMsg = runErr.Error()
								}
								kind = Classify(outMsg, res.ExitCode)
								reason = lastLine(outMsg, res.ExitCode)
								if IsConnectError(outMsg) {
									shrinkBatch = false
								}
							}
							if kind == KindFatal {
								logf("fatal error during %s: %s", label, reason)
								mu.Lock()
								if firstErr == nil {
									firstErr = fmt.Errorf("%s: %s", label, reason)
								}
								mu.Unlock()
								cancelBatch()
								return
							}

							attempts++
							mu.Lock()
							st.DropsSurvived++
							drops := st.DropsSurvived
							if shrinkBatch {
								st.BlobBatch = max(MinBlobBatch, st.BlobBatch/2)
							}
							_ = st.Save(statePath)
							mu.Unlock()
							if cfg.OnRetry != nil {
								cfg.OnRetry()
							}
							if cfg.MaxRetries > 0 && attempts >= cfg.MaxRetries {
								logf("exceeded %d retries during %s: %s", cfg.MaxRetries, label, reason)
								mu.Lock()
								if firstErr == nil {
									firstErr = fmt.Errorf("%s: exceeded %d retries (%s)", label, cfg.MaxRetries, reason)
								}
								mu.Unlock()
								cancelBatch()
								return
							}
							logf("%s interrupted (%s); retrying in %s (drops survived: %d)",
								label, reason, backoff.Round(100*time.Millisecond), drops)
							if err := sleepContext(batchCtx, backoff); err != nil {
								return
							}
							backoff = NextBackoff(backoff)
						}
					}
				}()
			}
			wg.Wait()
			if firstErr != nil {
				return st, firstErr
			}
		}
		st.Phase = PhaseDone
		_ = st.Save(statePath)
	}

	// Phase 4: Clean up state file after success.
	ClearState(statePath)
	if st.DropsSurvived > 0 || cfg.Verbose {
		logf("complete (drops=%d, blobs=%d, target_oid=%s)", st.DropsSurvived, st.BlobsFetched, st.TargetOID)
	}
	return st, nil
}

func configurePromisor(ctx context.Context, execFn Runner, env []string, remoteName string, enable bool) {
	if enable {
		_, _ = execFn(ctx, []string{"config", "extensions.partialclone", remoteName}, gitexec.Options{Env: env, StallTimeout: 10 * time.Second})
		_, _ = execFn(ctx, []string{"config", "remote." + remoteName + ".promisor", "true"}, gitexec.Options{Env: env, StallTimeout: 10 * time.Second})
		_, _ = execFn(ctx, []string{"config", "remote." + remoteName + ".partialclonefilter", "blob:none"}, gitexec.Options{Env: env, StallTimeout: 10 * time.Second})
		return
	}
	_, _ = execFn(ctx, []string{"config", "--unset", "remote." + remoteName + ".promisor"}, gitexec.Options{Env: env, StallTimeout: 10 * time.Second})
	_, _ = execFn(ctx, []string{"config", "--unset", "remote." + remoteName + ".partialclonefilter"}, gitexec.Options{Env: env, StallTimeout: 10 * time.Second})
}

func captureTargetOID(ctx context.Context, execFn Runner, env []string, st *State) {
	res, err := execFn(ctx, []string{"rev-parse", "--verify", "FETCH_HEAD"}, gitexec.Options{
		Env:          env,
		StallTimeout: 10 * time.Second,
	})
	if err == nil && res.ExitCode == 0 {
		oid := strings.TrimSpace(res.Output)
		if len(oid) == 40 || len(oid) == 64 {
			st.TargetOID = oid
		}
	}
}

func cleanupStaleLocks(gitDir string) {
	candidates := []string{
		filepath.Join(gitDir, "FETCH_HEAD.lock"),
		filepath.Join(gitDir, "index.lock"),
		filepath.Join(gitDir, "shallow.lock"),
		filepath.Join(gitDir, "HEAD.lock"),
	}
	for _, p := range candidates {
		_ = os.Remove(p)
	}
}

func buildGitEnv(gitDir, objectsDir string, stallTimeout time.Duration) []string {
	env := os.Environ()
	env = append(env,
		"GIT_DIR="+gitDir,
		"GIT_OBJECT_DIRECTORY="+objectsDir,
		"GIT_TERMINAL_PROMPT=0",
	)
	if stallTimeout > 0 {
		lowSpeedSec := max(int(stallTimeout.Seconds()), 60)
		env = append(env,
			"GIT_HTTP_LOW_SPEED_LIMIT=1",
			fmt.Sprintf("GIT_HTTP_LOW_SPEED_TIME=%d", lowSpeedSec),
		)
	}
	return env
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func lastLine(out string, exitCode int) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return fmt.Sprintf("exit %d", exitCode)
}

func isRepoShallow(ctx context.Context, execFn Runner, gitDir string, env []string) bool {
	shallowFile := filepath.Join(gitDir, "shallow")
	if info, err := os.Stat(shallowFile); err == nil && info.Size() > 0 {
		return true
	}
	res, _ := execFn(ctx, []string{"rev-parse", "--is-shallow-repository"}, gitexec.Options{
		Env:          env,
		StallTimeout: 15 * time.Second,
	})
	return res.ExitCode == 0 && strings.TrimSpace(res.Output) == "true"
}

func listMissingBlobs(
	ctx context.Context,
	streamFn StreamRunner,
	env []string,
	refs []string,
	timeout time.Duration,
) ([]string, error) {
	args := append([]string{"rev-list", "--objects", "--missing=print", "--no-object-names"}, refs...)
	seen := make(map[string]struct{})
	var missing []string

	listTimeout := timeout
	if listTimeout > 0 {
		listTimeout = max(listTimeout, 60*time.Second)
	}
	res, err := streamFn(ctx, args, gitexec.Options{
		Env:          env,
		StallTimeout: listTimeout,
	}, func(line string) {
		if !strings.HasPrefix(line, "?") {
			return
		}
		fields := strings.Fields(strings.TrimPrefix(line, "?"))
		if len(fields) == 0 {
			return
		}
		oid := fields[0]
		if _, ok := seen[oid]; !ok {
			seen[oid] = struct{}{}
			missing = append(missing, oid)
		}
	})
	if err != nil || res.ExitCode != 0 {
		msg := res.Output
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git rev-list failed (exit %d): %s", res.ExitCode, msg)
	}
	return missing, nil
}

func localRefsFromSpecs(specs []string) []string {
	var refs []string
	for _, s := range specs {
		if s == "tag" {
			continue
		}
		cleaned := strings.TrimLeft(s, "+")
		if idx := strings.IndexByte(cleaned, ':'); idx >= 0 {
			dst := strings.TrimSpace(cleaned[idx+1:])
			if dst != "" && !strings.Contains(dst, "*") {
				refs = append(refs, dst)
			}
		} else if cleaned != "" && !strings.Contains(cleaned, "*") {
			refs = append(refs, cleaned)
		}
	}
	return refs
}
