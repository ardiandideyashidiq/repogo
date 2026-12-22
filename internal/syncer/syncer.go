package syncer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
	"github.com/ardiandideyashidiq/repogo/internal/manifest"
	"github.com/ardiandideyashidiq/repogo/internal/resumable"
)

// Options configures a workspace sync operation.
type Options struct {
	TopDir       string
	Jobs         int
	Depth        int
	UseFilter    bool
	WantBlobless bool
	StallTimeout time.Duration
	MaxRetries   int
	Quiet        bool
	Verbose      bool
	LogWriter    io.Writer
}

// ProjectResult reports the sync outcome for a single project.
type ProjectResult struct {
	Project       manifest.Project
	DropsSurvived int
	Err           error
}

// Summary aggregates results across all projects in a sync run.
type Summary struct {
	Total         int
	Succeeded     int
	Failed        int
	DropsSurvived int
	Results       []ProjectResult
}

// Sync downloads and checks out every project in m using a bounded worker pool.
func Sync(ctx context.Context, m *manifest.Manifest, opts Options) (*Summary, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	if opts.LogWriter == nil {
		opts.LogWriter = io.Discard
	}
	if opts.Jobs < 1 {
		opts.Jobs = 1
	}

	summary := &Summary{
		Total:   len(m.Projects),
		Results: make([]ProjectResult, len(m.Projects)),
	}
	if len(m.Projects) == 0 {
		return summary, nil
	}

	sem := make(chan struct{}, opts.Jobs)
	var wg sync.WaitGroup
	var logMu sync.Mutex

	lockedWriter := &syncWriter{mu: &logMu, w: opts.LogWriter}

	for i, proj := range m.Projects {
		if ctx.Err() != nil {
			summary.Results[i] = ProjectResult{Project: proj, Err: ctx.Err()}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			summary.Results[i] = ProjectResult{Project: proj, Err: ctx.Err()}
			continue
		}

		wg.Add(1)
		go func(idx int, p manifest.Project) {
			defer wg.Done()
			defer func() { <-sem }()

			drops, err := syncOne(ctx, opts.TopDir, p, opts, lockedWriter)
			summary.Results[idx] = ProjectResult{
				Project:       p,
				DropsSurvived: drops,
				Err:           err,
			}
		}(i, proj)
	}

	wg.Wait()

	for _, r := range summary.Results {
		summary.DropsSurvived += r.DropsSurvived
		if r.Err != nil {
			summary.Failed++
		} else {
			summary.Succeeded++
		}
	}

	if summary.Failed > 0 {
		return summary, fmt.Errorf("%d of %d projects failed to sync", summary.Failed, summary.Total)
	}
	return summary, nil
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func syncOne(ctx context.Context, topDir string, p manifest.Project, opts Options, logW io.Writer) (int, error) {
	worktree := filepath.Join(topDir, filepath.FromSlash(p.Path))
	gitDir := filepath.Join(worktree, ".git")
	objDir := filepath.Join(topDir, ".repo", "project-objects", filepath.FromSlash(p.Name)+".git")

	if err := os.MkdirAll(worktree, 0o755); err != nil {
		return 0, fmt.Errorf("mkdir worktree %s: %w", worktree, err)
	}
	if err := os.MkdirAll(filepath.Join(objDir, "objects"), 0o755); err != nil {
		return 0, fmt.Errorf("mkdir objdir %s: %w", objDir, err)
	}

	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		if _, err := gitexec.RunWithWatchdog(ctx, []string{"init", "--quiet"}, gitexec.Options{
			Dir:          worktree,
			StallTimeout: 30 * time.Second,
		}); err != nil {
			return 0, fmt.Errorf("git init %s: %w", p.Path, err)
		}
	}

	if err := ensureRemote(ctx, worktree, p.RemoteName, p.RemoteURL); err != nil {
		return 0, err
	}

	depth := opts.Depth
	if depth == 0 && p.CloneDepth > 0 {
		depth = p.CloneDepth
	}

	refspecs := buildRefSpecs(p)
	useFilter := opts.UseFilter
	if isLocalRemote(p.RemoteURL) {
		useFilter = false
	}

	st, err := resumable.Fetch(ctx, resumable.Config{
		ProjectName:  p.Name,
		GitDir:       gitDir,
		ObjDir:       objDir,
		RemoteName:   p.RemoteName,
		RefSpecs:     refspecs,
		Depth:        depth,
		UseFilter:    useFilter,
		WantBlobless: opts.WantBlobless,
		StallTimeout: opts.StallTimeout,
		MaxRetries:   opts.MaxRetries,
		Quiet:        opts.Quiet,
		Verbose:      opts.Verbose,
		LogWriter:    logW,
	})
	drops := 0
	if st != nil {
		drops = st.DropsSurvived
	}
	if err != nil {
		return drops, err
	}

	// Checkout FETCH_HEAD with lazy fetch disabled so nothing silently triggers
	// a one-shot download.
	checkoutEnv := append(os.Environ(),
		"GIT_DIR="+gitDir,
		"GIT_WORK_TREE="+worktree,
		"GIT_OBJECT_DIRECTORY="+filepath.Join(objDir, "objects"),
		"GIT_NO_LAZY_FETCH=1",
	)
	res, err := gitexec.RunWithWatchdog(ctx, []string{"checkout", "--quiet", "--force", "FETCH_HEAD"}, gitexec.Options{
		Dir:          worktree,
		Env:          checkoutEnv,
		StallTimeout: 60 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		return drops, fmt.Errorf("checkout %s: %s", p.Path, res.Output)
	}

	if err := applyLinksAndCopies(topDir, worktree, p); err != nil {
		return drops, err
	}

	return drops, nil
}

func ensureRemote(ctx context.Context, worktree, remoteName, remoteURL string) error {
	res, err := gitexec.RunWithWatchdog(ctx, []string{"remote", "get-url", remoteName}, gitexec.Options{
		Dir:          worktree,
		StallTimeout: 10 * time.Second,
	})
	if err == nil && res.ExitCode == 0 {
		if strings.TrimSpace(res.Output) != remoteURL {
			_, err = gitexec.RunWithWatchdog(ctx, []string{"remote", "set-url", remoteName, remoteURL}, gitexec.Options{
				Dir:          worktree,
				StallTimeout: 10 * time.Second,
			})
			return err
		}
		return nil
	}
	_, err = gitexec.RunWithWatchdog(ctx, []string{"remote", "add", remoteName, remoteURL}, gitexec.Options{
		Dir:          worktree,
		StallTimeout: 10 * time.Second,
	})
	return err
}

func buildRefSpecs(p manifest.Project) []string {
	rev := strings.TrimSpace(p.Revision)
	if rev == "" {
		return []string{"+refs/heads/*:refs/remotes/" + p.RemoteName + "/*"}
	}
	if strings.HasPrefix(rev, "refs/") {
		return []string{"+" + rev + ":refs/remotes/" + p.RemoteName + "/" + filepath.Base(rev)}
	}
	if isCommitSHA(rev) {
		return []string{rev}
	}
	return []string{"+refs/heads/" + rev + ":refs/remotes/" + p.RemoteName + "/" + rev}
}

func isCommitSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func isLocalRemote(u string) bool {
	return strings.HasPrefix(u, "/") || strings.HasPrefix(u, "file://")
}

func applyLinksAndCopies(topDir, worktree string, p manifest.Project) error {
	for _, cf := range p.CopyFiles {
		src := filepath.Join(worktree, filepath.FromSlash(cf.Src))
		dst := filepath.Join(topDir, filepath.FromSlash(cf.Dest))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("copyfile %s -> %s: %w", src, dst, err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return err
		}
	}
	for _, lf := range p.LinkFiles {
		src := filepath.Join(worktree, filepath.FromSlash(lf.Src))
		dst := filepath.Join(topDir, filepath.FromSlash(lf.Dest))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		_ = os.Remove(dst)
		rel, err := filepath.Rel(filepath.Dir(dst), src)
		if err != nil {
			rel = src
		}
		if err := os.Symlink(rel, dst); err != nil {
			return fmt.Errorf("linkfile %s -> %s: %w", src, dst, err)
		}
	}
	return nil
}
