package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
	"github.com/ardiandideyashidiq/repogo/internal/manifest"
	"github.com/ardiandideyashidiq/repogo/internal/resumable"
	"github.com/ardiandideyashidiq/repogo/internal/ui"
)

// Options configures a workspace sync operation.
type Options struct {
	TopDir       string
	Jobs         int
	Depth        int
	Unshallow    bool
	Force        bool
	Prune        bool
	GitLFS       bool
	UseFilter    bool
	CheckUpdates bool   // run lightweight ls-remote check for mutable refs (branches)
	SessionID    string // current sync session ID so resumed runs fast-skip completed projects
	StallTimeout time.Duration
	MaxRetries   int
	Quiet        bool
	Verbose      bool
	NoProgress   bool
	LogWriter    io.Writer
}

// ProjectResult reports the sync outcome for a single project.
type ProjectResult struct {
	Project       manifest.Project
	Skipped       bool
	DropsSurvived int
	Err           error
}

// Summary aggregates results and telemetry across all projects in a sync run.
type Summary struct {
	Total         int
	Succeeded     int
	Skipped       int
	Failed        int
	DropsSurvived int
	StartedAt     time.Time
	FinishedAt    time.Time
	Elapsed       time.Duration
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

	startedAt := time.Now()
	summary := &Summary{
		Total:     len(m.Projects),
		StartedAt: startedAt,
		Results:   make([]ProjectResult, len(m.Projects)),
	}
	if len(m.Projects) == 0 {
		summary.FinishedAt = time.Now()
		summary.Elapsed = summary.FinishedAt.Sub(summary.StartedAt)
		return summary, nil
	}
	if opts.GitLFS {
		if _, err := exec.LookPath("git-lfs"); err != nil {
			return nil, fmt.Errorf("git-lfs is enabled (--git-lfs) but not found in PATH: %w", err)
		}
	}

	sem := make(chan struct{}, opts.Jobs)
	var wg sync.WaitGroup
	var doneCount, activeCount, failedCount, retriesCount atomic.Int64

	bar := ui.NewBar(opts.LogWriter, len(m.Projects), !opts.Quiet && !opts.NoProgress)
	bar.Start()
	defer bar.Close()

	updateBar := func() {
		bar.Update(
			int(doneCount.Load()),
			int(activeCount.Load()),
			int(failedCount.Load()),
			int(retriesCount.Load()),
		)
	}

	onRetry := func() {
		retriesCount.Add(1)
		updateBar()
	}

	for i, proj := range m.Projects {
		if ctx.Err() != nil {
			summary.Results[i] = ProjectResult{Project: proj, Err: ctx.Err()}
			doneCount.Add(1)
			failedCount.Add(1)
			updateBar()
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			summary.Results[i] = ProjectResult{Project: proj, Err: ctx.Err()}
			doneCount.Add(1)
			failedCount.Add(1)
			updateBar()
			continue
		}

		wg.Add(1)
		activeCount.Add(1)
		updateBar()
		go func(idx int, p manifest.Project) {
			defer wg.Done()
			defer func() { <-sem }()

			skipped, drops, err := syncOne(ctx, opts.TopDir, p, opts, bar, onRetry)
			summary.Results[idx] = ProjectResult{
				Project:       p,
				Skipped:       skipped,
				DropsSurvived: drops,
				Err:           err,
			}
			activeCount.Add(-1)
			doneCount.Add(1)
			if err != nil {
				failedCount.Add(1)
			}
			updateBar()
		}(i, proj)
	}

	wg.Wait()

	summary.FinishedAt = time.Now()
	summary.Elapsed = summary.FinishedAt.Sub(summary.StartedAt)

	for _, r := range summary.Results {
		summary.DropsSurvived += r.DropsSurvived
		if r.Skipped {
			summary.Skipped++
		}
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

const syncedMarkerFile = "repo-synced.json"

type syncedMarker struct {
	RemoteURL string `json:"remote_url"`
	Revision  string `json:"revision"`
	Depth     int    `json:"depth"` // 0 = full history
	GitLFS    bool   `json:"git_lfs,omitempty"`
	TargetOID string `json:"target_oid,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

func readSyncedMarker(gitDir string) (syncedMarker, bool) {
	data, err := os.ReadFile(filepath.Join(gitDir, syncedMarkerFile))
	if err != nil {
		return syncedMarker{}, false
	}
	var m syncedMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return syncedMarker{}, false
	}
	return m, true
}

func hasResumableState(gitDir string) bool {
	_, err := os.Stat(filepath.Join(gitDir, resumable.StateFilename))
	return err == nil
}

func markerMatches(gitDir string, m syncedMarker, p manifest.Project, wantDepth int, wantGitLFS bool) bool {
	// Never skip if an incomplete resumable state exists.
	if hasResumableState(gitDir) {
		return false
	}
	if m.RemoteURL != p.RemoteURL || m.Revision != p.Revision {
		return false
	}
	// Full history (0) satisfies any depth request.
	depthOK := m.Depth == 0 || (wantDepth > 0 && m.Depth >= wantDepth)
	if !depthOK {
		return false
	}
	// If Git LFS is requested now, do not skip a project synced without LFS.
	if wantGitLFS && !m.GitLFS {
		return false
	}
	return true
}

func canFastSkip(gitDir string, p manifest.Project, wantDepth int, wantGitLFS bool) bool {
	m, ok := readSyncedMarker(gitDir)
	if !ok {
		return false
	}
	return markerMatches(gitDir, m, p, wantDepth, wantGitLFS)
}

func isImmutableRevision(rev string) bool {
	rev = strings.TrimSpace(rev)
	return isCommitSHA(rev) || strings.HasPrefix(rev, "refs/tags/")
}

func lsRemoteRef(rev string) string {
	rev = strings.TrimSpace(rev)
	if rev == "" || isCommitSHA(rev) {
		return ""
	}
	if strings.HasPrefix(rev, "refs/") {
		return rev
	}
	return "refs/heads/" + rev
}

func parseLSRemoteOID(output, ref string) string {
	peeled := ref + "^{}"
	var directOID string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		oid, name := fields[0], fields[1]
		if !isCommitSHA(oid) {
			continue
		}
		if name == peeled {
			return oid
		}
		if name == ref {
			directOID = oid
		}
	}
	return directOID
}

// LSRemoteOID queries remoteURL for the commit OID of rev using a lightweight
// `git ls-remote` call. Returns "" without error when rev cannot be mapped to
// a remote ref (e.g. empty revision or raw commit SHA).
func LSRemoteOID(ctx context.Context, dir, remoteURL, rev string, stallTimeout time.Duration) (string, error) {
	ref := lsRemoteRef(rev)
	if ref == "" {
		return "", nil
	}
	args := []string{"ls-remote", "--exit-code", remoteURL, ref}
	if strings.HasPrefix(ref, "refs/tags/") {
		args = append(args, ref+"^{}")
	}
	timeout := stallTimeout
	if timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	opts := gitexec.Options{
		Dir:          dir,
		Env:          append(os.Environ(), "GIT_TERMINAL_PROMPT=0"),
		StallTimeout: timeout,
	}
	res, err := gitexec.RunWithWatchdog(ctx, args, opts)
	if err != nil {
		return "", err
	}
	if res.Stalled {
		return "", fmt.Errorf("ls-remote timed out after %s", timeout.Round(time.Second))
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("ls-remote exited %d: %s", res.ExitCode, strings.TrimSpace(res.Output))
	}
	oid := parseLSRemoteOID(res.Output, ref)
	if oid == "" {
		return "", fmt.Errorf("ls-remote returned no matching OID for %s", ref)
	}
	return oid, nil
}

func localHeadOID(ctx context.Context, worktree, gitDir string) (string, error) {
	env := append(os.Environ(), "GIT_DIR="+gitDir)
	res, err := gitexec.RunWithWatchdog(ctx, []string{"rev-parse", "--verify", "HEAD"}, gitexec.Options{
		Dir:          worktree,
		Env:          env,
		StallTimeout: 10 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("rev-parse HEAD failed")
	}
	oid := strings.TrimSpace(res.Output)
	if !isCommitSHA(oid) {
		return "", fmt.Errorf("invalid HEAD OID %q", oid)
	}
	return oid, nil
}

func localIsShallow(ctx context.Context, worktree, gitDir string) bool {
	if info, err := os.Stat(filepath.Join(gitDir, "shallow")); err == nil && info.Size() > 0 {
		return true
	}
	env := append(os.Environ(), "GIT_DIR="+gitDir)
	res, err := gitexec.RunWithWatchdog(ctx, []string{"rev-parse", "--is-shallow-repository"}, gitexec.Options{
		Dir:          worktree,
		Env:          env,
		StallTimeout: 10 * time.Second,
	})
	return err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Output) == "true"
}

func remoteURLMatches(ctx context.Context, worktree, remoteName, wantURL string) bool {
	res, err := gitexec.RunWithWatchdog(ctx, []string{"remote", "get-url", remoteName}, gitexec.Options{
		Dir:          worktree,
		StallTimeout: 10 * time.Second,
	})
	return err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Output) == wantURL
}

func tryAdoptExisting(
	ctx context.Context,
	worktree, gitDir string,
	p manifest.Project,
	wantDepth int,
	wantGitLFS bool,
	opts Options,
	vlogf func(string, ...any),
) bool {
	// Never adopt when LFS is requested (cannot tell if objects were pulled),
	// when a resumable fetch is in progress, or when HEAD is missing.
	if wantGitLFS || hasResumableState(gitDir) {
		return false
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		return false
	}
	if !remoteURLMatches(ctx, worktree, p.RemoteName, p.RemoteURL) {
		return false
	}
	shallow := localIsShallow(ctx, worktree, gitDir)
	if shallow && wantDepth != 1 {
		return false
	}
	headOID, err := localHeadOID(ctx, worktree, gitDir)
	if err != nil {
		return false
	}

	targetOID := ""
	switch {
	case isCommitSHA(p.Revision):
		if !strings.EqualFold(headOID, strings.TrimSpace(p.Revision)) {
			return false
		}
		targetOID = headOID
	case opts.CheckUpdates:
		remoteOID, lsErr := LSRemoteOID(ctx, worktree, p.RemoteURL, p.Revision, opts.StallTimeout)
		if lsErr != nil || remoteOID == "" || !strings.EqualFold(headOID, remoteOID) {
			return false
		}
		targetOID = remoteOID
	default:
		return false
	}

	recordedDepth := 0
	if shallow {
		recordedDepth = 1
	}
	_ = writeSyncedMarker(gitDir, syncedMarker{
		RemoteURL: p.RemoteURL,
		Revision:  p.Revision,
		Depth:     recordedDepth,
		GitLFS:    false,
		TargetOID: targetOID,
		SessionID: opts.SessionID,
	})
	vlogf("adopted existing checkout at %s (no re-fetch needed)", targetOID)
	return true
}

func writeSyncedMarker(gitDir string, m syncedMarker) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(gitDir, syncedMarkerFile)
	tmp, err := os.CreateTemp(gitDir, syncedMarkerFile+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func syncOne(
	ctx context.Context,
	topDir string,
	p manifest.Project,
	opts Options,
	logW io.Writer,
	onRetry func(),
) (bool, int, error) {
	start := time.Now()
	worktree := filepath.Join(topDir, filepath.FromSlash(p.Path))
	gitDir := filepath.Join(worktree, ".git")
	objDir := filepath.Join(topDir, ".repo", "project-objects", filepath.FromSlash(p.Name)+".git")
	sharedObjects := filepath.Join(objDir, "objects")

	vlogf := func(format string, args ...any) {
		if opts.Verbose && !opts.Quiet {
			_, _ = fmt.Fprintf(logW, "[%s] [v] "+format+"\n", append([]any{p.Path}, args...)...)
		}
	}

	depth := opts.Depth
	if opts.Unshallow {
		depth = 0
	} else if depth == 0 {
		if p.CloneDepth > 0 {
			depth = p.CloneDepth
		} else {
			depth = 1
		}
	}

	// Fast-skip already completed projects with zero network requests when
	// resuming a session, using -no-check, or pinned to an immutable ref
	// (commit SHA / tag). For mutable refs (branches) during an update check,
	// run a cheap `git ls-remote` probe and only re-fetch when the OID moved.
	if !opts.Force {
		if marker, ok := readSyncedMarker(gitDir); ok {
			if markerMatches(gitDir, marker, p, depth, opts.GitLFS) {
				alreadyChecked := opts.SessionID != "" && marker.SessionID == opts.SessionID
				if !opts.CheckUpdates || alreadyChecked || isImmutableRevision(p.Revision) {
					vlogf("fast-skip: already synced (use -force to re-sync)")
					if opts.SessionID != "" && marker.SessionID != opts.SessionID {
						marker.SessionID = opts.SessionID
						_ = writeSyncedMarker(gitDir, marker)
					}
					return true, 0, nil
				}

				remoteOID, lsErr := LSRemoteOID(ctx, worktree, p.RemoteURL, p.Revision, opts.StallTimeout)
				if lsErr == nil && remoteOID != "" {
					localOID := marker.TargetOID
					if localOID == "" {
						localOID, _ = localHeadOID(ctx, worktree, gitDir)
					}
					if localOID != "" && strings.EqualFold(localOID, remoteOID) {
						vlogf("up-to-date: %s is still %s (skipped)", p.Revision, remoteOID)
						marker.TargetOID = remoteOID
						if opts.SessionID != "" {
							marker.SessionID = opts.SessionID
						}
						_ = writeSyncedMarker(gitDir, marker)
						return true, 0, nil
					}
					vlogf("update detected on %s: %s -> %s", p.Revision, localOID, remoteOID)
				} else if lsErr != nil {
					vlogf("ls-remote check failed (%v); falling back to sync", lsErr)
				}
			}
		} else if tryAdoptExisting(ctx, worktree, gitDir, p, depth, opts.GitLFS, opts, vlogf) {
			return true, 0, nil
		}
	}

	if err := os.MkdirAll(worktree, 0o755); err != nil {
		return false, 0, fmt.Errorf("mkdir worktree %s: %w", worktree, err)
	}
	if err := os.MkdirAll(sharedObjects, 0o755); err != nil {
		return false, 0, fmt.Errorf("mkdir objdir %s: %w", objDir, err)
	}

	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		if _, err := gitexec.RunWithWatchdog(ctx, []string{"init", "--quiet"}, gitexec.Options{
			Dir:          worktree,
			StallTimeout: 30 * time.Second,
		}); err != nil {
			return false, 0, fmt.Errorf("git init %s: %w", p.Path, err)
		}
	}

	// Wire objects/info/alternates so plain git commands (git status, git log,
	// git diff) work seamlessly inside every synced project worktree.
	if err := ensureAlternates(gitDir, sharedObjects); err != nil {
		return false, 0, err
	}
	vlogf("alternates -> %s", sharedObjects)

	if err := ensureRemote(ctx, worktree, p.RemoteName, p.RemoteURL); err != nil {
		return false, 0, err
	}

	refspecs := buildRefSpecs(p)
	useFilter := opts.UseFilter
	if isLocalRemote(p.RemoteURL) {
		useFilter = false
	}
	vlogf("sync start: remote=%s url=%s rev=%s depth=%d unshallow=%t filter=%t refspecs=%v",
		p.RemoteName, p.RemoteURL, p.Revision, depth, opts.Unshallow, useFilter, refspecs)

	st, err := resumable.Fetch(ctx, resumable.Config{
		ProjectName:  p.Path,
		GitDir:       gitDir,
		ObjDir:       objDir,
		RemoteName:   p.RemoteName,
		RefSpecs:     refspecs,
		Depth:        depth,
		UseFilter:    useFilter,
		Force:        true,
		Prune:        opts.Prune,
		StallTimeout: opts.StallTimeout,
		MaxRetries:   opts.MaxRetries,
		Quiet:        opts.Quiet,
		Verbose:      opts.Verbose,
		LogWriter:    logW,
		OnRetry:      onRetry,
	})
	drops := 0
	if st != nil {
		drops = st.DropsSurvived
	}
	if err != nil {
		return false, drops, err
	}

	checkoutTarget := "FETCH_HEAD"
	if st != nil && st.TargetOID != "" {
		checkoutTarget = st.TargetOID
	}

	// Checkout exact target OID with lazy fetch disabled so nothing silently
	// triggers a one-shot download. Checkout is a local disk operation (large
	// repos like prebuilts/clang can exceed 8 GB), so give it a generous timeout
	// and never kill it with the network stall timeout.
	checkoutArgs := []string{"checkout", "--force", checkoutTarget}
	if opts.Verbose {
		checkoutArgs = []string{"checkout", "--progress", "--force", checkoutTarget}
	} else {
		checkoutArgs = []string{"checkout", "--quiet", "--force", checkoutTarget}
	}
	vlogf("%s (GIT_NO_LAZY_FETCH=1)", strings.Join(checkoutArgs, " "))
	checkoutEnv := append(os.Environ(),
		"GIT_DIR="+gitDir,
		"GIT_WORK_TREE="+worktree,
		"GIT_OBJECT_DIRECTORY="+sharedObjects,
		"GIT_NO_LAZY_FETCH=1",
		"GIT_LFS_SKIP_SMUDGE=1",
	)
	var checkoutProgress func([]byte)
	if opts.Verbose && !opts.Quiet {
		checkoutProgress = func(chunk []byte) {
			_, _ = logW.Write(chunk)
		}
	}
	stopHeartbeat := startHeartbeat(ctx, 10*time.Second, func(elapsed time.Duration) {
		if !opts.Quiet {
			_, _ = fmt.Fprintf(logW, "[%s] still checking out... (%s elapsed)\n", p.Path, elapsed.Round(time.Second))
		}
	})
	res, err := gitexec.RunWithWatchdog(ctx, checkoutArgs, gitexec.Options{
		Dir:          worktree,
		Env:          checkoutEnv,
		StallTimeout: 10 * time.Minute,
		OnProgress:   checkoutProgress,
	})
	stopHeartbeat()
	if err != nil || res.ExitCode != 0 {
		detail := res.Output
		if res.Stalled {
			detail = "timed out waiting for checkout after 10m"
		} else if detail == "" && err != nil {
			detail = err.Error()
		}
		return false, drops, fmt.Errorf("checkout %s (%s): %s", p.Path, checkoutTarget, detail)
	}

	if opts.GitLFS {
		lfsDrops, err := pullLFS(ctx, worktree, gitDir, sharedObjects, p, opts, logW, onRetry, vlogf)
		drops += lfsDrops
		if err != nil {
			return false, drops, err
		}
	}

	if err := applyLinksAndCopies(topDir, worktree, p); err != nil {
		return false, drops, err
	}
	targetOID := ""
	if st != nil {
		targetOID = st.TargetOID
	}
	_ = writeSyncedMarker(gitDir, syncedMarker{
		RemoteURL: p.RemoteURL,
		Revision:  p.Revision,
		Depth:     depth,
		GitLFS:    opts.GitLFS,
		TargetOID: targetOID,
		SessionID: opts.SessionID,
	})
	vlogf("sync done in %s (drops=%d)", time.Since(start).Round(time.Millisecond), drops)

	return false, drops, nil
}

// EnsureAlternates writes sharedObjects into <gitDir>/objects/info/alternates.
func EnsureAlternates(gitDir, sharedObjects string) error {
	return ensureAlternates(gitDir, sharedObjects)
}

func ensureAlternates(gitDir, sharedObjects string) error {
	absShared, err := filepath.Abs(sharedObjects)
	if err != nil {
		return err
	}
	infoDir := filepath.Join(gitDir, "objects", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	altPath := filepath.Join(infoDir, "alternates")
	existing, _ := os.ReadFile(altPath)
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == absShared {
			return nil
		}
	}
	var next string
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		next = string(existing) + "\n" + absShared + "\n"
	} else {
		next = string(existing) + absShared + "\n"
	}
	return os.WriteFile(altPath, []byte(next), 0o644)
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
	if strings.HasPrefix(rev, "refs/tags/") {
		return []string{"+" + rev + ":" + rev}
	}
	if strings.HasPrefix(rev, "refs/heads/") {
		branch := strings.TrimPrefix(rev, "refs/heads/")
		return []string{"+" + rev + ":refs/remotes/" + p.RemoteName + "/" + branch}
	}
	if strings.HasPrefix(rev, "refs/") {
		return []string{"+" + rev + ":refs/remotes/" + p.RemoteName + "/" + path.Base(rev)}
	}
	if isCommitSHA(rev) {
		return []string{rev}
	}
	return []string{"+refs/heads/" + rev + ":refs/remotes/" + p.RemoteName + "/" + rev}
}

func isCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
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

func safeJoin(root, rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root %s: %q", root, rel)
	}
	target := filepath.Join(root, cleaned)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if absTarget != absRoot && !strings.HasPrefix(absTarget, absRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root %s: %q", root, rel)
	}
	return target, nil
}

func applyLinksAndCopies(topDir, worktree string, p manifest.Project) error {
	for _, cf := range p.CopyFiles {
		src, err := safeJoin(worktree, cf.Src)
		if err != nil {
			return fmt.Errorf("copyfile src: %w", err)
		}
		dst, err := safeJoin(topDir, cf.Dest)
		if err != nil {
			return fmt.Errorf("copyfile dest: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFilePreserveMode(src, dst); err != nil {
			return fmt.Errorf("copyfile %s -> %s: %w", src, dst, err)
		}
	}
	for _, lf := range p.LinkFiles {
		src, err := safeJoin(worktree, lf.Src)
		if err != nil {
			return fmt.Errorf("linkfile src: %w", err)
		}
		dst, err := safeJoin(topDir, lf.Dest)
		if err != nil {
			return fmt.Errorf("linkfile dest: %w", err)
		}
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

func copyFilePreserveMode(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func envWithoutKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return out
}

func pullLFS(
	ctx context.Context,
	worktree, gitDir, sharedObjects string,
	p manifest.Project,
	opts Options,
	logW io.Writer,
	onRetry func(),
	vlogf func(string, ...any),
) (int, error) {
	lfsEnv := append(envWithoutKey(os.Environ(), "GIT_LFS_SKIP_SMUDGE"),
		"GIT_DIR="+gitDir,
		"GIT_WORK_TREE="+worktree,
		"GIT_OBJECT_DIRECTORY="+sharedObjects,
		"GIT_LFS_FORCE_PROGRESS=1",
	)

	// Fast local check: skip network pull if the project has no LFS-tracked files.
	lsRes, lsErr := gitexec.RunWithWatchdog(ctx, []string{"lfs", "ls-files", "--name-only"}, gitexec.Options{
		Dir:          worktree,
		Env:          lfsEnv,
		StallTimeout: 30 * time.Second,
	})
	if lsErr != nil || lsRes.ExitCode != 0 {
		detail := lsRes.Output
		if detail == "" && lsErr != nil {
			detail = lsErr.Error()
		}
		return 0, fmt.Errorf("git lfs ls-files %s: %s", p.Path, detail)
	}
	if strings.TrimSpace(lsRes.Output) == "" {
		vlogf("git-lfs: no LFS files, skipping pull")
		return 0, nil
	}

	vlogf("git-lfs: pulling LFS objects from %s", p.RemoteName)
	var lfsProgress func([]byte)
	if opts.Verbose && !opts.Quiet {
		lfsProgress = func(chunk []byte) {
			_, _ = logW.Write(chunk)
		}
	}
	lfsStallTimeout := opts.StallTimeout
	if lfsStallTimeout > 0 {
		lfsStallTimeout = max(lfsStallTimeout, 60*time.Second)
	}
	backoff := resumable.InitialBackoff
	drops := 0
	for {
		stopHeartbeat := startHeartbeat(ctx, 10*time.Second, func(elapsed time.Duration) {
			if !opts.Quiet {
				_, _ = fmt.Fprintf(logW, "[%s] still pulling LFS objects... (%s elapsed)\n", p.Path, elapsed.Round(time.Second))
			}
		})
		res, err := gitexec.RunWithWatchdog(ctx, []string{"lfs", "pull", p.RemoteName}, gitexec.Options{
			Dir:          worktree,
			Env:          lfsEnv,
			StallTimeout: lfsStallTimeout,
			OnProgress:   lfsProgress,
		})
		stopHeartbeat()
		if err == nil && res.ExitCode == 0 {
			vlogf("git-lfs: pull complete (retries=%d)", drops)
			return drops, nil
		}
		if ctx.Err() != nil {
			return drops, ctx.Err()
		}
		detail := res.Output
		if res.Stalled {
			detail = "timed out waiting for git lfs pull"
		} else if detail == "" && err != nil {
			detail = err.Error()
		}
		if !res.Stalled && isLFSUnsupportedError(detail) {
			if !opts.Quiet {
				_, _ = fmt.Fprintf(logW, "[%s] warning: remote does not support Git LFS; skipping LFS pull\n", p.Path)
			}
			return drops, nil
		}
		if !res.Stalled && resumable.Classify(res.Output, res.ExitCode) == resumable.KindFatal {
			return drops, fmt.Errorf("git lfs pull %s: %s", p.Path, detail)
		}
		drops++
		if opts.MaxRetries > 0 && drops > opts.MaxRetries {
			return drops - 1, fmt.Errorf("git lfs pull %s failed after %d retries: %s", p.Path, opts.MaxRetries, detail)
		}
		if onRetry != nil {
			onRetry()
		}
		if !opts.Quiet {
			_, _ = fmt.Fprintf(logW, "[%s] git-lfs pull interrupted, retrying in %s (retry %d): %s\n",
				p.Path, backoff.Round(time.Millisecond), drops, detail)
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return drops, ctx.Err()
		}
		backoff = resumable.NextBackoff(backoff)
	}
}

func isLFSUnsupportedError(output string) bool {
	low := strings.ToLower(output)
	return strings.Contains(low, "http 405") ||
		strings.Contains(low, "method not allowed") ||
		strings.Contains(low, "http 501") ||
		strings.Contains(low, "not implemented")
}

// startHeartbeat periodically calls onTick with elapsed time until the
// returned stop function is called or ctx is canceled.
func startHeartbeat(ctx context.Context, interval time.Duration, onTick func(elapsed time.Duration)) func() {
	start := time.Now()
	done := make(chan struct{})
	var once sync.Once
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				onTick(time.Since(start))
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		once.Do(func() { close(done) })
	}
}
