package resumable

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
)

const (
	DefaultHistoryStep = 64
	MinHistoryStep     = 1
	MaxHistoryStep     = 16384

	DefaultBlobBatch = 128
	MinBlobBatch     = 1
	MaxBlobBatch     = 2048

	InitialBackoff = 1 * time.Second
	MaxBackoff     = 30 * time.Second
	JitterRatio    = 0.15
)

// Runner abstracts git command execution for testing.
type Runner func(ctx context.Context, args []string, opts gitexec.Options) (gitexec.Result, error)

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
}

// Fetch executes the 4-phase sabr-inspired resumable fetch for one project.
func Fetch(ctx context.Context, cfg Config) (*State, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	if cfg.LogWriter == nil {
		cfg.LogWriter = io.Discard
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = gitexec.DefaultStallTimeout
	}
	execFn := cfg.Runner
	if execFn == nil {
		execFn = gitexec.RunWithWatchdog
	}

	statePath := filepath.Join(cfg.ObjDir, StateFilename)
	env := buildGitEnv(cfg.GitDir, filepath.Join(cfg.ObjDir, "objects"))

	st := LoadState(statePath, cfg.RemoteName, cfg.Depth, cfg.UseFilter)
	if cfg.Depth != st.DepthTarget {
		st.DepthTarget = cfg.Depth
	}
	if !cfg.UseFilter {
		st.UseFilter = false
	}

	logf := func(format string, args ...any) {
		if !cfg.Quiet {
			_, _ = fmt.Fprintf(cfg.LogWriter, "[%s] "+format+"\n", append([]any{cfg.ProjectName}, args...)...)
		}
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
			res, _ := execFn(ctx, buildArgs(), gitexec.Options{
				Env:          env,
				StdinData:    stdinData,
				StallTimeout: cfg.StallTimeout,
			})
			if ctx.Err() != nil && !res.Stalled {
				return ctx.Err()
			}
			if res.ExitCode == 0 {
				return nil
			}

			var kind ErrorKind
			var reason string
			if res.Stalled {
				kind = KindTransient
				reason = fmt.Sprintf("stalled after %s", cfg.StallTimeout.Round(time.Second))
			} else {
				kind = Classify(res.Output, res.ExitCode)
				reason = lastLine(res.Output, res.ExitCode)
			}

			if kind == KindNoFilter && allowNoFilter && st.UseFilter {
				logf("remote does not support --filter=blob:none; falling back to full history steps")
				st.UseFilter = false
				_ = st.Save(statePath)
				continue
			}
			if kind == KindFatal {
				logf("fatal error during %s: %s", label, reason)
				return fmt.Errorf("%s: %s", label, reason)
			}

			attempts++
			st.DropsSurvived++
			if onDrop != nil {
				onDrop()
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

	// Phase 3: Fetch missing blobs in adaptive batches via `git fetch --stdin`.
	if st.Phase == PhaseBlobs {
		refs := localRefsFromSpecs(cfg.RefSpecs)
		if len(refs) == 0 {
			refs = []string{"FETCH_HEAD"}
		}
		missing := listMissingBlobs(ctx, execFn, env, refs)
		if len(missing) > 0 {
			logf("phase 3/3: %d missing blobs (batch=%d)", len(missing), st.BlobBatch)
			total := len(missing)
			for idx := 0; idx < total; {
				batchSize := min(st.BlobBatch, total-idx)
				batch := missing[idx : idx+batchSize]
				payload := strings.Join(batch, "\n") + "\n"
				err := runRetry(
					fmt.Sprintf("blob batch %d-%d/%d", idx+1, idx+batchSize, total),
					func() []string {
						return []string{
							"fetch", "--progress", "--no-tags", "--no-auto-gc",
							"--recurse-submodules=no", "--stdin", cfg.RemoteName,
						}
					},
					payload,
					func() {
						st.BlobBatch = max(MinBlobBatch, st.BlobBatch/2)
					},
					false,
				)
				if err != nil {
					return st, err
				}
				idx += batchSize
				st.BlobsFetched += batchSize
				st.BlobBatch = min(MaxBlobBatch, st.BlobBatch*2)
				_ = st.Save(statePath)
			}
		}
		st.Phase = PhaseDone
		_ = st.Save(statePath)
	}

	// Phase 4: Clean up state file after success.
	ClearState(statePath)
	if st.DropsSurvived > 0 {
		logf("complete (survived %d drops)", st.DropsSurvived)
	}
	return st, nil
}

func buildGitEnv(gitDir, objectsDir string) []string {
	env := os.Environ()
	env = append(env,
		"GIT_DIR="+gitDir,
		"GIT_OBJECT_DIRECTORY="+objectsDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_HTTP_LOW_SPEED_LIMIT=1",
		"GIT_HTTP_LOW_SPEED_TIME=60",
	)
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

func listMissingBlobs(ctx context.Context, execFn Runner, env []string, refs []string) []string {
	args := append([]string{"rev-list", "--objects", "--missing=print", "--no-object-names"}, refs...)
	res, _ := execFn(ctx, args, gitexec.Options{
		Env:          env,
		StallTimeout: 60 * time.Second,
	})
	if res.ExitCode != 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var missing []string
	for _, line := range strings.Split(res.Output, "\n") {
		if !strings.HasPrefix(line, "?") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "?"))
		if len(fields) == 0 {
			continue
		}
		oid := fields[0]
		if _, ok := seen[oid]; !ok {
			seen[oid] = struct{}{}
			missing = append(missing, oid)
		}
	}
	return missing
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
