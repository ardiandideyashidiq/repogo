package cli

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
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
	case "manifest":
		err = runManifest(ctx, args[1:], stdout, stderr)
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
  manifest  Print the current manifest XML (supports -o and -r)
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

type syncState struct {
	SessionID       string    `json:"session_id"`
	InProgress      bool      `json:"in_progress"`
	StartedAt       time.Time `json:"started_at"`
	LastCompletedAt time.Time `json:"last_completed_at,omitempty"`
}

const syncStateFile = "repogo-sync.json"

func loadSyncState(topDir string) (syncState, bool) {
	data, err := os.ReadFile(filepath.Join(topDir, ".repo", syncStateFile))
	if err != nil {
		return syncState{}, false
	}
	var st syncState
	if err := json.Unmarshal(data, &st); err != nil {
		return syncState{}, false
	}
	return st, true
}

func saveSyncState(topDir string, st syncState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	repoDir := filepath.Join(topDir, ".repo")
	path := filepath.Join(repoDir, syncStateFile)
	tmp, err := os.CreateTemp(repoDir, syncStateFile+".tmp.*")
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

func hasAnyResumableState(topDir string, m *manifest.Manifest) bool {
	for _, p := range m.Projects {
		statePath := filepath.Join(topDir, filepath.FromSlash(p.Path), ".git", resumable.StateFilename)
		if _, err := os.Stat(statePath); err == nil {
			return true
		}
	}
	return false
}

func filterProjects(projects []manifest.Project, filters []string) ([]manifest.Project, error) {
	if len(filters) == 0 {
		return projects, nil
	}
	matched := make([]bool, len(filters))
	var out []manifest.Project
	seen := make(map[string]bool)
	for _, p := range projects {
		hit := false
		for i, raw := range filters {
			f := strings.Trim(strings.TrimPrefix(filepath.ToSlash(raw), "./"), "/")
			if f == p.Path || f == p.Name {
				matched[i] = true
				hit = true
			}
		}
		if hit && !seen[p.Path] {
			seen[p.Path] = true
			out = append(out, p)
		}
	}
	for i, ok := range matched {
		if !ok {
			return nil, usageError{msg: fmt.Sprintf("project not found in manifest: %s", filters[i])}
		}
	}
	return out, nil
}

func updateManifestRepo(ctx context.Context, topDir string, meta initMeta, stall time.Duration, stderr io.Writer, quiet bool) {
	if strings.TrimSpace(meta.URL) == "" || strings.TrimSpace(meta.Branch) == "" {
		return
	}
	manifestsDir := filepath.Join(topDir, ".repo", "manifests")
	manifestsGitDir := filepath.Join(manifestsDir, ".git")
	manifestsObjDir := filepath.Join(topDir, ".repo", "project-objects", "manifests.git")
	sharedObjects := filepath.Join(manifestsObjDir, "objects")

	remoteOID, err := syncer.LSRemoteOID(ctx, manifestsDir, meta.URL, meta.Branch, stall)
	if err != nil {
		if !quiet {
			_, _ = fmt.Fprintf(stderr, "repogo: warning: could not check manifest updates: %v\n", err)
		}
		return
	}
	if remoteOID == "" {
		return
	}

	coEnv := append(os.Environ(),
		"GIT_DIR="+manifestsGitDir,
		"GIT_WORK_TREE="+manifestsDir,
		"GIT_OBJECT_DIRECTORY="+sharedObjects,
	)
	localOID := ""
	if res, err := gitexec.RunWithWatchdog(ctx, []string{"rev-parse", "--verify", "HEAD"}, gitexec.Options{
		Dir:          manifestsDir,
		Env:          coEnv,
		StallTimeout: 10 * time.Second,
	}); err == nil && res.ExitCode == 0 {
		localOID = strings.TrimSpace(res.Output)
	}
	if localOID != "" && strings.EqualFold(localOID, remoteOID) {
		return
	}

	refspec := "+refs/heads/" + meta.Branch + ":refs/remotes/origin/" + meta.Branch
	st, err := resumable.Fetch(ctx, resumable.Config{
		ProjectName:  "manifests",
		GitDir:       manifestsGitDir,
		ObjDir:       manifestsObjDir,
		RemoteName:   "origin",
		RefSpecs:     []string{refspec},
		Depth:        1,
		UseFilter:    false,
		StallTimeout: stall,
		Quiet:        quiet,
		LogWriter:    stderr,
	})
	if err != nil {
		if !quiet {
			_, _ = fmt.Fprintf(stderr, "repogo: warning: failed to update manifests: %v\n", err)
		}
		return
	}

	checkoutTarget := "FETCH_HEAD"
	if st != nil && st.TargetOID != "" {
		checkoutTarget = st.TargetOID
	}
	if _, err := gitexec.RunWithWatchdog(ctx, []string{"checkout", "--quiet", "--force", checkoutTarget}, gitexec.Options{
		Dir:          manifestsDir,
		Env:          coEnv,
		StallTimeout: 30 * time.Second,
	}); err != nil {
		if !quiet {
			_, _ = fmt.Fprintf(stderr, "repogo: warning: failed to checkout updated manifests: %v\n", err)
		}
		return
	}
	if !quiet {
		oldShort, newShort := localOID, remoteOID
		if len(oldShort) > 8 {
			oldShort = oldShort[:8]
		}
		if len(newShort) > 8 {
			newShort = newShort[:8]
		}
		if oldShort != "" {
			_, _ = fmt.Fprintf(stderr, "Updated manifests (%s -> %s)\n", oldShort, newShort)
		} else {
			_, _ = fmt.Fprintf(stderr, "Updated manifests (%s)\n", newShort)
		}
	}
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
	noCheck := fsFlags.Bool("no-check", false, "skip ls-remote update checks for already-synced branches (0 network requests)")
	var noManifestUpdate bool
	fsFlags.BoolVar(&noManifestUpdate, "no-manifest-update", false, "skip updating .repo/manifests before syncing")
	fsFlags.BoolVar(&noManifestUpdate, "l", false, "skip updating .repo/manifests before syncing (alias for -no-manifest-update)")
	stall := fsFlags.Duration("stall-timeout", gitexec.DefaultStallTimeout, "git stall watchdog timeout (0 = disabled)")
	retries := fsFlags.Int("retries", 0, "max transient retries per step (0 = unlimited)")
	noFilter := fsFlags.Bool("no-filter", false, "disable --filter=blob:none partial clone optimization")
	noProgress := fsFlags.Bool("no-progress", false, "disable sticky ANSI bottom progress bar")
	quiet := fsFlags.Bool("q", false, "quiet output")
	verbose := fsFlags.Bool("v", false, "verbose output")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	projectFilters := fsFlags.Args()
	isFullSync := len(projectFilters) == 0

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
	var meta initMeta
	if data, err := os.ReadFile(filepath.Join(topDir, ".repo", "repogo.json")); err == nil {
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

	prevState, hasPrevState := loadSyncState(topDir)
	isResume := isFullSync && !force && hasPrevState && prevState.InProgress && prevState.SessionID != ""

	if isFullSync && !isResume && !noManifestUpdate && !*noCheck {
		updateManifestRepo(ctx, topDir, meta, *stall, stderr, *quiet)
	}

	effectiveGitLFS := metaGitLFS
	if gitLFSFlagSet {
		effectiveGitLFS = *gitLFS
	}

	effectiveGroups := metaGroups
	if groupsFlagSet {
		effectiveGroups = groups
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
		LocalManifestsDir: localManifestsDir,
	})
	if err != nil {
		return err
	}

	legacyResume := isFullSync && !hasPrevState && hasAnyResumableState(topDir, m)
	if !isFullSync {
		filtered, err := filterProjects(m.Projects, projectFilters)
		if err != nil {
			return err
		}
		m.Projects = filtered
	}

	checkUpdates := !*noCheck && !force && !legacyResume
	sessionID := ""
	curState := prevState
	if isFullSync {
		if isResume {
			sessionID = prevState.SessionID
		} else {
			sessionID = fmt.Sprintf("%d", time.Now().UnixNano())
			curState = syncState{
				SessionID:  sessionID,
				InProgress: true,
				StartedAt:  time.Now(),
			}
			_ = saveSyncState(topDir, curState)
		}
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
		CheckUpdates: checkUpdates,
		SessionID:    sessionID,
		StallTimeout: *stall,
		MaxRetries:   *retries,
		Quiet:        *quiet,
		Verbose:      *verbose,
		NoProgress:   *noProgress,
		LogWriter:    stderr,
	})
	if isFullSync && err == nil {
		curState.InProgress = false
		curState.LastCompletedAt = time.Now()
		_ = saveSyncState(topDir, curState)
	}
	if summary != nil {
		_, _ = fmt.Fprintln(stdout, "Sync summary:")
		_, _ = fmt.Fprintf(stdout, "  Projects : %d/%d succeeded (skipped: %d, failed: %d)\n",
			summary.Succeeded, summary.Total, summary.Skipped, summary.Failed)
		_, _ = fmt.Fprintf(stdout, "  Retries  : %d\n", summary.DropsSurvived)
		_, _ = fmt.Fprintf(stdout, "  Started  : %s\n", summary.StartedAt.Format("2006-01-02 15:04:05"))
		_, _ = fmt.Fprintf(stdout, "  Finished : %s\n", summary.FinishedAt.Format("2006-01-02 15:04:05"))
		_, _ = fmt.Fprintf(stdout, "  Elapsed  : %s\n", summary.Elapsed.Round(time.Millisecond))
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

func runManifest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fsFlags := flag.NewFlagSet("manifest", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)

	var outputFile string
	fsFlags.StringVar(&outputFile, "o", "-", "output file path ('-' for stdout)")
	fsFlags.StringVar(&outputFile, "output-file", "-", "output file path ('-' for stdout)")
	var revisionAsHEAD bool
	fsFlags.BoolVar(&revisionAsHEAD, "r", false, "save revisions as current HEAD commit ID")
	fsFlags.BoolVar(&revisionAsHEAD, "revision-as-HEAD", false, "save revisions as current HEAD commit ID")
	var groups string
	fsFlags.StringVar(&groups, "g", "", "manifest groups filter (overrides init setting)")
	fsFlags.StringVar(&groups, "groups", "", "manifest groups filter (alias for -g)")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	groupsFlagSet := false
	fsFlags.Visit(func(f *flag.Flag) {
		if f.Name == "g" || f.Name == "groups" {
			groupsFlagSet = true
		}
	})

	topDir, err := findTopDir()
	if err != nil {
		return err
	}

	manifestName := "default.xml"
	manifestURL := ""
	metaGroups := ""
	if data, err := os.ReadFile(filepath.Join(topDir, ".repo", "repogo.json")); err == nil {
		var meta initMeta
		if json.Unmarshal(data, &meta) == nil {
			if meta.ManifestName != "" {
				manifestName = meta.ManifestName
			}
			manifestURL = meta.URL
			metaGroups = meta.Groups
		}
	}

	effectiveGroups := metaGroups
	if groupsFlagSet {
		effectiveGroups = groups
	} else if effectiveGroups == "" {
		effectiveGroups = manifest.DefaultGroups
	}

	manifestPath := filepath.Join(topDir, ".repo", "manifests", manifestName)
	localManifestsDir := filepath.Join(topDir, ".repo", "local_manifests")
	m, err := manifest.ParseFileWithOptions(manifestPath, manifest.ParseOptions{
		ManifestURL:       manifestURL,
		Groups:            effectiveGroups,
		LocalManifestsDir: localManifestsDir,
	})
	if err != nil {
		return err
	}

	var out io.Writer = stdout
	if outputFile != "" && outputFile != "-" {
		if err := os.MkdirAll(filepath.Dir(outputFile), 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
		f, err := os.Create(outputFile)
		if err != nil {
			return fmt.Errorf("create output file %s: %w", outputFile, err)
		}
		defer func() { _ = f.Close() }()
		out = f
	}

	return writeManifestXML(ctx, out, stderr, topDir, m, revisionAsHEAD)
}

func writeManifestXML(ctx context.Context, w, stderr io.Writer, topDir string, m *manifest.Manifest, revisionAsHEAD bool) error {
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")

	if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "manifest"}}); err != nil {
		return err
	}

	// Remotes sorted by name.
	remoteNames := make([]string, 0, len(m.Remotes))
	for name := range m.Remotes {
		remoteNames = append(remoteNames, name)
	}
	sort.Strings(remoteNames)
	for _, name := range remoteNames {
		r := m.Remotes[name]
		attrs := []xml.Attr{
			{Name: xml.Name{Local: "name"}, Value: r.Name},
			{Name: xml.Name{Local: "fetch"}, Value: r.Fetch},
		}
		if r.Revision != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "revision"}, Value: r.Revision})
		}
		if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "remote"}, Attr: attrs}); err != nil {
			return err
		}
		if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "remote"}}); err != nil {
			return err
		}
	}

	// Default element if any field is set.
	if m.Default.Remote != "" || m.Default.Revision != "" || m.Default.SyncC != "" || m.Default.CloneDepth != "" {
		var attrs []xml.Attr
		if m.Default.Remote != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "remote"}, Value: m.Default.Remote})
		}
		if m.Default.Revision != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "revision"}, Value: m.Default.Revision})
		}
		if m.Default.SyncC != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "sync-c"}, Value: m.Default.SyncC})
		}
		if m.Default.CloneDepth != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "clone-depth"}, Value: m.Default.CloneDepth})
		}
		if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "default"}, Attr: attrs}); err != nil {
			return err
		}
		if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "default"}}); err != nil {
			return err
		}
	}

	// Projects sorted by path.
	projects := make([]manifest.Project, len(m.Projects))
	copy(projects, m.Projects)
	sort.Slice(projects, func(i, j int) bool {
		return projects[i].Path < projects[j].Path
	})

	for _, p := range projects {
		rev := p.Revision
		upstream := ""
		if revisionAsHEAD {
			repoDir := filepath.Join(topDir, p.Path)
			cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD")
			if raw, err := cmd.Output(); err == nil {
				if sha := strings.TrimSpace(string(raw)); sha != "" {
					if rev != "" && rev != sha {
						upstream = rev
					}
					rev = sha
				}
			} else if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "repogo: warning: could not resolve HEAD for %s\n", p.Path)
			}
		}

		attrs := []xml.Attr{
			{Name: xml.Name{Local: "name"}, Value: p.Name},
			{Name: xml.Name{Local: "path"}, Value: p.Path},
		}
		if p.RemoteName != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "remote"}, Value: p.RemoteName})
		}
		if rev != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "revision"}, Value: rev})
		}
		if upstream != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "upstream"}, Value: upstream})
		}
		if p.Groups != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "groups"}, Value: p.Groups})
		}

		if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "project"}, Attr: attrs}); err != nil {
			return err
		}
		for _, cf := range p.CopyFiles {
			cfAttrs := []xml.Attr{
				{Name: xml.Name{Local: "src"}, Value: cf.Src},
				{Name: xml.Name{Local: "dest"}, Value: cf.Dest},
			}
			if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "copyfile"}, Attr: cfAttrs}); err != nil {
				return err
			}
			if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "copyfile"}}); err != nil {
				return err
			}
		}
		for _, lf := range p.LinkFiles {
			lfAttrs := []xml.Attr{
				{Name: xml.Name{Local: "src"}, Value: lf.Src},
				{Name: xml.Name{Local: "dest"}, Value: lf.Dest},
			}
			if err := enc.EncodeToken(xml.StartElement{Name: xml.Name{Local: "linkfile"}, Attr: lfAttrs}); err != nil {
				return err
			}
			if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "linkfile"}}); err != nil {
				return err
			}
		}
		if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "project"}}); err != nil {
			return err
		}
	}

	if err := enc.EncodeToken(xml.EndElement{Name: xml.Name{Local: "manifest"}}); err != nil {
		return err
	}
	if err := enc.Flush(); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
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

	// 3. Create a lightweight Python 3 .repo/repo/repo shim if missing, or
	// upgrade an older repogo-generated shell shim so `python3 .repo/repo/repo`
	// invocations in Android builds work properly.
	shimDir := filepath.Join(repoRoot, "repo")
	shimPath := filepath.Join(shimDir, "repo")
	const shimMarker = "# Generated by repogo for git-repo layout compatibility."
	needWrite := false
	if _, err := os.Lstat(shimPath); os.IsNotExist(err) {
		needWrite = true
	} else if err == nil {
		if existing, rerr := os.ReadFile(shimPath); rerr == nil {
			content := string(existing)
			if strings.HasPrefix(content, "#!/bin/sh\n") && strings.Contains(content, shimMarker) {
				needWrite = true
			}
		}
	}
	if needWrite {
		if err := os.MkdirAll(shimDir, 0o755); err != nil {
			return fmt.Errorf("create .repo/repo: %w", err)
		}
		exePath, err := os.Executable()
		if err != nil {
			exePath = "repogo"
		}
		shim := fmt.Sprintf("#!/usr/bin/env python3\n%s\nimport os\nimport shutil\nimport sys\n\nrepogo = shutil.which(\"repogo\") or %q\nos.execv(repogo, [repogo] + sys.argv[1:])\n", shimMarker, exePath)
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
