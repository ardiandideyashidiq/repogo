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
}

func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fsFlags := flag.NewFlagSet("init", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)

	repoURL := fsFlags.String("u", "", "manifest repository URL (required)")
	branch := fsFlags.String("b", "lineage-23.2", "manifest branch")
	manifestName := fsFlags.String("m", "default.xml", "manifest XML file name")
	depth := fsFlags.Int("depth", 0, "default shallow depth (0 = full history)")
	stall := fsFlags.Duration("stall-timeout", gitexec.DefaultStallTimeout, "git stall watchdog timeout")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*repoURL) == "" {
		return usageError{msg: "missing required flag -u <manifest-url>"}
	}

	topDir, err := os.Getwd()
	if err != nil {
		return err
	}
	manifestsDir := filepath.Join(topDir, ".repo", "manifests")
	manifestsObjDir := filepath.Join(topDir, ".repo", "project-objects", "manifests.git")
	if err := os.MkdirAll(manifestsDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(manifestsObjDir, "objects"), 0o755); err != nil {
		return err
	}

	if _, err := os.Stat(filepath.Join(manifestsDir, ".git", "HEAD")); err != nil {
		if _, err := gitexec.RunWithWatchdog(ctx, []string{"init", "--quiet"}, gitexec.Options{
			Dir:          manifestsDir,
			StallTimeout: 30 * time.Second,
		}); err != nil {
			return err
		}
		_, _ = gitexec.RunWithWatchdog(ctx, []string{"remote", "add", "origin", *repoURL}, gitexec.Options{
			Dir:          manifestsDir,
			StallTimeout: 10 * time.Second,
		})
	}

	refspec := "+refs/heads/" + *branch + ":refs/remotes/origin/" + *branch
	if _, err := resumable.Fetch(ctx, resumable.Config{
		ProjectName:  "manifests",
		GitDir:       filepath.Join(manifestsDir, ".git"),
		ObjDir:       manifestsObjDir,
		RemoteName:   "origin",
		RefSpecs:     []string{refspec},
		Depth:        1,
		UseFilter:    false,
		StallTimeout: *stall,
		LogWriter:    stderr,
	}); err != nil {
		return fmt.Errorf("fetch manifest: %w", err)
	}

	coEnv := append(os.Environ(),
		"GIT_DIR="+filepath.Join(manifestsDir, ".git"),
		"GIT_WORK_TREE="+manifestsDir,
		"GIT_OBJECT_DIRECTORY="+filepath.Join(manifestsObjDir, "objects"),
	)
	if _, err := gitexec.RunWithWatchdog(ctx, []string{"checkout", "--quiet", "--force", "FETCH_HEAD"}, gitexec.Options{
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
		Depth:        *depth,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(topDir, ".repo", "repogo.json"), metaBytes, 0o644); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Initialized repogo workspace (%s @ %s)\n", *manifestName, *branch)
	return nil
}

func runSync(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	defaultJobs := min(max(runtime.GOMAXPROCS(0), 1), 4)

	fsFlags := flag.NewFlagSet("sync", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)

	jobs := fsFlags.Int("j", defaultJobs, "number of concurrent projects to sync")
	depth := fsFlags.Int("depth", 0, "override shallow depth (0 = manifest/full)")
	stall := fsFlags.Duration("stall-timeout", gitexec.DefaultStallTimeout, "git stall watchdog timeout")
	retries := fsFlags.Int("retries", 0, "max transient retries per step (0 = unlimited)")
	noFilter := fsFlags.Bool("no-filter", false, "disable --filter=blob:none partial clone optimization")
	wantBlobless := fsFlags.Bool("blobless", false, "skip Phase 3 blob fetch (keep partial blobless clone)")
	quiet := fsFlags.Bool("q", false, "quiet output")
	verbose := fsFlags.Bool("v", false, "verbose output")

	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	topDir, err := findTopDir()
	if err != nil {
		return err
	}

	manifestName := "default.xml"
	metaDepth := 0
	if data, err := os.ReadFile(filepath.Join(topDir, ".repo", "repogo.json")); err == nil {
		var meta initMeta
		if json.Unmarshal(data, &meta) == nil {
			if meta.ManifestName != "" {
				manifestName = meta.ManifestName
			}
			metaDepth = meta.Depth
		}
	}

	effectiveDepth := *depth
	if effectiveDepth == 0 {
		effectiveDepth = metaDepth
	}

	manifestPath := filepath.Join(topDir, ".repo", "manifests", manifestName)
	m, err := manifest.ParseFile(manifestPath)
	if err != nil {
		return err
	}

	summary, err := syncer.Sync(ctx, m, syncer.Options{
		TopDir:       topDir,
		Jobs:         *jobs,
		Depth:        effectiveDepth,
		UseFilter:    !*noFilter,
		WantBlobless: *wantBlobless,
		StallTimeout: *stall,
		MaxRetries:   *retries,
		Quiet:        *quiet,
		Verbose:      *verbose,
		LogWriter:    stderr,
	})
	if summary != nil {
		_, _ = fmt.Fprintf(stdout, "synced %d/%d projects (failed: %d, drops survived: %d)\n",
			summary.Succeeded, summary.Total, summary.Failed, summary.DropsSurvived)
	}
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
	objRoot := filepath.Join(topDir, ".repo", "project-objects")
	if _, err := os.Stat(objRoot); err != nil {
		_, _ = fmt.Fprintln(stdout, "no in-progress resumable fetches")
		return nil
	}

	count := 0
	err = filepath.WalkDir(objRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || d.Name() != resumable.StateFilename {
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
		rel, _ := filepath.Rel(objRoot, filepath.Dir(path))
		_, _ = fmt.Fprintf(stdout, "%s\tphase=%s\tdepth=%d\tstep=%d\tdrops=%d\n",
			rel, st.Phase, st.CurrentDepth, st.HistoryStep, st.DropsSurvived)
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if count == 0 {
		_, _ = fmt.Fprintln(stdout, "no in-progress resumable fetches")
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
