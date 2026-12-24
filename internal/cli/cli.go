package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
	"github.com/ardiandideyashidiq/repogo/internal/manifest"
	"github.com/ardiandideyashidiq/repogo/internal/resumable"
	"github.com/ardiandideyashidiq/repogo/internal/syncer"
	"github.com/ardiandideyashidiq/repogo/internal/version"
)

// Exit codes following Unix conventions.
const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitInterrupted = 130
)

// Run dispatches CLI subcommands and returns a Unix exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return ExitUsage
	}

	var err error
	switch args[0] {
	case "init":
		err = runInit(ctx, args[1:], stdout, stderr)
	case "sync":
		err = runSync(ctx, args[1:], stdout, stderr)
	case "status":
		err = runStatus(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		_, _ = fmt.Fprintln(stdout, version.String())
		return ExitOK
	case "help", "--help", "-h":
		printUsage(stdout)
		return ExitOK
	default:
		_, _ = fmt.Fprintf(stderr, "repogo: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return ExitUsage
	}

	if err == nil {
		return ExitOK
	}
	if errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintln(stderr, "repogo: interrupted")
		return ExitInterrupted
	}
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	var usageErr usageError
	if errors.As(err, &usageErr) {
		_, _ = fmt.Fprintf(stderr, "repogo: %v\n", err)
		return ExitUsage
	}
	_, _ = fmt.Fprintf(stderr, "repogo: %v\n", err)
	return ExitError
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: repogo <command> [flags]

Commands:
  init      Initialize .repo/manifests from a manifest repository
  sync      Sync all projects with sabr-inspired resumable chunked fetches
  status    Show projects with in-progress resumable state
  version   Print repogo version information
`)
}

type initMeta struct {
	ManifestName string `json:"manifest_name"`
	Branch       string `json:"branch"`
	URL          string `json:"url"`
	Depth        int    `json:"depth"`
	Groups       string `json:"groups,omitempty"`
	GitLFS       *bool  `json:"git_lfs,omitempty"`
}

func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fsFlags := flag.NewFlagSet("init", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)

	repoURL := fsFlags.String("u", "", "manifest repository URL (required)")
	branch := fsFlags.String("b", "lineage-23.2", "manifest branch")
	manifestName := fsFlags.String("m", "default.xml", "manifest XML file name")
	depth := fsFlags.Int("depth", 1, "default shallow depth (default: 1; -depth 1 is ignored)")
	unshallow := fsFlags.Bool("unshallow", false, "fetch full history instead of shallow depth 1")
	var groups string
	fsFlags.StringVar(&groups, "g", manifest.DefaultGroups, "manifest groups filter (comma-separated, e.g. default,-mips,-darwin,-notdefault)")
	fsFlags.StringVar(&groups, "groups", manifest.DefaultGroups, "manifest groups filter (alias for -g)")
	gitLFS := fsFlags.Bool("git-lfs", true, "enable Git LFS support (pull LFS objects during sync)")
	_ = fsFlags.Bool("no-repo-verify", false, "no-op for compatibility with git-repo")
	stall := fsFlags.Duration("stall-timeout", gitexec.DefaultStallTimeout, "git stall watchdog timeout (0 = disabled)")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*repoURL) == "" {
		return usageError{msg: "missing required flag -u <manifest-url>"}
	}
	effectiveDepth := *depth
	if *unshallow {
		effectiveDepth = 0
	} else if effectiveDepth <= 0 {
		effectiveDepth = 1
	}

	topDir, err := os.Getwd()
	if err != nil {
		return err
	}
	manifestsDir := filepath.Join(topDir, ".repo", "manifests")
	manifestsGitDir := filepath.Join(manifestsDir, ".git")
	manifestsObjDir := filepath.Join(topDir, ".repo", "project-objects", "manifests.git")
	sharedObjects := filepath.Join(manifestsObjDir, "objects")

	if err := os.MkdirAll(manifestsDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(sharedObjects, 0o755); err != nil {
		return err
	}

	if _, err := os.Stat(filepath.Join(manifestsGitDir, "HEAD")); err != nil {
		if _, err := gitexec.RunWithWatchdog(ctx, []string{"init", "--quiet"}, gitexec.Options{
			Dir:          manifestsDir,
			StallTimeout: 30 * time.Second,
		}); err != nil {
			return err
		}
	}

	if err := syncer.EnsureAlternates(manifestsGitDir, sharedObjects); err != nil {
		return err
	}

	// Add or update origin remote URL on re-init.
	getRes, getErr := gitexec.RunWithWatchdog(ctx, []string{"remote", "get-url", "origin"}, gitexec.Options{
		Dir:          manifestsDir,
		StallTimeout: 10 * time.Second,
	})
	if getErr == nil && getRes.ExitCode == 0 {
		if strings.TrimSpace(getRes.Output) != *repoURL {
			if _, err := gitexec.RunWithWatchdog(ctx, []string{"remote", "set-url", "origin", *repoURL}, gitexec.Options{
				Dir:          manifestsDir,
				StallTimeout: 10 * time.Second,
			}); err != nil {
				return fmt.Errorf("update manifest remote URL: %w", err)
			}
		}
	} else {
		if _, err := gitexec.RunWithWatchdog(ctx, []string{"remote", "add", "origin", *repoURL}, gitexec.Options{
			Dir:          manifestsDir,
			StallTimeout: 10 * time.Second,
		}); err != nil {
			return fmt.Errorf("add manifest remote: %w", err)
		}
	}

	refspec := "+refs/heads/" + *branch + ":refs/remotes/origin/" + *branch
	st, err := resumable.Fetch(ctx, resumable.Config{
		ProjectName:  "manifests",
		GitDir:       manifestsGitDir,
		ObjDir:       manifestsObjDir,
		RemoteName:   "origin",
		RefSpecs:     []string{refspec},
		Depth:        1,
		UseFilter:    false,
		StallTimeout: *stall,
		LogWriter:    stderr,
	})
	if err != nil {
		return fmt.Errorf("fetch manifest: %w", err)
	}

	checkoutTarget := "FETCH_HEAD"
	if st != nil && st.TargetOID != "" {
		checkoutTarget = st.TargetOID
	}
	coEnv := append(os.Environ(),
		"GIT_DIR="+manifestsGitDir,
		"GIT_WORK_TREE="+manifestsDir,
		"GIT_OBJECT_DIRECTORY="+sharedObjects,
	)
	if _, err := gitexec.RunWithWatchdog(ctx, []string{"checkout", "--quiet", "--force", checkoutTarget}, gitexec.Options{
		Dir:          manifestsDir,
		Env:          coEnv,
		StallTimeout: 30 * time.Second,
	}); err != nil {
		return fmt.Errorf("checkout manifest: %w", err)
	}

	meta := initMeta{
		ManifestName: *manifestName,
		Branch:       *branch,
		URL:          *repoURL,
		Depth:        effectiveDepth,
		Groups:       groups,
		GitLFS:       gitLFS,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(topDir, ".repo", "repogo.json"), metaBytes, 0o644); err != nil {
		return err
	}
	if err := ensureRepoCompat(topDir, *manifestName); err != nil {
		return err
	}
	if *gitLFS {
		if _, err := exec.LookPath("git-lfs"); err != nil {
			_, _ = fmt.Fprintln(stderr, "repogo: warning: --git-lfs enabled, but git-lfs was not found in PATH; install git-lfs before running sync")
		}
		_, _ = fmt.Fprintf(stdout, "Initialized repogo workspace (%s @ %s, git-lfs enabled)\n", *manifestName, *branch)
	} else {
		_, _ = fmt.Fprintf(stdout, "Initialized repogo workspace (%s @ %s)\n", *manifestName, *branch)
	}
	return nil
}

func runSync(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	defaultJobs := min(max(runtime.NumCPU(), 1), 24)

	fsFlags := flag.NewFlagSet("sync", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)

	jobs := fsFlags.Int("j", defaultJobs, "number of concurrent projects to sync (default: min(nproc, 24))")
	depth := fsFlags.Int("depth", 1, "shallow depth (default: 1; -depth 1 is ignored)")
	unshallow := fsFlags.Bool("unshallow", false, "fetch full history (unshallow existing shallow repos)")
	var force bool
	fsFlags.BoolVar(&force, "force", false, "re-sync projects even if already marked complete")
	fsFlags.BoolVar(&force, "force-sync", false, "re-sync projects even if already marked complete (alias for -force)")
	prune := fsFlags.Bool("prune", true, "prune deleted remote-tracking refs during fetch")
	var groups string
	fsFlags.StringVar(&groups, "g", "", "manifest groups filter (overrides init setting)")
	fsFlags.StringVar(&groups, "groups", "", "manifest groups filter (alias for -g)")
	gitLFS := fsFlags.Bool("git-lfs", true, "enable Git LFS object pulls (overrides init setting)")
	stall := fsFlags.Duration("stall-timeout", gitexec.DefaultStallTimeout, "git stall watchdog timeout (0 = disabled)")
	retries := fsFlags.Int("retries", 0, "max transient retries per step (0 = unlimited)")
	noFilter := fsFlags.Bool("no-filter", false, "disable --filter=blob:none partial clone optimization")
	wantBlobless := fsFlags.Bool("blobless", false, "skip Phase 3 blob fetch (keep partial blobless clone)")
	includeNotDefault := fsFlags.Bool("all-groups", false, "include projects with groups=notdefault")
	noProgress := fsFlags.Bool("no-progress", false, "disable sticky ANSI bottom progress bar")
	quiet := fsFlags.Bool("q", false, "quiet output")
	verbose := fsFlags.Bool("v", false, "verbose output")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	depthFlagSet := false
	gitLFSFlagSet := false
	groupsFlagSet := false
	fsFlags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "depth":
			depthFlagSet = true
		case "git-lfs":
			gitLFSFlagSet = true
		case "g", "groups":
			groupsFlagSet = true
		}
	})
	if depthFlagSet && *depth == 1 && !*unshallow && *verbose {
		_, _ = fmt.Fprintln(stderr, "repogo: -depth 1 is already the default and is ignored")
	}

	topDir, err := findTopDir()
	if err != nil {
		return err
	}

	manifestName := "default.xml"
	manifestURL := ""
	metaDepth := 1
	metaGroups := ""
	metaGitLFS := true
	if data, err := os.ReadFile(filepath.Join(topDir, ".repo", "repogo.json")); err == nil {
		var meta initMeta
		if json.Unmarshal(data, &meta) == nil {
			if meta.ManifestName != "" {
				manifestName = meta.ManifestName
			}
			manifestURL = meta.URL
			metaDepth = meta.Depth
			metaGroups = meta.Groups
			if meta.GitLFS != nil {
				metaGitLFS = *meta.GitLFS
			}
		}
	}

	effectiveGitLFS := metaGitLFS
	if gitLFSFlagSet {
		effectiveGitLFS = *gitLFS
	}

	effectiveGroups := metaGroups
	if groupsFlagSet {
		effectiveGroups = groups
	} else if *includeNotDefault {
		effectiveGroups = "all"
	} else if effectiveGroups == "" {
		effectiveGroups = manifest.DefaultGroups
	}

	effectiveDepth := 1
	switch {
	case *unshallow:
		effectiveDepth = 0
	case depthFlagSet && *depth > 1:
		effectiveDepth = *depth
	case metaDepth == 0:
		effectiveDepth = 0
	case metaDepth > 1:
		effectiveDepth = metaDepth
	}

	manifestPath := filepath.Join(topDir, ".repo", "manifests", manifestName)
	localManifestsDir := filepath.Join(topDir, ".repo", "local_manifests")
	_ = ensureRepoCompat(topDir, manifestName)
	m, err := manifest.ParseFileWithOptions(manifestPath, manifest.ParseOptions{
		ManifestURL:       manifestURL,
		Groups:            effectiveGroups,
		IncludeNotDefault: *includeNotDefault,
		LocalManifestsDir: localManifestsDir,
	})
	if err != nil {
		return err
	}

	summary, err := syncer.Sync(ctx, m, syncer.Options{
		TopDir:       topDir,
		Jobs:         *jobs,
		Depth:        effectiveDepth,
		Unshallow:    *unshallow || effectiveDepth == 0,
		Force:        force,
		Prune:        *prune,
		GitLFS:       effectiveGitLFS,
		UseFilter:    !*noFilter,
		WantBlobless: *wantBlobless,
		StallTimeout: *stall,
		MaxRetries:   *retries,
		Quiet:        *quiet,
		Verbose:      *verbose,
		NoProgress:   *noProgress,
		LogWriter:    stderr,
	})
	if summary != nil {
		_, _ = fmt.Fprintln(stdout, "Sync summary:")
		_, _ = fmt.Fprintf(stdout, "  Projects : %d/%d succeeded (skipped: %d, failed: %d)\n",
			summary.Succeeded, summary.Total, summary.Skipped, summary.Failed)
		_, _ = fmt.Fprintf(stdout, "  Retries  : %d\n", summary.DropsSurvived)
		_, _ = fmt.Fprintf(stdout, "  Started  : %s\n", summary.StartedAt.Format("2006-01-02 15:04:05"))
		_, _ = fmt.Fprintf(stdout, "  Finished : %s\n", summary.FinishedAt.Format("2006-01-02 15:04:05"))
		_, _ = fmt.Fprintf(stdout, "  Elapsed  : %s\n", summary.Elapsed.Round(time.Millisecond))
		if summary.SpeedSamples > 0 {
			_, _ = fmt.Fprintf(stdout, "  Speed    : min %s | avg %s | max %s (%d samples)\n",
				formatSpeed(summary.MinSpeedBps),
				formatSpeed(summary.AvgSpeedBps),
				formatSpeed(summary.MaxSpeedBps),
				summary.SpeedSamples)
		} else {
			_, _ = fmt.Fprintln(stdout, "  Speed    : n/a")
		}
		if summary.Failed > 0 {
			_, _ = fmt.Fprintln(stderr, "Failed projects:")
			for _, r := range summary.Results {
				if r.Err != nil {
					_, _ = fmt.Fprintf(stderr, "  - %s: %v\n", r.Project.Path, r.Err)
				}
			}
		}
	}
	return err
}

func formatSpeed(bps float64) string {
	switch {
	case bps >= 1024*1024*1024:
		return fmt.Sprintf("%.2f GiB/s", bps/(1024*1024*1024))
	case bps >= 1024*1024:
		return fmt.Sprintf("%.2f MiB/s", bps/(1024*1024))
	case bps >= 1024:
		return fmt.Sprintf("%.1f KiB/s", bps/1024)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	fsFlags := flag.NewFlagSet("status", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	topDir, err := findTopDir()
	if err != nil {
		return err
	}

	count := 0
	walkErr := filepath.WalkDir(topDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != resumable.StateFilename {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var st resumable.State
		if err := json.Unmarshal(data, &st); err != nil {
			return nil
		}
		rel, _ := filepath.Rel(topDir, filepath.Dir(filepath.Dir(path)))
		if filepath.Base(filepath.Dir(path)) != ".git" {
			rel, _ = filepath.Rel(topDir, filepath.Dir(path))
		}
		_, _ = fmt.Fprintf(stdout, "%s\tphase=%s\tdepth=%d\tstep=%d\tdrops=%d\n",
			rel, st.Phase, st.CurrentDepth, st.HistoryStep, st.DropsSurvived)
		count++
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	if count == 0 {
		_, _ = fmt.Fprintln(stdout, "no in-progress resumable fetches")
	}
	return nil
}

// ensureRepoCompat creates minimal git-repo layout compatibility files so
// Android/ROM build scripts that inspect .repo/manifest.xml or invoke
// .repo/repo/repo work seamlessly with repogo workspaces. Existing user files
// (such as a real git-repo clone in .repo/repo) are never overwritten.
func ensureRepoCompat(topDir, manifestName string) error {
	repoRoot := filepath.Join(topDir, ".repo")

	// 1. Symlink .repo/manifest.xml -> manifests/<manifestName>.
	manifestLink := filepath.Join(repoRoot, "manifest.xml")
	wantTarget := filepath.Join("manifests", manifestName)
	if info, err := os.Lstat(manifestLink); err != nil {
		if os.IsNotExist(err) {
			if err := os.Symlink(wantTarget, manifestLink); err != nil {
				return fmt.Errorf("create manifest.xml symlink: %w", err)
			}
		}
	} else if info.Mode()&os.ModeSymlink != 0 {
		if cur, err := os.Readlink(manifestLink); err == nil && cur != wantTarget {
			_ = os.Remove(manifestLink)
			if err := os.Symlink(wantTarget, manifestLink); err != nil {
				return fmt.Errorf("update manifest.xml symlink: %w", err)
			}
		}
	}

	// 2. Symlink .repo/manifests.git -> manifests/.git so tools (including
	// real git-repo) can read remote.origin.url from .repo/manifests.git/config.
	manifestsGitLink := filepath.Join(repoRoot, "manifests.git")
	wantGitTarget := filepath.Join("manifests", ".git")
	if _, err := os.Lstat(manifestsGitLink); os.IsNotExist(err) {
		if err := os.Symlink(wantGitTarget, manifestsGitLink); err != nil {
			return fmt.Errorf("create manifests.git symlink: %w", err)
		}
	}

	// 3. Create a lightweight .repo/repo/repo shim if missing.
	shimDir := filepath.Join(repoRoot, "repo")
	shimPath := filepath.Join(shimDir, "repo")
	if _, err := os.Lstat(shimPath); os.IsNotExist(err) {
		if err := os.MkdirAll(shimDir, 0o755); err != nil {
			return fmt.Errorf("create .repo/repo: %w", err)
		}
		exePath, err := os.Executable()
		if err != nil {
			exePath = "repogo"
		}
		shim := fmt.Sprintf("#!/bin/sh\n# Generated by repogo for git-repo layout compatibility.\nif command -v repogo >/dev/null 2>&1; then\n  exec repogo \"$@\"\nfi\nexec %q \"$@\"\n", exePath)
		if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
			return fmt.Errorf("create .repo/repo/repo shim: %w", err)
		}
	}
	return nil
}

func findTopDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if info, err := os.Stat(filepath.Join(dir, ".repo", "manifests")); err == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("not inside a repogo workspace (.repo/manifests not found)")
		}
		dir = parent
	}
}
