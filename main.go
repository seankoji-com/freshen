package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/seankoji-com/freshen/internal/fleet"
	"github.com/seankoji-com/freshen/pkg/config"
	"github.com/seankoji-com/freshen/pkg/git"
	"github.com/seankoji-com/freshen/pkg/jobs"
	"github.com/seankoji-com/freshen/pkg/tui"
)

// shutdownWait is how long main() waits for in-flight background git
// operations to stop after the TUI exits, before returning anyway. A
// cancelled sync may still spend up to git.CleanupTimeout aborting a merge
// and restoring its auto-stash; exiting sooner would kill that git process
// mid-restore, so the wait covers it with a few seconds to spare.
const shutdownWait = git.CleanupTimeout + 5*time.Second

// Version is stamped at build time: `make build` passes `git describe`, and
// .goreleaser.yaml passes the release tag, both via -X main.Version.
var Version = "dev"

// displayVersion prints a single leading "v" whether or not the stamped value
// carries one (git describe does, GoReleaser's {{.Version}} does not).
func displayVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if v != "" && v[0] >= '0' && v[0] <= '9' {
		return "v" + v
	}
	return v
}

// aliasFlags implements flag.Value for a repeatable --alias local=remote flag,
// letting a user add to or override the built-in repo alias pairs in
// pkg/git without editing source.
type aliasFlags []string

func (a *aliasFlags) String() string { return strings.Join(*a, ",") }

func (a *aliasFlags) Set(value string) error {
	local, remote, err := parseAlias(value)
	if err != nil {
		return fmt.Errorf("invalid --alias value %q: %w", value, err)
	}
	if err := git.AddAlias(local, remote); err != nil {
		return fmt.Errorf("invalid --alias value %q: %w", value, err)
	}
	*a = append(*a, value)
	return nil
}

func parseAlias(value string) (string, string, error) {
	local, remote, ok := strings.Cut(value, "=")
	local = strings.TrimSpace(local)
	remote = strings.TrimSpace(remote)
	if !ok || local == "" || remote == "" {
		return "", "", fmt.Errorf("expected local=remote")
	}
	return local, remote, nil
}

func applyConfigAliases(aliases []string) error {
	for _, alias := range aliases {
		local, remote, err := parseAlias(alias)
		if err != nil {
			return fmt.Errorf("invalid alias %q: %w", alias, err)
		}
		if err := git.AddAlias(local, remote); err != nil {
			return fmt.Errorf("invalid alias %q: %w", alias, err)
		}
	}
	return nil
}

func configConcurrency(value int) int {
	if value > 0 {
		return value
	}
	return 4
}

// firstSetup is the first-run workspace prompt; tests swap it.
var firstSetup = runFirstSetup

// Abs cleans away link/.. before the deletion guard can inspect it.
func workspacePath(dir string) (string, error) {
	offset := 0
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		start := offset
		offset += len(part) + 1
		if part != ".." {
			continue
		}
		info, err := os.Lstat(filepath.Clean(dir[:start]))
		if err != nil || !info.IsDir() {
			return "", errors.New("ambiguous workspace path before .., use a direct directory path")
		}
	}
	return filepath.Abs(dir)
}

// resolveWorkspace returns the directory this session works in and the config
// to keep using. An interactive run with no workspace configured and no -dir
// asks for one first, and this session then uses the workspace chosen.
func resolveWorkspace(cfg config.Config, dirFlag, defaultDir string, interactive bool) (string, config.Config, error) {
	if cfg.Workspace == "" && interactive && dirFlag == defaultDir {
		var err error
		if cfg, err = firstSetup(defaultDir, cfg); err != nil {
			return "", cfg, err
		}
		dirFlag = cfg.Workspace
	}
	if dirFlag == "" {
		dirFlag = defaultDir
	}
	return dirFlag, cfg, nil
}

// validatePrerequisites checks that freshen has access to required tools.
// It exits with status 1 and writes to stderr if any critical prerequisite is missing.
// Both the git-on-PATH check and the gh auth check are skipped if versionFlag
// is true (version printing needs nothing).
func validatePrerequisites(versionFlag, needsGitHub bool) {
	// Skip all checks if printing version (it needs nothing)
	if versionFlag {
		return
	}

	// Check for git on PATH
	_, err := exec.LookPath("git")
	if err != nil {
		fmt.Fprintln(os.Stderr, "freshen requires git on PATH.")
		os.Exit(1)
	}

	if !needsGitHub {
		return
	}
	// Check for authenticated GitHub CLI, bounded so a hung network doesn't
	// block indefinitely before any logging is configured.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "auth", "status")
	err = cmd.Run()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Fprintln(os.Stderr, "freshen timed out checking GitHub CLI auth status (network issue?). Check your connection and try again.")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "freshen requires an authenticated GitHub CLI. Run: gh auth login.")
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fleet" {
		fleet.Main(os.Args[2:])
		return
	}
	var (
		dirFlag            string
		orgFlag            string
		ownerFlag          string
		concurrencyFlag    int
		nonInteractiveFlag bool
		versionFlag        bool
		deleteArchivedFlag bool
		aliasFlag          aliasFlags
	)

	homeDir, _ := os.UserHomeDir()
	defaultReposDir := filepath.Join(homeDir, "repos")
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "freshen config: %v\n", err)
		os.Exit(1)
	}
	if cfg.Workspace != "" {
		defaultReposDir = cfg.Workspace
	}
	defaultOwner := cfg.Owner
	if value := os.Getenv("FRESHEN_OWNER"); value != "" {
		defaultOwner = value
	}
	if value := os.Getenv("FRESHEN_ORG"); value != "" {
		defaultOwner = value
	}

	flag.Usage = func() {
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), "Usage: freshen [flags] or freshen fleet --help (local runner pools)")
		flag.PrintDefaults()
	}
	flag.StringVar(&dirFlag, "dir", defaultReposDir, "Target directory containing repository subfolders")
	flag.StringVar(&ownerFlag, "owner", defaultOwner, "Optional GitHub user or organization")
	flag.StringVar(&orgFlag, "org", "", "Deprecated alias for --owner")
	flag.IntVar(&concurrencyFlag, "concurrency", configConcurrency(cfg.Concurrency), "Number of concurrent repository sync operations")
	flag.BoolVar(&nonInteractiveFlag, "non-interactive", false, "Run in non-interactive terminal batch mode")
	flag.BoolVar(&nonInteractiveFlag, "y", false, "Run in non-interactive terminal batch mode (shorthand)")
	flag.BoolVar(&versionFlag, "version", false, "Show freshen version")
	flag.BoolVar(&versionFlag, "v", false, "Show freshen version (shorthand)")
	flag.BoolVar(&deleteArchivedFlag, "delete-archived", false, "Allow archived repository deletion in non-interactive mode")
	flag.Var(&aliasFlag, "alias", "Repeatable repo alias mapping in the form local=remote, adding to/overriding the built-in defaults")

	// Config aliases go in before flag.Parse so a -alias flag for the same
	// local name overrides them, like every other flag overrides config.
	if aliasErr := applyConfigAliases(cfg.Aliases); aliasErr != nil {
		fmt.Fprintf(os.Stderr, "freshen config: %v\n", aliasErr)
		os.Exit(1)
	}

	flag.Parse()
	git.DisableTerminalPrompts()

	if versionFlag {
		fmt.Printf("freshen %s\n", displayVersion(Version))
		os.Exit(0)
	}
	if orgFlag != "" {
		ownerFlag = orgFlag
	}
	targetDir, cfg, err := resolveWorkspace(cfg, dirFlag, defaultReposDir, !nonInteractiveFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "freshen: %v\n", err)
		os.Exit(1)
	}
	if ownerFlag == "" && !nonInteractiveFlag {
		promptErr := ""
		for {
			owner, ownerErr := runOwnerPrompt(promptErr)
			if ownerErr != nil {
				fmt.Fprintf(os.Stderr, "freshen: %v\n", ownerErr)
				os.Exit(1)
			}
			if owner == "" {
				break
			}
			if !ownerExists(owner) {
				promptErr = fmt.Sprintf("%q wasn't found as a GitHub user or organization.", owner)
				continue
			}
			ownerFlag = owner
			cfg.Owner = owner
			if saveErr := config.Save(cfg); saveErr != nil {
				fmt.Fprintf(os.Stderr, "freshen config: %v\n", saveErr)
				os.Exit(1)
			}
			break
		}
	}
	validatePrerequisites(false, ownerFlag != "")

	targetDir, err = workspacePath(targetDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "freshen: %v\n", err)
		os.Exit(1)
	}

	// ctx is cancelled on Ctrl+C/SIGTERM/terminal-close (SIGHUP), and again
	// explicitly on quit — it aborts any in-flight git operations so nothing
	// (like the auto-stash sync) keeps running after freshen exits.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	if nonInteractiveFlag {
		runNonInteractive(ctx, targetDir, ownerFlag, deleteArchivedFlag)
		return
	}

	// Launch TUI Application
	logFile := configureTUILogging()
	if logFile != nil {
		defer func() {
			// p.Run() has already released the alt screen by the time this
			// fires, and slog's default handler still points at this same
			// file (see configureTUILogging), so a post-close slog.Error call
			// here would write into an already-closed descriptor and be
			// silently discarded — stderr is the only surface left.
			if err := logFile.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "freshen: closing log file %s: %v\n", logPath(), err)
			}
		}()
	}

	var bgWG sync.WaitGroup
	p := tea.NewProgram(
		tui.NewModel(targetDir, ownerFlag, concurrencyFlag, ctx, stop, &bgWG),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)

	// If the process receives a signal instead of a keypress, stop the TUI too.
	go func() {
		<-ctx.Done()
		p.Quit()
	}()

	_, runErr := p.Run()
	stop() // cancel any in-flight sync regardless of how we got here

	waitForBackgroundWork(&bgWG)

	if runErr != nil {
		fmt.Printf("Error running freshen TUI: %v\n", runErr)
		os.Exit(1)
	}
}

// logPath returns the file the TUI writes its slog output to.
func logPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "freshen", "freshen.log")
}

// configureTUILogging redirects slog away from stderr for the interactive run.
//
// The TUI owns the terminal's alternate screen. Anything else written to
// stdout/stderr while it is running paints over the frame and desynchronises
// Bubble Tea's line-diffing renderer, which then repaints rows in the wrong
// place — the duplicated repo rows and stacked panel headers. Logs go to a file
// instead; set FRESHEN_LOG_LEVEL (debug|info|warn|error) to change verbosity.
//
// Returns the open log file so the caller can close it, or nil when logging
// was discarded.
func configureTUILogging() *os.File {
	var level slog.Level
	if err := level.UnmarshalText([]byte(strings.ToLower(os.Getenv("FRESHEN_LOG_LEVEL")))); err != nil {
		level = slog.LevelInfo
	}

	path := logPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		if f, openErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); openErr == nil {
			slog.SetDefault(slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: level})))
			return f
		} else {
			// The TUI hasn't entered the alt screen yet at this point in
			// startup, so stderr is still safe to write to (unlike the
			// post-close path in main() above) — surface the failure rather
			// than silently discarding every log line for the whole run.
			fmt.Fprintf(os.Stderr, "freshen: opening log file %s: %v — log output will be discarded for this session\n", path, openErr)
		}
	} else {
		fmt.Fprintf(os.Stderr, "freshen: creating log directory for %s: %v — log output will be discarded for this session\n", path, err)
	}

	// No writable log file — discard rather than corrupt the display.
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	return nil
}

// waitForBackgroundWork blocks until all tracked background git operations
// finish, or shutdownWait elapses — guaranteeing the process actually exits
// instead of leaving orphaned git/gh subprocesses behind.
func waitForBackgroundWork(wg *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(shutdownWait):
		fmt.Println("Warning: background sync did not stop in time; exiting anyway.")
	}
}

// The batch-mode git and GitHub calls, swappable so tests reach neither.
var (
	fetchOrgRepos   = git.FetchOrgRepos
	cloneRepo       = git.CloneRepo
	deleteLocalRepo = git.DeleteLocalRepo
	isGitRepo       = git.IsGitRepo
	syncRepository  = git.SyncRepository
)

func runNonInteractive(ctx context.Context, targetDir, targetOrg string, deleteArchived bool) {
	fmt.Printf("======================================================================\n")
	fmt.Printf("                   FRESHEN REPOSITORY WORKFLOW                        \n")
	fmt.Printf("======================================================================\n")
	fmt.Printf("Target Directory: %s\n", targetDir)
	fmt.Printf("GitHub Owner:     %s\n\n", targetOrg)
	if targetOrg == "" {
		fmt.Println("No GitHub owner configured; processing local repositories only.")
	}

	// Everything that needs the user, repeated together at the end so it is
	// not lost among the repositories that went well.
	var problems []batchProblem

	// Fetch org repos
	var orgRepos []git.GHRepoInfo
	var err error
	if targetOrg != "" {
		orgRepos, err = fetchOrgRepos(ctx, targetOrg)
	}
	if err != nil {
		fmt.Printf("Warning: failed to query GitHub org: %v\n", err)
		problems = append(problems, batchProblem{targetOrg, "GitHub not read", fmt.Sprintf("Missing repositories were not cloned: %v", err)})
	}

	// Delete archived repos & clone missing active repos. Like the TUI, batch
	// mode never clones or syncs an archived repository.
	archived := make(map[string]bool)
	for _, ghRepo := range orgRepos {
		if ctx.Err() != nil {
			break
		}
		localDir, ok := git.GetLocalDirName(ghRepo.Name)
		if !ok {
			// An unusable name must never be joined onto targetDir: the join would
			// resolve to targetDir itself and hand the whole repos root to RemoveAll.
			fmt.Printf("Warning: skipping repo '%s': no safe local directory name\n", ghRepo.Name)
			continue
		}
		localPath := filepath.Join(targetDir, localDir)

		if ghRepo.IsArchived {
			archived[localDir] = true
			if !deleteArchived {
				continue
			}
			if _, statErr := os.Lstat(localPath); statErr == nil {
				fmt.Printf("↳ Deleting local directory for archived repo '%s'...\n", localDir)
				if delErr := deleteLocalRepo(ctx, targetDir, localPath, targetOrg, ghRepo); delErr != nil {
					fmt.Printf("  ↳ Warning: failed to delete '%s': %v\n", localPath, delErr)
					problems = append(problems, batchProblem{localDir, "Not deleted", delErr.Error()})
				}
			} else if !os.IsNotExist(statErr) {
				fmt.Printf("  ↳ Warning: cannot inspect '%s': %v\n", localPath, statErr)
				problems = append(problems, batchProblem{localDir, "Not deleted", statErr.Error()})
			}
			continue
		}
		if _, statErr := os.Stat(localPath); os.IsNotExist(statErr) {
			fmt.Printf("↳ Cloning new active repo '%s'...\n", ghRepo.Name)
			if cloneErr := cloneRepo(ctx, targetOrg, ghRepo.Name, localPath); cloneErr != nil {
				fmt.Printf("  ↳ Warning: failed to clone '%s': %v\n", ghRepo.Name, cloneErr)
				problems = append(problems, batchProblem{ghRepo.Name, "Not cloned", cloneErr.Error()})
			}
		}
	}

	// Process all remaining active local repos
	entries, err := git.ScanLocalDirectory(targetDir)
	if err != nil {
		fmt.Printf("Warning: failed to read %s: %v\n", targetDir, err)
		problems = append(problems, batchProblem{targetDir, "Not read", err.Error()})
	}
	for idx, name := range entries {
		if ctx.Err() != nil {
			break
		}
		if archived[name] {
			fmt.Printf("[%d/%d] Skipping archived repo %s.\n", idx+1, len(entries), name)
			continue
		}
		path := filepath.Join(targetDir, name)
		if !isGitRepo(path) {
			continue
		}

		fmt.Printf("[%d/%d] Processing %s...\n", idx+1, len(entries), name)
		item := &git.RepoItem{
			Name:       name,
			GHRepoName: git.GetGHRepoName(name),
			Path:       path,
			Logs:       make([]string, 0),
		}

		// Explicit batch mode (--non-interactive/-y): keep today's full
		// behavior, same as [a]/[r] in the interactive TUI.
		syncRepository(ctx, item, nil, false)
		fmt.Printf("  ↳ Result: %s (%s)\n", item.StatusMsg, item.CurrentBranch)
		if item.DraftPRURL != "" {
			fmt.Printf("  ↳ Draft PR: %s\n", item.DraftPRURL)
		}
		if item.Status == git.StatusError || item.Status == git.StatusRebaseConflict {
			problems = append(problems, batchProblem{name, item.StatusMsg, lastLog(item.Logs)})
		}
	}

	if ctx.Err() != nil {
		fmt.Printf("\nBatch sync interrupted; remaining repositories were not processed.\n")
		printProblems("Before that, it met", problems)
		return
	}
	if len(problems) == 0 {
		fmt.Printf("\nBatch sync complete.\n")
	}
	printProblems("Batch sync finished with", problems)
}

// batchProblem is one thing a batch run could not do.
type batchProblem struct{ name, status, reason string }

func printProblems(intro string, problems []batchProblem) {
	if len(problems) == 0 {
		return
	}
	noun := "problems"
	if len(problems) == 1 {
		noun = "problem"
	}
	fmt.Printf("\n%s %d %s:\n", intro, len(problems), noun)
	for _, p := range problems {
		fmt.Printf("\n  ✗ %s: %s\n", p.name, p.status)
		for _, line := range strings.Split(p.reason, "\n") {
			if line = strings.TrimSpace(jobs.SanitizeTerminal(line)); line != "" {
				fmt.Printf("    %s\n", line)
			}
		}
	}
}

// lastLog is a repository's final log entry, which gives the reason for its
// status, without the icon that only a patched font can show.
func lastLog(logs []string) string {
	if len(logs) == 0 {
		return ""
	}
	last := logs[len(logs)-1]
	if r, size := utf8.DecodeRuneInString(last); unicode.Is(unicode.Co, r) {
		last = last[size:]
	}
	return strings.TrimSpace(last)
}
