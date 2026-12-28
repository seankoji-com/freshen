package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seankoji-com/freshen/pkg/jobs"
	"github.com/seankoji-com/freshen/pkg/proc"
)

// CommandRunner abstracts external command execution so it can be faked in tests.
// Implementations return stdout on success; on failure the returned error should
// include any stderr output so callers get diagnostic detail without managing buffers.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// execRunner is the production CommandRunner backed by proc.Command.
type execRunner struct{}

func (e *execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := proc.Command(ctx, name, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		// Windows gives a killed process exit status 1, which is also an answer
		// from git ("no such ref"), so report why it was killed, not its status.
		if ctxErr := ctx.Err(); ctxErr != nil && !stillRunning(err) {
			err = fmt.Errorf("%w (%v)", ctxErr, err)
		}
		if stderr := strings.TrimSpace(errOut.String()); stderr != "" {
			return out.Bytes(), fmt.Errorf("%w: %s", err, stderr)
		}
		return out.Bytes(), err
	}
	return out.Bytes(), nil
}

// runCmd, outputCmd and combinedCmd are the proc functions of the same
// names, run on the paths the command acts on (see commandPaths). A command
// does not start while an earlier change to an overlapping path is still
// running; one proc stops waiting for, because it or a process it started
// could not be stopped, holds its paths until every process it started has
// exited, so nothing else freshen runs can act on them meanwhile.
func runCmd(cmd *exec.Cmd) error {
	if err := checkUnfinishedCmd(cmd); err != nil {
		return err
	}
	return holdIfRunning(cmd, proc.Run(cmd))
}

func outputCmd(cmd *exec.Cmd) ([]byte, error) {
	if err := checkUnfinishedCmd(cmd); err != nil {
		return nil, err
	}
	out, err := proc.Output(cmd)
	return out, holdIfRunning(cmd, err)
}

func combinedCmd(cmd *exec.Cmd) ([]byte, error) {
	if err := checkUnfinishedCmd(cmd); err != nil {
		return nil, err
	}
	out, err := proc.CombinedOutput(cmd)
	return out, holdIfRunning(cmd, err)
}

// stillRunning reports an error from a command proc stopped waiting for.
func stillRunning(err error) bool {
	var running *proc.StillRunningError
	return errors.As(err, &running)
}

func holdIfRunning(cmd *exec.Cmd, err error) error {
	var running *proc.StillRunningError
	if errors.As(err, &running) {
		for _, path := range commandPaths(cmd) {
			holdUntil(path, commandName(cmd), running.Done)
		}
	}
	return err
}

// checkUnfinishedCmd is checkUnfinished for every path cmd acts on.
func checkUnfinishedCmd(cmd *exec.Cmd) error {
	for _, path := range commandPaths(cmd) {
		if err := checkUnfinished(path); err != nil {
			return err
		}
	}
	return nil
}

// commandPaths are the paths a git or gh command acts on: git's -C
// directory, a clone's destination, or else the command's working directory
// (none when it acts on none, like gh api). A worktree removal also acts on
// the worktree it deletes, which need not be inside the -C repository.
func commandPaths(cmd *exec.Cmd) []string {
	args := cmd.Args[1:]
	var path string
	switch i := slices.Index(args, "-C"); {
	case i >= 0 && i+1 < len(args):
		path, args = args[i+1], args[i+2:]
	case len(args) >= 3 && (args[0] == "clone" || (args[0] == "repo" && args[1] == "clone")):
		return []string{args[len(args)-1]}
	default:
		path = cmd.Dir
	}
	var paths []string
	if path != "" {
		paths = append(paths, path)
	}
	if len(args) >= 3 && args[0] == "worktree" && args[1] == "remove" {
		worktree := args[len(args)-1]
		if !filepath.IsAbs(worktree) && path != "" {
			worktree = filepath.Join(path, worktree)
		}
		paths = append(paths, worktree)
	}
	return paths
}

// commandName is the program and subcommand, e.g. "git pull", for messages
// about a held path.
func commandName(cmd *exec.Cmd) string {
	name := filepath.Base(cmd.Args[0])
	args := cmd.Args[1:]
	for i := 0; i < len(args); i++ {
		if args[i] == "-C" {
			i++
			continue
		}
		if name == "gh" && i+1 < len(args) {
			return name + " " + args[i] + " " + args[i+1]
		}
		return name + " " + args[i]
	}
	return name
}

// runner is the package-level CommandRunner; tests swap it for a fake.
var runner CommandRunner = &execRunner{}

// API pagination limits and timeouts
const (
	defaultRepoLimit     = 1000
	graphQLRepoLimit     = 100
	countsMaxPages       = (defaultRepoLimit + graphQLRepoLimit - 1) / graphQLRepoLimit
	defaultIssueLimit    = 50
	defaultPRLimit       = 50
	fetchTimeout         = 6 * time.Second
	countsFetchTimeout   = 15 * time.Second
	countsSweepTimeout   = countsMaxPages*countsFetchTimeout + 5*time.Second
	orgFetchTimeout      = 30 * time.Second
	branchResolveTimeout = 10 * time.Second
	// CleanupTimeout bounds the git cleanup a sync runs on a fresh context
	// after its own context is cancelled or times out: aborting a merge or
	// rebase, then finding and restoring the auto-stash. Every cleanup
	// sequence shares one such deadline, so a cancelled sync finishes within
	// CleanupTimeout. main's shutdown grace period is sized from it, so the
	// process never exits (and kills git) mid-restore.
	CleanupTimeout = 10 * time.Second
	// syncTimeout caps one repository's sync of an existing checkout, so a
	// stalled network call cannot hold a worker slot forever. Cloning has
	// its own, longer cloneTimeout.
	syncTimeout = 10 * time.Minute
)

// cloneTimeout caps a first clone, which can legitimately take much longer
// than a sync, and checkoutTimeout caps one branch switch. A hung clone or
// checkout then fails its sync or action instead of holding it open.
// Variables so tests can shorten them.
var (
	cloneTimeout    = 30 * time.Minute
	checkoutTimeout = 2 * time.Minute
)

// branchReadTimeout bounds one read of a repository's branch state: the
// checked-out branch, the default branch, the open PR for a branch, the dirty
// check, or the branch, worktree and status listing. A hung git or gh read
// fails that read instead of holding a sync, an action's result or the
// repository detail open. A variable so tests can shorten it.
var branchReadTimeout = 30 * time.Second

// autoStashSeq makes each auto-stash message unique within this process.
var autoStashSeq atomic.Uint64

// errStashMissing reports that the stash entry a sync created is no longer in
// the stash list, so there is nothing of ours to restore.
var errStashMissing = errors.New("the auto-stash entry is no longer in the stash list")

// DisableTerminalPrompts stops git spawned by this process from prompting on
// the terminal for credentials, which would otherwise hang behind the TUI's
// alternate screen. Credential helpers and SSH agents keep working; a repo
// that needs interactive auth fails fast with an error instead. It is a no-op
// when GIT_TERMINAL_PROMPT is already set, so an explicit choice wins.
func DisableTerminalPrompts() {
	if _, ok := os.LookupEnv("GIT_TERMINAL_PROMPT"); !ok {
		_ = os.Setenv("GIT_TERMINAL_PROMPT", "0")
	}
}

type RepoStatus string

const (
	StatusPending         RepoStatus = "PENDING"
	StatusSyncing         RepoStatus = "SYNCING"
	StatusUpToDate        RepoStatus = "UP_TO_DATE"
	StatusUpdated         RepoStatus = "UPDATED"
	StatusStashedApplied  RepoStatus = "STASHED_APPLIED"
	StatusSwitchedDefault RepoStatus = "SWITCHED_DEFAULT"
	StatusRebased         RepoStatus = "REBASED"
	StatusRebaseConflict  RepoStatus = "REBASE_CONFLICT"
	StatusPRCreated       RepoStatus = "PR_CREATED"
	StatusCloned          RepoStatus = "CLONED"
	StatusArchived        RepoStatus = "ARCHIVED"
	StatusError           RepoStatus = "ERROR"
	// StatusSkipped marks a repo a safe-only sync left untouched because it
	// wasn't on its default branch — see SyncRepository's safeOnly param.
	StatusSkipped RepoStatus = "SKIPPED"
)

type GHRepoInfo struct {
	AmbiguousPath bool   `json:"-"`
	Name          string `json:"name"`
	IsArchived    bool   `json:"isArchived"`
	URL           string `json:"url"`
	SSHURL        string `json:"sshUrl"`
}

type RepoCounts struct {
	Issues int
	PRs    int
}

type IssueItem struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
}

type PRItem struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	HeadRefName string `json:"headRefName"`
	URL         string `json:"url"`
}

type BranchWorktreeDetails struct {
	Branches       []string
	LocalBranches  []string
	RemoteBranches []string
	Worktrees      []string
	ChangedFiles   []string
	// Each *Err names why that section's read failed; empty means it
	// succeeded. A failed section's slices are empty, so callers can tell an
	// unreadable section from a genuinely empty one.
	BranchesErr  string
	WorktreesErr string
	StatusErr    string
	// Unread marks details that no longer describe the checkout, because
	// the branch it is on changed before they could be read again. Every
	// section is empty and unknown, not empty and read.
	Unread bool
}

// Failed reports whether any section's read failed.
func (d BranchWorktreeDetails) Failed() bool {
	return d.BranchesErr != "" || d.WorktreesErr != "" || d.StatusErr != ""
}

// cleanBranchName trims whitespace and strips one leading * or + marker with or without a following space.
func cleanBranchName(s string) string {
	clean := strings.TrimSpace(s)
	// Strip one leading * or + with or without a following space
	if strings.HasPrefix(clean, "* ") {
		clean = strings.TrimPrefix(clean, "* ")
	} else if strings.HasPrefix(clean, "+ ") {
		clean = strings.TrimPrefix(clean, "+ ")
	} else if strings.HasPrefix(clean, "*") {
		clean = strings.TrimPrefix(clean, "*")
	} else if strings.HasPrefix(clean, "+") {
		clean = strings.TrimPrefix(clean, "+")
	}
	clean = strings.TrimSpace(clean)
	return clean
}

// GetLocalBranches returns local branch entries.
func (d BranchWorktreeDetails) GetLocalBranches() []string {
	if len(d.LocalBranches) > 0 {
		return d.LocalBranches
	}
	var local []string
	for _, b := range d.Branches {
		clean := cleanBranchName(b)
		if !strings.HasPrefix(clean, "remotes/") {
			local = append(local, b)
		}
	}
	return local
}

// GetRemoteBranches returns remote tracking branch entries.
func (d BranchWorktreeDetails) GetRemoteBranches() []string {
	if len(d.RemoteBranches) > 0 {
		return d.RemoteBranches
	}
	var remote []string
	for _, b := range d.Branches {
		clean := cleanBranchName(b)
		if strings.HasPrefix(clean, "remotes/") {
			remote = append(remote, b)
		}
	}
	return remote
}

type GraphQLOwnerResponse struct {
	Data struct {
		RepositoryOwner *struct {
			Repositories struct {
				Nodes []struct {
					Name   string `json:"name"`
					Issues struct {
						TotalCount int `json:"totalCount"`
					} `json:"issues"`
					PullRequests struct {
						TotalCount int `json:"totalCount"`
					} `json:"pullRequests"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"repositories"`
		} `json:"repositoryOwner"`
	} `json:"data"`
}

type RepoItem struct {
	AmbiguousPath bool
	Name          string
	GHRepoName    string
	Path          string
	URL           string
	IsArchived    bool
	IsNew         bool
	// CheckoutUnknown marks a repository whose path is not known to hold its
	// checkout: a refresh could not probe it and had no earlier record of it,
	// or something other than a checkout's root is there.
	CheckoutUnknown    bool
	CurrentBranch      string
	OriginalBranch     string
	DefaultBranch      string
	Ahead              int  // commits ahead of the upstream, when known
	Behind             int  // commits behind the upstream, when known
	HasUpstream        bool // false when the branch has no upstream
	HasUnstagedChanges bool
	ExistingPRURL      string
	OpenIssuesCount    int
	OpenPRsCount       int
	IssuesList         []IssueItem
	PRsList            []PRItem
	HasLoadedIssues    bool
	HasLoadedPRs       bool
	IsLoadingIssues    bool
	IsLoadingPRs       bool
	HasLoadedCounts    bool
	CountsStale        bool
	CountsUpdatedAt    time.Time
	LocalMetadataStale bool
	BranchDetails      BranchWorktreeDetails
	Status             RepoStatus
	StatusMsg          string
	Stashed            bool
	DraftPRURL         string
	Logs               []string
	ErrorErr           error
}

// ShortenHomePath replaces user home directory prefix with ~.
func ShortenHomePath(path string) string {
	home, err := os.UserHomeDir()
	if err == nil && strings.HasPrefix(path, home) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

// aliasToRemote and aliasToLocal hold user-supplied repo alias pairs
// registered via the repeatable --alias local=remote flag (see AddAlias).
// They are consulted before the built-in defaults below, so a user-supplied
// pair overrides a built-in one for the same key.
var (
	aliasToRemote = make(map[string]string) // local -> remote
	aliasToLocal  = make(map[string]string) // remote -> local
)

// AddAlias registers a local/remote repo alias pair, overriding the built-in
// defaults in GetLocalDirName/GetGHRepoName for that pair. Intended to be
// called during flag parsing, before any concurrent use of this package.
// The local half is validated here (it becomes a directory name joined onto the
// target directory), so a bad --alias is a startup error rather than a runtime
// path collapse. The remote half is validated the same way because it is used
// as a clone target name.
func AddAlias(local, remote string) error {
	if _, ok := sanitizeDirName(local); !ok {
		return fmt.Errorf("invalid local alias name %q: must be a single path segment, not empty, %q or %q", local, ".", "..")
	}
	if _, ok := sanitizeDirName(remote); !ok {
		return fmt.Errorf("invalid remote alias name %q: must be a single path segment, not empty, %q or %q", remote, ".", "..")
	}
	// A later pair for the same local or remote name replaces the earlier
	// one completely. Drop the replaced pair's other half, or two GitHub repos
	// would resolve to the same folder (or one folder to two repos).
	if prev, ok := aliasToRemote[local]; ok && prev != remote {
		delete(aliasToLocal, prev)
	}
	if prev, ok := aliasToLocal[remote]; ok && prev != local {
		delete(aliasToRemote, prev)
	}
	aliasToRemote[local] = remote
	aliasToLocal[remote] = local
	return nil
}

// GetLocalDirName maps GitHub repository name to local folder alias.
// The only built-in alias is .github -> github; add others with --alias or
// the config file's aliases list.
// User-supplied aliases from --alias take precedence; see AddAlias.
// The second return value reports whether the result is a safe single path
// segment; callers MUST check it and skip the repo when false rather than
// joining an unusable name onto the target directory.
func GetLocalDirName(ghRepo string) (string, bool) {
	if local, ok := aliasToLocal[ghRepo]; ok {
		return sanitizeDirName(local)
	}
	var name string
	switch ghRepo {
	case ".github":
		name = "github"
	default:
		name = ghRepo
	}
	return sanitizeDirName(name)
}

// sanitizeDirName reports whether name is safe to join onto a parent directory
// as a single path segment, returning it unchanged when it is.
//
// It deliberately never rewrites the name. Stripping the offending characters
// instead would map distinct repos onto one directory (GitHub allows dots, so
// "evil" and "..evil" are different repos) and — worse — collapse "..", "." and
// "foo/.." to "", which filepath.Join resolves back to the parent directory
// itself, handing the whole repos root to os.RemoveAll. Rejection is the only
// safe failure mode, so ok=false means "refuse", never "use the default".
func sanitizeDirName(name string) (string, bool) {
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return "", false
	}
	// Clean leaves a valid single segment untouched ("foo..bar" stays as-is) but
	// rewrites anything with traversal or redundant separators still in it.
	if filepath.Clean(name) != name || filepath.Base(name) != name {
		return "", false
	}
	return name, true
}

// GetGHRepoName maps local folder alias to GitHub repository name.
// The only built-in alias is github -> .github; see GetLocalDirName.
// User-supplied aliases from --alias take precedence; see AddAlias, which
// validates both halves of every pair so an alias always round-trips with
// GetLocalDirName. Non-alias inputs are local directory entries, which are
// single path segments by construction.
func GetGHRepoName(localDir string) string {
	if remote, ok := aliasToRemote[localDir]; ok {
		return remote
	}
	switch localDir {
	case "github":
		return ".github"
	default:
		return localDir
	}
}

// FetchOrgRepos queries GitHub CLI for all repositories in the specified organization.
func FetchOrgRepos(parent context.Context, org string) ([]GHRepoInfo, error) {
	ctx, cancel := context.WithTimeout(parent, orgFetchTimeout)
	defer cancel()
	out, err := runner.Run(ctx, "gh", "repo", "list", org, "--limit", fmt.Sprintf("%d", defaultRepoLimit), "--json", "name,isArchived,url,sshUrl")
	if err != nil {
		return nil, fmt.Errorf("failed to fetch gh repos for org %s: %w", org, err)
	}

	var repos []GHRepoInfo
	if err := json.Unmarshal(out, &repos); err != nil {
		return nil, fmt.Errorf("failed to parse gh JSON output: %w", err)
	}

	// An alias can collide with another repository's unaliased name.
	// Record this before the TUI indexes the list by local directory.
	seen := make(map[string]int)
	for i, repo := range repos {
		local, ok := GetLocalDirName(repo.Name)
		if !ok {
			continue
		}
		key := strings.ToLower(local)
		if prev, found := seen[key]; found {
			repos[prev].AmbiguousPath = true
			repos[i].AmbiguousPath = true
		}
		seen[key] = i
	}
	return repos, nil
}

// FetchOrgRepoCounts queries GraphQL API for open issue and PR counts per repo.
func FetchOrgRepoCounts(parent context.Context, org string) (map[string]RepoCounts, error) {
	if err := parent.Err(); err != nil {
		return map[string]RepoCounts{}, err
	}
	sweepCtx, sweepCancel := context.WithTimeout(parent, countsSweepTimeout)
	defer sweepCancel()

	query := fmt.Sprintf(`query($login: String!, $endCursor: String) { repositoryOwner(login: $login) { repositories(first: %d, after: $endCursor) { nodes { name issues(states: OPEN) { totalCount } pullRequests(states: OPEN) { totalCount } } pageInfo { hasNextPage endCursor } } } }`, graphQLRepoLimit)
	result := make(map[string]RepoCounts)
	cursor := ""
	fetched := 0
	for page := 0; page < countsMaxPages; page++ {
		args := []string{"api", "graphql", "-f", fmt.Sprintf("query=%s", query), "-F", fmt.Sprintf("login=%s", org)}
		if cursor != "" {
			args = append(args, "-F", "endCursor="+cursor)
		}
		pageCtx, cancel := context.WithTimeout(sweepCtx, countsFetchTimeout)
		out, err := runner.Run(pageCtx, "gh", args...)
		cancel()
		if err != nil {
			return result, fmt.Errorf("gh api graphql failed for org %s: %w", org, err)
		}

		var resp GraphQLOwnerResponse
		if err := json.Unmarshal(out, &resp); err != nil {
			return result, err
		}
		if resp.Data.RepositoryOwner == nil {
			return result, fmt.Errorf("gh api graphql returned no repository owner for org %s", org)
		}
		repositories := resp.Data.RepositoryOwner.Repositories
		if repositories.PageInfo.HasNextPage && len(repositories.Nodes) == 0 {
			return result, fmt.Errorf("gh api graphql returned an empty repository page with another page pending for org %s", org)
		}
		for _, node := range repositories.Nodes {
			result[node.Name] = RepoCounts{
				Issues: node.Issues.TotalCount,
				PRs:    node.PullRequests.TotalCount,
			}
		}
		fetched += len(repositories.Nodes)
		if !repositories.PageInfo.HasNextPage {
			return result, nil
		}
		if repositories.PageInfo.EndCursor == "" || repositories.PageInfo.EndCursor == cursor {
			return result, fmt.Errorf("gh api graphql returned an invalid repository cursor for org %s", org)
		}
		if page == countsMaxPages-1 || fetched >= defaultRepoLimit {
			return result, fmt.Errorf("gh api graphql repository counts truncated at %d repositories for org %s", defaultRepoLimit, org)
		}
		cursor = repositories.PageInfo.EndCursor
	}
	return result, fmt.Errorf("gh api graphql repository counts exceeded the page limit for org %s", org)
}

// GetRepoBranchDetails fetches branches, worktrees, and changed file details
// under one branchReadTimeout deadline. A read that fails records why in its section's *Err field instead of
// reporting an empty section; once ctx ends, the remaining reads are skipped
// and marked failed.
func GetRepoBranchDetails(ctx context.Context, path, defaultBranch string) BranchWorktreeDetails {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	var details BranchWorktreeDetails

	var branches []string
	branches, details.BranchesErr = readGitLines(ctx, path, "branch", "-a")
	for _, trimmed := range branches {
		details.Branches = append(details.Branches, trimmed)
		if strings.HasPrefix(cleanBranchName(trimmed), "remotes/") {
			details.RemoteBranches = append(details.RemoteBranches, trimmed)
		} else {
			details.LocalBranches = append(details.LocalBranches, trimmed)
		}
	}
	details.Worktrees, details.WorktreesErr = readGitLines(ctx, path, "worktree", "list")
	details.ChangedFiles, details.StatusErr = readGitLines(ctx, path, "status", "--short")
	return details
}

// readGitLines runs a read-only git command in path and returns its non-blank
// output lines, or a one-line reason it failed.
func readGitLines(ctx context.Context, path string, args ...string) ([]string, string) {
	if err := ctx.Err(); err != nil {
		return nil, gitReadFailure(err)
	}
	cmd := proc.Command(ctx, "git", append([]string{"-C", path}, args...)...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, gitReadFailure(ctxErr)
		}
		if stderr := strings.TrimSpace(errOut.String()); stderr != "" {
			first, _, _ := strings.Cut(stderr, "\n")
			return nil, strings.TrimSpace(first)
		}
		return nil, err.Error()
	}
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines, ""
}

func gitReadFailure(err error) string {
	switch {
	case errors.Is(err, errPathUnanswered):
		return errPathUnanswered.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "git did not answer before the deadline"
	case errors.Is(err, context.Canceled):
		return "read cancelled"
	}
	return err.Error()
}

type PruneResult struct {
	RemovedWorktrees     []string
	PrunedWorktrees      []string
	DirtyWorktrees       []string
	UnavailableWorktrees []string
	ProtectedBranches    []string
	UnpushedBranches     []string
	DeletedBranches      []string
	Failures             []string
}

// worktreePruneExpire gives temporarily unavailable mounts a recovery window
// before Git may classify their registrations as stale.
var worktreePruneExpire = "3.months.ago"

// PruneBranchesAndWorktrees fetches and prunes remote tracking branches,
// removes clean secondary worktrees, and deletes non-default local branches.
// It verifies every destructive target before removing anything.
func PruneBranchesAndWorktrees(ctx context.Context, item *RepoItem) (PruneResult, error) {
	var result PruneResult
	if item == nil {
		return result, fmt.Errorf("repository is required")
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err := checkUnfinished(item.Path); err != nil {
		return result, err
	}
	if err := requireCheckout(ctx, item); err != nil {
		return result, err
	}
	defaultBranch, err := ResolveDefaultBranch(ctx, item.Path)
	if err != nil {
		return result, err
	}
	knownDefault := strings.TrimSpace(item.DefaultBranch)
	if knownDefault == "" || strings.EqualFold(knownDefault, "HEAD") {
		return result, fmt.Errorf("displayed default branch is unresolved; sync the repository and review it before pruning")
	}
	if knownDefault != defaultBranch {
		return result, fmt.Errorf("default branch changed from %q to %q; sync the repository and confirm pruning again", knownDefault, defaultBranch)
	}
	if !localBranchExists(ctx, item.Path, defaultBranch) {
		return result, fmt.Errorf("verified default branch %q has no local branch; fetch or sync it before pruning", defaultBranch)
	}
	currentBranch, err := resolveCurrentBranch(ctx, item.Path)
	if err != nil {
		return result, err
	}
	item.DefaultBranch = defaultBranch
	item.CurrentBranch = currentBranch
	path := item.Path

	// 1. Fetch & prune deleted remote-tracking references from origin
	// Best-effort: a failure here shouldn't block local branch/worktree cleanup.
	if err := runCmd(proc.Command(ctx, "git", "-C", path, "fetch", "--prune", "origin")); err != nil {
		slog.Warn("git fetch --prune failed", "path", path, "error", err)
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	// 2. Inventory every registered secondary worktree before removing any of
	// them. Git's prunable marker observes its normal expiry grace period, so a
	// newly unavailable mount stays protected while an expired stale
	// registration can be cleaned up.
	cmdWorktree := proc.Command(ctx, "git", "-C", path, "worktree", "list", "--porcelain", "--expire="+worktreePruneExpire)
	var wtOut bytes.Buffer
	cmdWorktree.Stdout = &wtOut
	if err := runCmd(cmdWorktree); err != nil {
		return result, fmt.Errorf("list worktrees: %w", err)
	}
	type worktreeRef struct {
		path     string
		branch   string
		prunable bool
	}
	var worktrees []worktreeRef
	var current worktreeRef
	for _, line := range strings.Split(wtOut.String(), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			if current.path != "" && !sameExistingPath(ctx, current.path, path) {
				worktrees = append(worktrees, current)
			}
			current = worktreeRef{path: strings.TrimSpace(strings.TrimPrefix(line, "worktree "))}
		} else if strings.HasPrefix(line, "branch refs/heads/") {
			current.branch = strings.TrimSpace(strings.TrimPrefix(line, "branch refs/heads/"))
		} else if strings.HasPrefix(line, "prunable") {
			current.prunable = true
		}
	}
	if current.path != "" && !sameExistingPath(ctx, current.path, path) {
		worktrees = append(worktrees, current)
	}
	occupiedBranches := make(map[string]string)
	var staleWorktrees []worktreeRef
	for _, worktree := range worktrees {
		if worktree.branch != "" {
			occupiedBranches[worktree.branch] = worktree.path
		}
		if _, err := statWithin(ctx, worktree.path); errors.Is(err, os.ErrNotExist) {
			if worktree.prunable {
				staleWorktrees = append(staleWorktrees, worktree)
				continue
			}
			result.UnavailableWorktrees = append(result.UnavailableWorktrees, worktree.path)
			continue
		} else if err != nil {
			result.UnavailableWorktrees = append(result.UnavailableWorktrees, worktree.path)
			result.Failures = append(result.Failures, fmt.Sprintf("inspect worktree path %q before removal: %v", worktree.path, err))
			continue
		}
		statusCmd := proc.Command(ctx, "git", "-C", worktree.path, "status", "--porcelain", "--untracked-files=all")
		var statusOut bytes.Buffer
		statusCmd.Stdout = &statusOut
		if err := runCmd(statusCmd); err != nil {
			result.UnavailableWorktrees = append(result.UnavailableWorktrees, worktree.path)
			result.Failures = append(result.Failures, fmt.Sprintf("inspect worktree %q before removal: %v", worktree.path, err))
			continue
		}
		if strings.TrimSpace(statusOut.String()) != "" {
			result.DirtyWorktrees = append(result.DirtyWorktrees, worktree.path)
		}
	}
	if len(staleWorktrees) > 0 {
		if err := runCmd(proc.Command(ctx, "git", "-C", path, "worktree", "prune", "--expire="+worktreePruneExpire)); err != nil {
			result.Failures = append(result.Failures, fmt.Sprintf("prune expired worktree registrations: %v", err))
		} else {
			verifyCmd := proc.Command(ctx, "git", "-C", path, "worktree", "list", "--porcelain", "--expire="+worktreePruneExpire)
			verifyOut, err := outputCmd(verifyCmd)
			if err != nil {
				result.Failures = append(result.Failures, fmt.Sprintf("verify pruned worktree registrations: %v", err))
			} else {
				registered := make(map[string]bool)
				for _, line := range strings.Split(string(verifyOut), "\n") {
					if strings.HasPrefix(line, "worktree ") {
						registered[strings.TrimSpace(strings.TrimPrefix(line, "worktree "))] = true
					}
				}
				for _, worktree := range staleWorktrees {
					if registered[worktree.path] {
						result.UnavailableWorktrees = append(result.UnavailableWorktrees, worktree.path)
						continue
					}
					result.PrunedWorktrees = append(result.PrunedWorktrees, worktree.path)
					delete(occupiedBranches, worktree.branch)
				}
			}
		}
	}
	for _, worktree := range worktrees {
		if worktree.prunable || slices.Contains(result.UnavailableWorktrees, worktree.path) || slices.Contains(result.DirtyWorktrees, worktree.path) {
			continue
		}
		if err := runCmd(proc.Command(ctx, "git", "-C", path, "worktree", "remove", worktree.path)); err != nil {
			result.Failures = append(result.Failures, fmt.Sprintf("remove clean worktree %q: %v", worktree.path, err))
			continue
		}
		result.RemovedWorktrees = append(result.RemovedWorktrees, worktree.path)
		delete(occupiedBranches, worktree.branch)
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	// 3. Delete local non-default branches
	cmd := proc.Command(ctx, "git", "-C", path, "branch", "--format=%(refname:short)")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := runCmd(cmd); err != nil {
		return result, err
	}

	for _, b := range strings.Split(out.String(), "\n") {
		b = cleanBranchName(b)
		if b != "" && b != defaultBranch && b != currentBranch {
			if _, occupied := occupiedBranches[b]; occupied {
				result.ProtectedBranches = append(result.ProtectedBranches, b)
				continue
			}
			countCmd := proc.Command(ctx, "git", "-C", path, "rev-list", "--count", b, "--not", "--remotes")
			countOut, err := outputCmd(countCmd)
			if err != nil {
				result.Failures = append(result.Failures, fmt.Sprintf("inspect local-only commits on branch %q: %v", b, err))
				continue
			}
			unpushed, err := strconv.Atoi(strings.TrimSpace(string(countOut)))
			if err != nil {
				result.Failures = append(result.Failures, fmt.Sprintf("parse local-only commit count for branch %q: %v", b, err))
				continue
			}
			if unpushed > 0 {
				result.UnpushedBranches = append(result.UnpushedBranches, b)
				continue
			}
			delCmd := proc.Command(ctx, "git", "-C", path, "branch", "-D", b)
			if err := runCmd(delCmd); err != nil {
				result.Failures = append(result.Failures, fmt.Sprintf("delete local branch %q: %v", b, err))
				continue
			}
			result.DeletedBranches = append(result.DeletedBranches, b)
		}
	}
	if len(result.Failures) > 0 {
		return result, fmt.Errorf("prune completed partially: %s", strings.Join(result.Failures, "; "))
	}
	return result, nil
}

// sameExistingPath reports whether left and right name the same file. The
// probes end with ctx; a path that cannot be probed is compared by name.
func sameExistingPath(ctx context.Context, left, right string) bool {
	leftInfo, leftErr := statWithin(ctx, left)
	rightInfo, rightErr := statWithin(ctx, right)
	if leftErr == nil && rightErr == nil {
		return os.SameFile(leftInfo, rightInfo)
	}
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

// FetchOpenIssuesList retrieves open GitHub issues with a 6-second timeout context.
func FetchOpenIssuesList(org, ghRepo string) ([]IssueItem, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	target := fmt.Sprintf("%s/%s", org, ghRepo)
	cmd := proc.Command(ctx, "gh", "issue", "list", "--repo", target, "--state", "open", "--limit", fmt.Sprintf("%d", defaultIssueLimit), "--json", "number,title,url")
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		if stderr := strings.TrimSpace(errOut.String()); stderr != "" {
			return nil, fmt.Errorf("%w: %s", err, stderr)
		}
		return nil, err
	}

	var issues []IssueItem
	if err := json.Unmarshal(out.Bytes(), &issues); err != nil {
		return nil, err
	}
	if issues == nil {
		issues = []IssueItem{}
	}
	for i := range issues {
		issues[i].Title = jobs.SanitizeTerminal(issues[i].Title)
	}
	return issues, nil
}

// FetchOpenPRsList retrieves open GitHub pull requests with a 6-second timeout context.
func FetchOpenPRsList(org, ghRepo string) ([]PRItem, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	target := fmt.Sprintf("%s/%s", org, ghRepo)
	cmd := proc.Command(ctx, "gh", "pr", "list", "--repo", target, "--state", "open", "--limit", fmt.Sprintf("%d", defaultPRLimit), "--json", "number,title,headRefName,url")
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		if stderr := strings.TrimSpace(errOut.String()); stderr != "" {
			return nil, fmt.Errorf("%w: %s", err, stderr)
		}
		return nil, err
	}

	var prs []PRItem
	if err := json.Unmarshal(out.Bytes(), &prs); err != nil {
		return nil, err
	}
	if prs == nil {
		prs = []PRItem{}
	}
	for i := range prs {
		prs[i].Title = jobs.SanitizeTerminal(prs[i].Title)
		prs[i].HeadRefName = jobs.SanitizeTerminal(prs[i].HeadRefName)
	}
	return prs, nil
}

// FetchExistingPRURL checks if an open PR exists on GitHub for the given branch.
// An empty result means "no open PR found"; a lookup failure is logged so it is
// not silently mistaken for that, since callers act on the distinction.
func FetchExistingPRURL(ctx context.Context, repoPath, branch string) string {
	if branch == "" || branch == "HEAD" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	cmd := proc.Command(ctx, "gh", "pr", "list", "--head", branch, "--state", "open", "--json", "url", "--jq", ".[0].url")
	cmd.Dir = repoPath
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		slog.Warn("gh pr list failed", "path", repoPath, "branch", branch, "error", err, "stderr", strings.TrimSpace(errOut.String()))
		return ""
	}
	return strings.TrimSpace(out.String())
}

// IsGitRepo checks if a directory is the root of its own git working tree. A
// read that fails or passes branchReadTimeout counts as not a checkout.
func IsGitRepo(path string) bool {
	ok, err := readIsGitRepo(context.Background(), path)
	return ok && err == nil
}

// readIsGitRepo reports whether path is the root of its own git working tree,
// with the path probes and git sharing one branchReadTimeout deadline. Only a
// missing path or a directory with no .git entry means "not a checkout". The
// latter may still be inside one, where git would answer for the enclosing
// checkout and a sync would change that instead. Linked worktrees and
// submodules are roots: their .git entry is a file. Anything else git or the
// filesystem fails on, including permission, ownership and corruption errors,
// a hung git or a hung filesystem, is returned as an error with its
// diagnostic, so a sync never acts on a checkout it could not read.
func readIsGitRepo(ctx context.Context, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	if _, err := statBounded(ctx, path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if _, err := statBounded(ctx, filepath.Join(path, ".git")); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	// Git skips a .git directory it cannot use and answers for an enclosing
	// checkout instead. --show-prefix is then the way down from that root to
	// path; at a root it is empty. Unlike --show-toplevel it needs no
	// comparison between two spellings of one path.
	out, err := runner.Run(ctx, "git", "-C", path, "rev-parse", "--is-inside-work-tree", "--show-prefix")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, err
	}
	if strings.TrimRight(string(out), "\r\n") != "true" {
		return false, fmt.Errorf("git does not treat %s as the root of a working tree although it has a .git entry", path)
	}
	return true, nil
}

// requireCheckout refuses an action whose directory is no longer known to be a
// checkout's root: git run there could change an enclosing checkout.
func requireCheckout(ctx context.Context, item *RepoItem) error {
	isRepo, err := readIsGitRepo(ctx, item.Path)
	if err != nil {
		return fmt.Errorf("could not tell whether %s is a git checkout; nothing was changed: %w", item.Path, err)
	}
	if !isRepo {
		item.CheckoutUnknown = true
		return fmt.Errorf("%s is not the root of its own git checkout; nothing was changed", item.Path)
	}
	return nil
}

// statPath is the filesystem probe statBounded runs; tests swap it to block.
var statPath = os.Stat

// pathProbe is one statPath call, shared by every caller asking about the
// same path while it runs.
type pathProbe struct {
	done chan struct{}
	info fs.FileInfo
	err  error
}

// pathProbes holds the probes still running, by path. A probe that outlives
// its caller's deadline stays here until the filesystem answers, and later
// callers wait on it rather than start another, so a hung filesystem holds at
// most one goroutine per path.
var pathProbes = struct {
	sync.Mutex
	active map[string]*pathProbe
}{active: make(map[string]*pathProbe)}

// statBounded is os.Stat that returns when ctx ends, even if the filesystem
// never answers.
func statBounded(ctx context.Context, path string) (fs.FileInfo, error) {
	pathProbes.Lock()
	probe := pathProbes.active[path]
	if probe == nil {
		probe = &pathProbe{done: make(chan struct{})}
		pathProbes.active[path] = probe
		stat := statPath
		go func() {
			probe.info, probe.err = stat(path)
			pathProbes.Lock()
			delete(pathProbes.active, path)
			pathProbes.Unlock()
			close(probe.done)
		}()
	}
	pathProbes.Unlock()
	select {
	case <-probe.done:
		return probe.info, probe.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w (%s): %w", errPathUnanswered, path, ctx.Err())
		}
		return nil, ctx.Err()
	}
}

// errPathUnanswered marks a filesystem probe that passed its deadline, so the
// reason names the filesystem rather than git.
var errPathUnanswered = errors.New("the filesystem did not answer before the deadline")

// mkdirAll and removeAll are the filesystem changes changeBounded runs for a
// clone's directory and an archived repository's delete; tests swap them to
// block.
var (
	mkdirAll  = os.MkdirAll
	removeAll = (*os.Root).RemoveAll
)

// statWithin is statBounded under its own branchReadTimeout deadline.
func statWithin(ctx context.Context, path string) (fs.FileInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	return statBounded(ctx, path)
}

// DirExists reports whether path is a directory, under its own
// branchReadTimeout deadline. A missing path is (false, nil); a probe that
// fails or gets no answer is an error, so callers can tell "not there" from
// "could not tell".
func DirExists(ctx context.Context, path string) (bool, error) {
	info, err := statWithin(ctx, path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// ErrUnfinishedChange marks an operation refused because an earlier change to
// an overlapping path outlived its deadline and may still be running.
var ErrUnfinishedChange = errors.New("an earlier change to this path has not finished")

// heldPath is one change freshen stopped waiting for but could not stop.
type heldPath struct{ path, what string }

// unfinished holds the paths of changes that outlived their caller: a delete
// or directory creation the filesystem never answered, or a clone whose
// processes survived being killed. Go cannot interrupt a blocked filesystem
// call, so the change may still land; until it ends, no operation acts on an
// overlapping path.
var unfinished = struct {
	sync.Mutex
	held map[*heldPath]struct{}
}{held: make(map[*heldPath]struct{})}

// holdUntil refuses operations on path, and on paths inside or above it,
// until done is closed.
func holdUntil(path, what string, done <-chan struct{}) {
	held := &heldPath{path: path, what: what}
	unfinished.Lock()
	unfinished.held[held] = struct{}{}
	unfinished.Unlock()
	go func() {
		<-done
		unfinished.Lock()
		delete(unfinished.held, held)
		unfinished.Unlock()
	}()
}

// checkUnfinished returns an ErrUnfinishedChange error when a held change
// overlaps path.
func checkUnfinished(path string) error {
	if path == "" {
		return nil
	}
	unfinished.Lock()
	defer unfinished.Unlock()
	for held := range unfinished.held {
		if pathsOverlap(held.path, path) {
			return fmt.Errorf("%w: %s of %s may still be running; try again once it ends", ErrUnfinishedChange, held.what, held.path)
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	inside := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	return inside(a, b) || inside(b, a)
}

// startGate decides, exactly once, whether a bounded change starts or is
// abandoned: the worker claims it just before its first write, the caller
// when its context ends first. Whoever claims second loses, so a change the
// caller has reported as not started can never begin afterwards.
type startGate struct {
	mu    sync.Mutex
	state int // 0 undecided, 1 started, 2 abandoned
}

func (g *startGate) claim(state int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == 0 {
		g.state = state
	}
	return g.state == state
}

// errChangeNotStarted is what a worker returns when the caller abandoned the
// change before it began.
var errChangeNotStarted = errors.New("the change was not started")

// changeBounded runs change, a filesystem change to path, and returns when it
// does or when ctx ends. change must call begin immediately before its first
// write and return without writing when begin reports false. A context that
// has ended, or ends before begin, stops the change before it writes
// anything; a change that has begun and outlives ctx keeps running, so path
// is held until it ends and the error says so. beforeStart must be ctx or
// a child of ctx with a shorter deadline for validation only.
func changeBounded(ctx, beforeStart context.Context, path, what string, change func(begin func() bool) error) error {
	if err := checkUnfinished(path); err != nil {
		return err
	}
	if err := beforeStart.Err(); err != nil {
		return fmt.Errorf("%s of %s was not started (%w); nothing was changed", what, path, err)
	}
	gate := &startGate{}
	begin := func() bool {
		if beforeStart.Err() != nil || ctx.Err() != nil {
			gate.claim(2)
			return false
		}
		return gate.claim(1)
	}
	done := make(chan struct{})
	var err error
	go func() {
		err = change(begin)
		close(done)
	}()
	select {
	case <-done:
		return err
	case <-beforeStart.Done():
		select {
		case <-done:
			return err
		default:
		}
		if gate.claim(2) {
			// The worker has not written and never will; it may still be
			// reading (validating the path), so the path stays held until
			// it returns, but nothing was changed.
			holdUntil(path, what+" (stopped before it started)", done)
			return fmt.Errorf("%s of %s was stopped before it started (%w); nothing was changed", what, path, beforeStart.Err())
		}
	}
	// The first write won the gate. Only the caller can stop waiting now.
	select {
	case <-done:
		return err
	case <-ctx.Done():
		holdUntil(path, what, done)
		return fmt.Errorf("%w: %s of %s was still running when it was stopped (%w); freshen will not touch the path until it ends", ErrUnfinishedChange, what, path, ctx.Err())
	}
}

// GetOriginalBranch gets current checked out branch name or HEAD commit short hash.
// It returns "HEAD" when the read fails, including at branchReadTimeout.
func GetOriginalBranch(ctx context.Context, path string) string {
	branch, err := readCurrentBranch(ctx, path)
	if err != nil {
		return "HEAD"
	}
	return branch
}

// readCurrentBranch returns the checked-out branch, or the short HEAD commit
// when detached, under its own branchReadTimeout deadline. It returns an error
// rather than a placeholder when neither can be read.
func readCurrentBranch(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()

	out, err := runner.Run(ctx, "git", "-C", path, "symbolic-ref", "--short", "HEAD")
	if branch := strings.TrimSpace(string(out)); err == nil && branch != "" {
		return branch, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}

	out, err = runner.Run(ctx, "git", "-C", path, "rev-parse", "--short", "HEAD")
	if commit := strings.TrimSpace(string(out)); err == nil && commit != "" {
		return commit, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err == nil {
		err = errors.New("git printed no branch or commit for HEAD")
	}
	return "", err
}

// ghDefaultBranch resolves a repo's default branch through each configured
// remote before falling back to gh's working-directory resolution. It is a
// package-level var so tests can fake this tier without spawning gh.
var ghDefaultBranch = func(ctx context.Context, path string) (string, error) {
	remoteOut, remoteErr := runner.Run(ctx, "git", "-C", path, "remote")
	if remoteErr == nil {
		names := strings.Fields(string(remoteOut))
		if originIndex := slices.Index(names, "origin"); originIndex > 0 {
			names[0], names[originIndex] = names[originIndex], names[0]
		}
		for _, name := range names {
			remoteURL, err := runner.Run(ctx, "git", "-C", path, "remote", "get-url", name)
			if err != nil {
				continue
			}
			target, err := githubRepoTarget(string(remoteURL))
			if err != nil {
				continue
			}
			out, err := runner.Run(ctx, "gh", "repo", "view", target, "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
			if err == nil && strings.TrimSpace(string(out)) != "" {
				return string(out), nil
			}
		}
	}

	cmd := proc.Command(ctx, "gh", "repo", "view", "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
	cmd.Dir = path
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := runCmd(cmd); err != nil {
		if stderr := strings.TrimSpace(errOut.String()); stderr != "" {
			return "", fmt.Errorf("%w: %s", err, stderr)
		}
		return "", err
	}
	return out.String(), nil
}

func githubRepoTarget(remote string) (string, error) {
	remote = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(remote), ".git"))
	if strings.HasPrefix(remote, "git@") {
		parts := strings.SplitN(strings.TrimPrefix(remote, "git@"), ":", 2)
		if len(parts) == 2 && parts[0] != "" && strings.Count(strings.Trim(parts[1], "/"), "/") == 1 {
			path := strings.Trim(parts[1], "/")
			if parts[0] == "github.com" {
				return path, nil
			}
			return parts[0] + "/" + path, nil
		}
	}
	if parsed, err := url.Parse(remote); err == nil && parsed.Host != "" {
		path := strings.Trim(parsed.Path, "/")
		if strings.Count(path, "/") == 1 {
			if parsed.Host == "github.com" {
				return path, nil
			}
			return parsed.Host + "/" + path, nil
		}
	}
	return "", fmt.Errorf("remote %q is not a GitHub repository", remote)
}

// LocalCheckout is what a refresh reads from one checkout.
type LocalCheckout struct {
	// IsRepo is false only when the path is confirmed not to be a checkout's
	// root: it does not exist, or it is a directory without a .git entry.
	IsRepo        bool
	CurrentBranch string // "" when it could not be read
	DefaultBranch string // "" when it could not be read; local tiers only
	Ahead         int    // commits ahead of the upstream, when known
	Behind        int    // commits behind the upstream, when known
	HasUpstream   bool
}

// readAheadBehind reads the divergence from the branch's upstream. A missing
// upstream is not an error; the caller simply has no divergence to show.
func readAheadBehind(ctx context.Context, path string) (ok bool, ahead, behind int) {
	readCtx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	lines, readErr := readGitLines(readCtx, path, "rev-list", "--left-right", "--count", "HEAD...@{upstream}")
	if readErr != "" || len(lines) == 0 {
		return false, 0, 0
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 2 {
		return false, 0, 0
	}
	a, errA := strconv.Atoi(fields[0])
	b, errB := strconv.Atoi(fields[1])
	if errA != nil || errB != nil {
		return false, 0, 0
	}
	return true, a, b
}

// ReadLocalCheckout reads whether path is a checkout and, if so, its checked
// out and default branches, without the networked GitHub tier. Each read has
// its own branchReadTimeout deadline. A checkout check that fails returns an
// error and a zero LocalCheckout, so the caller can tell "not a checkout"
// from "could not tell"; a branch read that fails leaves that branch empty
// and is reported in the error, which names each failed read.
func ReadLocalCheckout(ctx context.Context, path string) (LocalCheckout, error) {
	isRepo, err := readIsGitRepo(ctx, path)
	if err != nil {
		return LocalCheckout{}, fmt.Errorf("could not tell whether it is a checkout (%s)", readFailure(err))
	}
	if !isRepo {
		return LocalCheckout{}, nil
	}
	checkout := LocalCheckout{IsRepo: true}
	var failed []string
	if checkout.CurrentBranch, err = readCurrentBranch(ctx, path); err != nil {
		failed = append(failed, "checked-out branch ("+readFailure(err)+")")
	}
	if checkout.DefaultBranch, err = readDefaultBranch(ctx, path, false); err != nil {
		failed = append(failed, "default branch ("+readFailure(err)+")")
	}
	checkout.HasUpstream, checkout.Ahead, checkout.Behind = readAheadBehind(ctx, path)
	if len(failed) > 0 {
		return checkout, fmt.Errorf("could not read the %s", strings.Join(failed, " or the "))
	}
	return checkout, nil
}

// GetDefaultBranch determines default branch (main/master) for a git repository.
// ctx allows the caller to abort the lookup, including the networked gh tier.
func GetDefaultBranch(ctx context.Context, path string) string {
	return getDefaultBranch(ctx, path, true)
}

// GetDefaultBranchLocal avoids the networked GitHub fallback during bulk workspace scans.
func GetDefaultBranchLocal(ctx context.Context, path string) string {
	return getDefaultBranch(ctx, path, false)
}

// ResolveDefaultBranch obtains GitHub's current default branch. Destructive
// and publishing actions use this strict path instead of scan-time guesses.
func ResolveDefaultBranch(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resolveCtx, cancel := context.WithTimeout(ctx, branchResolveTimeout)
	defer cancel()
	branch, err := ghDefaultBranch(resolveCtx, path)
	if err != nil {
		return "", fmt.Errorf("could not query GitHub's default branch; check 'gh auth status' and network access, then retry: %w", err)
	}
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.EqualFold(branch, "HEAD") {
		return "", fmt.Errorf("GitHub returned an invalid default branch %q", branch)
	}
	return branch, nil
}

func localBranchExists(ctx context.Context, path, branch string) bool {
	ref := "refs/heads/" + branch
	_, err := runner.Run(ctx, "git", "-C", path, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

func ensureLocalDefaultBranch(ctx context.Context, path, branch string) error {
	if localBranchExists(ctx, path, branch) {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, orgFetchTimeout)
	defer cancel()
	refspec := branch + ":refs/heads/" + branch
	if _, err := runner.Run(fetchCtx, "git", "-C", path, "fetch", "origin", refspec); err != nil {
		return fmt.Errorf("GitHub default branch %q is not local and could not be fetched from origin: %w", branch, err)
	}
	if !localBranchExists(fetchCtx, path, branch) {
		return fmt.Errorf("GitHub default branch %q is still unavailable locally after fetch", branch)
	}
	return nil
}

func resolveCurrentBranch(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	out, err := runner.Run(ctx, "git", "-C", path, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve current branch: %w", err)
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" || strings.EqualFold(branch, "HEAD") {
		return "", fmt.Errorf("invalid current branch %q", branch)
	}
	ref := "refs/heads/" + branch
	if _, err := runner.Run(ctx, "git", "-C", path, "show-ref", "--verify", "--quiet", ref); err != nil {
		return "", fmt.Errorf("current branch %q has no local branch: %w", branch, err)
	}
	return branch, nil
}

func getDefaultBranch(ctx context.Context, path string, allowGitHub bool) string {
	branch, err := readDefaultBranch(ctx, path, allowGitHub)
	if err != nil {
		return "HEAD"
	}
	return branch
}

// readDefaultBranch resolves the default branch from origin/HEAD, then GitHub
// (when allowGitHub), then a local main or master, and finally the checked-out
// branch, all under one branchReadTimeout deadline. It returns an error once
// that deadline passes or the context ends, instead of a guess.
func readDefaultBranch(ctx context.Context, path string, allowGitHub bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()

	out, err := runner.Run(ctx, "git", "-C", path, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err == nil {
		ref := strings.TrimSpace(string(out))
		ref = strings.TrimPrefix(ref, "refs/remotes/origin/")
		ref = strings.TrimPrefix(ref, "origin/")
		if ref != "" {
			return ref, nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}

	if allowGitHub {
		if branch, err := ghDefaultBranch(ctx, path); err == nil {
			if branch = strings.TrimSpace(branch); branch != "" {
				return branch, nil
			}
		} else {
			slog.Warn("gh repo view failed", "path", path, "error", err)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}

	if _, err := runner.Run(ctx, "git", "-C", path, "show-ref", "--verify", "--quiet", "refs/heads/main"); err == nil {
		return "main", nil
	}
	if _, err := runner.Run(ctx, "git", "-C", path, "show-ref", "--verify", "--quiet", "refs/heads/master"); err == nil {
		return "master", nil
	}

	return readCurrentBranch(ctx, path)
}

// SyncProgress receives a snapshot of a repository after each state change
// during a sync. Each snapshot is owned by the receiver — the sync never writes
// to it again — so it can be read from another goroutine safely.
type SyncProgress func(*RepoItem)

// Clone returns a deep copy of the item, safe to hand to another goroutine.
// Slice fields are copied rather than shared, so appends on either side stay
// invisible to the other.
func (r *RepoItem) Clone() *RepoItem {
	if r == nil {
		return nil
	}
	c := *r
	c.Logs = append([]string(nil), r.Logs...)
	c.IssuesList = append([]IssueItem(nil), r.IssuesList...)
	c.PRsList = append([]PRItem(nil), r.PRsList...)
	c.BranchDetails = r.BranchDetails.clone()
	return &c
}

func (d BranchWorktreeDetails) clone() BranchWorktreeDetails {
	return BranchWorktreeDetails{
		Branches:       append([]string(nil), d.Branches...),
		LocalBranches:  append([]string(nil), d.LocalBranches...),
		RemoteBranches: append([]string(nil), d.RemoteBranches...),
		Worktrees:      append([]string(nil), d.Worktrees...),
		ChangedFiles:   append([]string(nil), d.ChangedFiles...),
		BranchesErr:    d.BranchesErr,
		WorktreesErr:   d.WorktreesErr,
		StatusErr:      d.StatusErr,
		Unread:         d.Unread,
	}
}

// syncSession pairs the repository being synced with the progress emitter, so
// every state change is published as an owned snapshot rather than left for a
// concurrent reader to catch mid-write.
type syncSession struct {
	item *RepoItem
	emit SyncProgress
	// rereadCtx, once set, makes finish re-read the branch details before
	// publishing. A read that fails, e.g. because ctx has ended, marks its
	// sections failed, so the TUI labels its earlier entries as such.
	rereadCtx context.Context
}

// log appends a line to the repository log and publishes a snapshot.
func (s *syncSession) log(format string, args ...any) {
	s.item.Logs = append(s.item.Logs, fmt.Sprintf(format, args...))
	s.publish()
}

// finish records a terminal status alongside its log line, in one snapshot.
func (s *syncSession) finish(status RepoStatus, statusMsg, format string, args ...any) {
	if status == StatusError && statusMsg != "Busy" && statusMsg != "Clone Err" {
		// A command this sync ran could not be stopped and holds the path;
		// say so, since every later step on it was refused.
		if err := checkUnfinished(s.item.Path); err != nil {
			s.item.Logs = append(s.item.Logs, fmt.Sprintf("󰅙 %v", err))
		}
	}
	if s.rereadCtx != nil {
		s.item.BranchDetails = GetRepoBranchDetails(s.rereadCtx, s.item.Path, s.item.DefaultBranch)
	}
	s.item.Status = status
	s.item.StatusMsg = statusMsg
	s.log(format, args...)
}

func (s *syncSession) publish() {
	if s.emit != nil {
		s.emit(s.item.Clone())
	}
}

// SyncRepository performs the exact branch workflow with brief status messages.
// ctx allows the caller to abort in-flight git operations (e.g. on app quit).
//
// item is mutated in place. When emit is non-nil it receives an owned snapshot
// after every state change, which is how the TUI follows progress without
// reading the struct this function is writing to.
//
// safeOnly restricts the sync to actions that never touch what branch is
// checked out: a plain pull on the default branch, or (if dirty) add+stash+
// pull, then restoring that exact stash entry. If the repo is on a feature
// branch, safeOnly skips it entirely rather than auto-switching to default or
// auto-rebasing — those
// stay available via an explicit, single-repo sync (safeOnly=false).
func SyncRepository(ctx context.Context, item *RepoItem, emit SyncProgress, safeOnly bool) {
	if ctx.Err() != nil {
		return
	}
	s := &syncSession{item: item, emit: emit}
	// Set when item.Path is not known to be a checkout. Git run there could
	// answer for an enclosing one, whose divergence is not this item's.
	notCheckout := false
	defer func() {
		if notCheckout {
			item.HasUpstream, item.Ahead, item.Behind = false, 0, 0
			s.publish()
			return
		}
		// The sync's own deadline is cancelled by a later defer, so this final
		// read gets its own bounded context.
		readCtx, cancel := context.WithTimeout(context.Background(), branchReadTimeout)
		ok, ahead, behind := readAheadBehind(readCtx, item.Path)
		cancel()
		item.HasUpstream, item.Ahead, item.Behind = ok, ahead, behind
		// The final finish snapshot was published before this read; publish one
		// more so the TUI receives the divergence that belongs to the final
		// branch state.
		s.publish()
	}()

	item.Status = StatusSyncing
	s.log("[%s] 󰓦 Starting sync for %s", time.Now().Format("15:04:05"), item.Name)

	if err := checkUnfinished(item.Path); err != nil {
		s.finish(StatusError, "Busy", "󰅙 %v; nothing was changed.", err)
		return
	}
	isRepo, readErr := readIsGitRepo(ctx, item.Path)
	if readErr != nil {
		notCheckout = true
		s.finish(StatusError, "Read Err", "󰅙 Could not tell whether '%s' is a git checkout (%s); nothing was changed.", item.Path, readFailure(readErr))
		return
	}
	if !isRepo {
		// Clone only where nothing exists. A directory that is not a checkout
		// may belong to an enclosing one, which a clone would write into.
		if _, statErr := statWithin(ctx, item.Path); statErr == nil {
			notCheckout = true
			item.CheckoutUnknown = true
			s.finish(StatusError, "Not a checkout", "󰅙 '%s' exists but is not the root of its own git checkout; nothing was changed. To clone there, move or remove it and sync again.", item.Path)
			return
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			notCheckout = true
			s.finish(StatusError, "Read Err", "󰅙 Could not tell whether '%s' exists (%s); nothing was changed.", item.Path, readFailure(statErr))
			return
		}
	}
	item.CheckoutUnknown = false
	if !isRepo {
		target := item.URL
		if target == "" && item.GHRepoName != "" {
			target = item.GHRepoName
		}
		if target == "" {
			s.finish(StatusError, "Not Found", "󰅙 '%s' is not a local git repository and has no remote repository target.", item.Path)
			return
		}

		s.log("↳ Repository not found locally. Cloning %s into %s...", target, item.Path)
		// Creating the directory, gh and the git fallback share one
		// cloneTimeout deadline.
		cloneCtx, cloneCancel := context.WithTimeout(ctx, cloneTimeout)
		defer cloneCancel()
		mkdir := mkdirAll
		if err := changeBounded(cloneCtx, cloneCtx, filepath.Dir(item.Path), "creating the directory", func(begin func() bool) error {
			if !begin() {
				return errChangeNotStarted
			}
			return mkdir(filepath.Dir(item.Path), 0o755)
		}); err != nil {
			s.finish(StatusError, "Clone Err", "󰅙 Failed to create directory: %v", err)
			return
		}

		cloneCmd := proc.Command(cloneCtx, "gh", "repo", "clone", target, item.Path)
		var cloneOut bytes.Buffer
		cloneCmd.Stdout = &cloneOut
		cloneCmd.Stderr = &cloneOut
		if err := runCmd(cloneCmd); err != nil {
			// A gh that failed has been reaped with every process it started
			// (proc.Run), so the git fallback cannot race a git gh left
			// behind. One that could not be stopped holds the path instead,
			// and the fallback does not run.
			if item.URL != "" && cloneCtx.Err() == nil && !stillRunning(err) {
				gitCloneCmd := proc.Command(cloneCtx, "git", "clone", item.URL, item.Path)
				var gitCloneOut bytes.Buffer
				gitCloneCmd.Stdout = &gitCloneOut
				gitCloneCmd.Stderr = &gitCloneOut
				err = runCmd(gitCloneCmd)
				cloneOut.WriteString("\n" + gitCloneOut.String())
			}
			if err != nil {
				if stillRunning(err) {
					s.finish(StatusError, "Clone Err", "󰅙 Cloning '%s' stopped, but a process it started is still running; freshen will not touch '%s' until it exits. Then remove the partial clone and sync again.", target, item.Path)
					return
				}
				if cloneCtx.Err() != nil {
					stopped := "did not finish within " + cloneTimeout.String()
					if !errors.Is(cloneCtx.Err(), context.DeadlineExceeded) {
						stopped = "was cancelled"
					}
					s.finish(StatusError, "Clone Err", "󰅙 Cloning '%s' %s and was stopped; a partial clone may remain at '%s'. Remove it, then sync again.", target, stopped, item.Path)
					return
				}
				s.finish(StatusError, "Clone Err", "󰅙 Failed to clone '%s': %s", target, strings.TrimSpace(cloneOut.String()))
				return
			}
		}

		// The clone has landed whatever the reads below find. A branch that
		// cannot be read stays empty (unresolved) rather than "HEAD", and the
		// log says so, so no later action targets a placeholder.
		item.IsNew = false
		origBranch, currentErr := readCurrentBranch(ctx, item.Path)
		defaultBranch, defaultErr := readDefaultBranch(ctx, item.Path, true)
		item.OriginalBranch = origBranch
		item.CurrentBranch = origBranch
		item.DefaultBranch = defaultBranch
		item.BranchDetails = GetRepoBranchDetails(ctx, item.Path, defaultBranch)
		if currentErr != nil || defaultErr != nil {
			var unread []string
			if currentErr != nil {
				unread = append(unread, "checked-out branch ("+readFailure(currentErr)+")")
			}
			if defaultErr != nil {
				unread = append(unread, "default branch ("+readFailure(defaultErr)+")")
			}
			s.log("󰀪 Cloned, but could not read the %s; press r to refresh before acting on it.", strings.Join(unread, " or the "))
			s.finish(StatusCloned, "Branch unread", "󰄬 Cloned into '%s'; its branches are unresolved until a refresh reads them.", item.Path)
			return
		}
		s.finish(StatusCloned, "Cloned", "󰄬 Successfully cloned into '%s' (%s).", item.Path, defaultBranch)
		return
	}

	// Cloning above runs on the caller's context only; everything from here
	// on works on an existing checkout and gets the syncTimeout cap.
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()

	// Every read that decides what the sync does must succeed: acting on a
	// placeholder branch or an unread dirty state could check out, pull or
	// skip the stash wrongly. Each read has its own branchReadTimeout.
	origBranch, readErr := readCurrentBranch(ctx, item.Path)
	if readErr != nil {
		s.finish(StatusError, "Read Err", "󰅙 Could not read the checked-out branch (%s); nothing was changed.", readFailure(readErr))
		return
	}
	item.OriginalBranch = origBranch
	item.CurrentBranch = origBranch
	defaultBranch, readErr := readDefaultBranch(ctx, item.Path, true)
	if readErr != nil {
		s.finish(StatusError, "Read Err", "󰅙 Could not read the default branch (%s); nothing was changed.", readFailure(readErr))
		return
	}
	item.DefaultBranch = defaultBranch

	// Unfinished work belongs to the user: a pull or rebase would fail on it,
	// cleaning up after that failure would abort it, and stashing would clear
	// the record of which files are still in conflict.
	if s.refuseUnfinished(ctx) {
		return
	}

	if origBranch != defaultBranch {
		item.ExistingPRURL = FetchExistingPRURL(ctx, item.Path, origBranch)
		if item.ExistingPRURL != "" {
			s.log("󰏫 Existing Open PR found: %s", item.ExistingPRURL)
		}
	}

	hasUnstagedChanges, readErr := readDirty(ctx, item.Path)
	if readErr != nil {
		s.finish(StatusError, "Read Err", "󰅙 Could not check '%s' for local changes (%s); nothing was stashed or pulled.", item.Path, readFailure(readErr))
		return
	}
	item.HasUnstagedChanges = hasUnstagedChanges
	// From here every outcome re-reads branches, worktrees and changed files
	// after its last git change, so the final snapshot describes the checkout
	// as the sync left it rather than as it found it.
	s.rereadCtx = ctx

	s.log(" Branch: %s | Default: %s | Unstaged: %v", origBranch, defaultBranch, hasUnstagedChanges)

	if origBranch == defaultBranch {
		if !hasUnstagedChanges {
			s.log(" On default branch '%s' (clean). Running git pull --no-rebase origin %s...", defaultBranch, defaultBranch)
			pullCmd := englishGit(ctx, item.Path, "pull", "--no-rebase", "origin", defaultBranch)
			var pullOut bytes.Buffer
			pullCmd.Stdout = &pullOut
			pullCmd.Stderr = &pullOut
			if err := runCmd(pullCmd); err == nil {
				if strings.Contains(pullOut.String(), "Already up to date.") {
					s.finish(StatusUpToDate, "OK", "󰄬 Successfully pulled '%s'.", defaultBranch)
				} else {
					s.finish(StatusUpdated, "Updated", "󰄬 Successfully pulled '%s'.", defaultBranch)
				}
			} else {
				s.pullFailed(err, defaultBranch, pullOut.String())
			}
			return
		}

		s.log(" On default branch '%s' (dirty). Stashing local changes (including untracked files), pulling origin %s, then restoring them...", defaultBranch, defaultBranch)

		// Stage untracked files so the stash takes them too. If this fails,
		// stop: pulling over unprotected untracked files is what the stash
		// exists to prevent.
		if out, err := combinedCmd(proc.Command(ctx, "git", "-C", item.Path, "add", "-A")); err != nil {
			s.finish(StatusError, "Stash Err", "󰅙 git add -A failed, nothing was stashed or pulled: %v %s", err, strings.TrimSpace(string(out)))
			return
		}
		// A unique message identifies this sync's entry in the stash list, so
		// restore never touches an entry the user (or another run) made.
		stashMsg := fmt.Sprintf("freshen auto-stash %s pid %d #%d", time.Now().Format(time.RFC3339Nano), os.Getpid(), autoStashSeq.Add(1))
		stashCmd := proc.Command(ctx, "git", "-C", item.Path, "stash", "push", "-m", stashMsg)
		if out, err := combinedCmd(stashCmd); err != nil {
			s.finish(StatusError, "Stash Err", "󰅙 Failed to stash local changes: %v %s", err, strings.TrimSpace(string(out)))
			return
		}

		// Everything from here to the end of cleanup may run after ctx is
		// cancelled, so it shares one fresh CleanupTimeout budget.
		lookupCtx, lookupCancel := context.WithTimeout(context.Background(), CleanupTimeout)
		stashed, err := findAutoStash(lookupCtx, item.Path, stashMsg)
		if err != nil {
			lookupCancel()
			// The push succeeded, so the changes are most likely stashed;
			// say so rather than claim nothing happened.
			item.Stashed = true
			s.finish(StatusError, "Stash Err", "󰅙 Stashed local changes but could not read the stash list (%v); nothing was pulled. Look for %q in git stash list.", err, stashMsg)
			return
		}
		if stashed == "" {
			lookupCancel()
			// "No local changes to save" exits 0 without creating an entry.
			s.finish(StatusError, "Stash Err", "󰅙 git stash created no entry; local changes left in place.")
			return
		}
		item.Stashed = true
		s.log("󰏗 Stashed local changes as %s (%s).", shortSHA(stashed), stashMsg)

		if ctx.Err() != nil {
			err := restoreStash(lookupCtx, item.Path, stashed)
			lookupCancel()
			if err != nil {
				s.finish(StatusError, "Stash Err", "󰅙 Sync cancelled after stashing and the stash could not be restored (%v) — changes are kept in stash %s.", err, stashed)
				return
			}
			item.Stashed = false
			s.log("󰅙 Sync cancelled after stashing — local changes restored.")
			return
		}
		lookupCancel()

		pullCmd := englishGit(ctx, item.Path, "pull", "--no-rebase", "origin", defaultBranch)
		var dirtyPullOut bytes.Buffer
		pullCmd.Stdout = &dirtyPullOut
		pullCmd.Stderr = &dirtyPullOut
		pullErr := runCmd(pullCmd)

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), CleanupTimeout)
		defer cleanupCancel()
		// A conflicted merge would block the restore; back it out first. The
		// sync refused to start with a merge already in progress, but the user
		// may have started one since.
		undone := false
		var clashing []string
		if pullErr != nil && startedMerge(cleanupCtx, item.Path, dirtyPullOut.String()) {
			undone = true
			clashing, _ = conflictedFiles(cleanupCtx, item.Path)
			if abortOut, abortErr := combinedCmd(proc.Command(cleanupCtx, "git", "-C", item.Path, "merge", "--abort")); abortErr != nil {
				undone = false
				s.log("󰀪 git merge --abort failed — repository may be left mid-merge: %v %s", abortErr, strings.TrimSpace(string(abortOut)))
			}
		}

		// apply keeps the entry on conflict, and restoreStash drops it only
		// after a clean apply, so nothing is lost either way.
		if err := restoreStash(cleanupCtx, item.Path, stashed); err != nil {
			if files, readErr := conflictedFiles(cleanupCtx, item.Path); pullErr == nil && readErr == nil && len(files) > 0 {
				s.finish(StatusError, "Conflict", "󰅙 Pulled '%s', but your uncommitted changes clash with it in %s. Edit the marked lines and run git add on each file, then sync again. Your original changes are kept in stash %s.", defaultBranch, fileList(files), stashed)
				return
			}
			s.finish(StatusError, "Conflict", "󰅙 Could not re-apply local changes: %v — they are kept in stash %s.", err, stashed)
			return
		}
		item.Stashed = false
		if undone && len(clashing) > 0 {
			s.finish(StatusError, "Pull Error", "󰅙 Your commits on '%s' clash with GitHub's in %s, so freshen undid the merge: your commits and uncommitted changes are back, and no merge is in progress. To resolve it yourself, commit your changes, then run git pull --no-rebase origin %s.", defaultBranch, fileList(clashing), defaultBranch)
			return
		}
		if undone {
			s.finish(StatusError, "Pull Error", "󰅙 Pulling '%s' stopped before its merge was committed, so freshen undid the merge: your commits and uncommitted changes are back, and no merge is in progress. Git said: %s", defaultBranch, withoutAdvice(dirtyPullOut.String()))
			return
		}
		if pullErr != nil {
			s.finish(StatusError, "Pull Error", "󰅙 git pull error (local changes restored): %s — %s", pullErr.Error(), strings.TrimSpace(dirtyPullOut.String()))
			return
		}
		s.finish(StatusStashedApplied, "Stashed", "󰄬 Successfully pulled '%s' and re-applied stashed changes.", defaultBranch)
		return
	}

	if safeOnly {
		s.finish(StatusSkipped, "Skipped", "󰒲 On feature branch '%s'; run [r] Sync to update manually.", origBranch)
		return
	}

	if !hasUnstagedChanges {
		s.log("󰀪 Feature branch '%s' is clean. Switching the checkout to '%s' (branch '%s' is kept) and running git pull --no-rebase origin %s...", origBranch, defaultBranch, origBranch, defaultBranch)

		// The pull request lookup can take long enough for the user to have
		// started something here since the first check.
		if s.refuseUnfinished(ctx) {
			return
		}
		coCmd := proc.Command(ctx, "git", "-C", item.Path, "checkout", defaultBranch)
		if err := runCmd(coCmd); err != nil {
			s.finish(StatusError, "Checkout Err", "󰅙 Failed to checkout '%s': %v", defaultBranch, err)
			return
		}
		item.CurrentBranch = defaultBranch

		pullCmd := englishGit(ctx, item.Path, "pull", "--no-rebase", "origin", defaultBranch)
		var pullOut bytes.Buffer
		pullCmd.Stdout = &pullOut
		pullCmd.Stderr = &pullOut
		if err := runCmd(pullCmd); err == nil {
			s.finish(StatusSwitchedDefault, "Switched", "󰄬 Switched from '%s' to '%s' and pulled.", origBranch, defaultBranch)
		} else {
			s.pullFailed(err, defaultBranch, pullOut.String())
		}
		return
	}

	s.log(" Feature branch '%s' has unstaged changes. Executing git fetch and git rebase origin/%s...", origBranch, defaultBranch)

	// Best-effort: the rebase below still runs against whatever refs are local.
	if err := runCmd(proc.Command(ctx, "git", "-C", item.Path, "fetch", "origin")); err != nil {
		s.log("󰀪 git fetch origin failed (continuing): %v", err)
	}
	// Check again: the lookup and the fetch can take long enough for the user
	// to have started a rebase of their own.
	if s.refuseUnfinished(ctx) {
		return
	}
	rebaseTarget := fmt.Sprintf("origin/%s", defaultBranch)
	// --autostash: without it git refuses to rebase a dirty tree at all. On
	// conflict, the --abort below restores the autostash.
	stashesBefore, stashListErr := stashEntries(ctx, item.Path)
	rebaseCmd := englishGit(ctx, item.Path, "rebase", "--autostash", rebaseTarget)
	var rebaseOut bytes.Buffer
	rebaseCmd.Stdout = &rebaseOut
	rebaseCmd.Stderr = &rebaseOut

	if err := runCmd(rebaseCmd); err == nil {
		// A rebase that succeeds but cannot re-apply its autostash still
		// exits 0; git keeps the changes as a new stash entry and leaves
		// conflict markers in the tree. Detect that by the entry it adds.
		verifyErr := stashListErr
		if verifyErr == nil {
			// A fresh context: a sync deadline landing right after the
			// rebase must not turn "could not check" into "clean".
			verifyCtx, verifyCancel := context.WithTimeout(context.Background(), CleanupTimeout)
			after, listErr := stashEntries(verifyCtx, item.Path)
			verifyCancel()
			verifyErr = listErr
			if listErr == nil && len(after) > len(stashesBefore) {
				item.Stashed = true
				conflictCtx, conflictCancel := context.WithTimeout(context.Background(), CleanupTimeout)
				files, filesErr := conflictedFiles(conflictCtx, item.Path)
				conflictCancel()
				if filesErr == nil && len(files) > 0 {
					s.finish(StatusRebaseConflict, "Conflict", "󰅙 Rebased '%s' onto '%s', but your uncommitted changes clash with it in %s. Edit the marked lines and run git add on each file, then sync again. Your original changes are kept in stash %s.", origBranch, rebaseTarget, fileList(files), after[0].sha)
					return
				}
				s.finish(StatusRebaseConflict, "Conflict", "󰅙 Rebased '%s' onto '%s', but re-applying local changes conflicted — resolve the conflicts; the changes are also kept in stash %s. %s", origBranch, rebaseTarget, after[0].sha, strings.TrimSpace(rebaseOut.String()))
				return
			}
		}
		if verifyErr != nil {
			s.finish(StatusError, "Unverified", "󰀪 Rebased '%s' onto '%s', but could not check whether local changes were re-applied (%v). Run git status and git stash list before relying on the tree.", origBranch, rebaseTarget, verifyErr)
			return
		}
		s.finish(StatusRebased, "Rebased", "󰄬 Rebased '%s' onto '%s'.", origBranch, rebaseTarget)
	} else {
		s.rebaseFailed(origBranch, rebaseTarget, rebaseOut.String())
	}
}

type stashEntry struct {
	ref     string // stash@{n}, valid only until the stash list next changes
	sha     string
	subject string
}

// stashEntries lists the stash, newest first.
func stashEntries(ctx context.Context, path string) ([]stashEntry, error) {
	out, err := outputCmd(proc.Command(ctx, "git", "-C", path, "stash", "list", "--format=%gd%x00%H%x00%gs"))
	if err != nil {
		return nil, fmt.Errorf("git stash list: %w", err)
	}
	var entries []stashEntry
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(line, "\x00", 3)
		if len(parts) != 3 {
			continue
		}
		entries = append(entries, stashEntry{ref: parts[0], sha: parts[1], subject: parts[2]})
	}
	return entries, nil
}

// findAutoStash returns the object ID of the stash entry whose subject ends
// with msg, or "" when there is none. The caller runs it on a fresh context:
// if the sync were cancelled right after "stash push", listing on the sync
// context would fail while the changes sat in a stash nobody restores.
func findAutoStash(ctx context.Context, path, msg string) (string, error) {
	entries, err := stashEntries(ctx, path)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		// git records the subject as "On <branch>: <msg>".
		if strings.HasSuffix(e.subject, ": "+msg) {
			return e.sha, nil
		}
	}
	return "", nil
}

// stashRefFor returns the current stash@{n} for the entry with object ID sha.
func stashRefFor(ctx context.Context, path, sha string) (string, error) {
	entries, err := stashEntries(ctx, path)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.sha == sha {
			return e.ref, nil
		}
	}
	return "", errStashMissing
}

// restoreStash applies the stash entry with object ID sha and then drops that
// entry only, wherever it now sits in the stash list. Other entries are never
// touched. It returns errStashMissing without changing anything when the
// entry is gone, and leaves the entry in place when the apply fails.
func restoreStash(ctx context.Context, path, sha string) error {
	if _, err := stashRefFor(ctx, path, sha); err != nil {
		return err
	}
	if out, err := combinedCmd(proc.Command(ctx, "git", "-C", path, "stash", "apply", sha)); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	// Re-resolve right before dropping: the list may have shifted.
	ref, err := stashRefFor(ctx, path, sha)
	if err != nil {
		return fmt.Errorf("changes re-applied but the stash entry could not be dropped: %w", err)
	}
	if out, err := combinedCmd(proc.Command(ctx, "git", "-C", path, "stash", "drop", ref)); err != nil {
		return fmt.Errorf("changes re-applied but git stash drop %s failed: %w %s", ref, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// mergeInProgress reports whether the repository has an unfinished merge.
func mergeInProgress(ctx context.Context, path string) bool {
	return runCmd(proc.Command(ctx, "git", "-C", path, "rev-parse", "-q", "--verify", "MERGE_HEAD")) == nil
}

// readDirty reports whether the working tree has staged, unstaged or
// untracked changes, under its own branchReadTimeout deadline. A failed read
// is an error, never "clean".
func readDirty(ctx context.Context, path string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	out, err := runner.Run(ctx, "git", "-C", path, "status", "--porcelain")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// readFailure is a one-line reason for a failed preflight read.
func readFailure(err error) string {
	first, _, _ := strings.Cut(gitReadFailure(err), "\n")
	return strings.TrimSpace(first)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// SwitchBranch switches checkout to target branch. The checkout ends when ctx
// does or after checkoutTimeout, whichever is first.
func SwitchBranch(ctx context.Context, item *RepoItem, targetBranch string) error {
	if err := checkUnfinished(item.Path); err != nil {
		return err
	}
	if err := requireCheckout(ctx, item); err != nil {
		item.Logs = append(item.Logs, fmt.Sprintf("󰅙 Failed to switch to branch '%s': %v", targetBranch, err))
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, checkoutTimeout)
	defer cancel()
	if _, err := runner.Run(ctx, "git", "-C", item.Path, "checkout", targetBranch); err != nil {
		if stillRunning(err) {
			err = fmt.Errorf("git checkout could not be stopped and may still be running; freshen will not touch %s until it exits, then run git status: %w", item.Path, err)
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("git checkout was stopped before it finished (%s); run git status before retrying: %w", gitReadFailure(ctxErr), ctxErr)
		}
		item.Logs = append(item.Logs, fmt.Sprintf("󰅙 Failed to switch to branch '%s': %v", targetBranch, err))
		return err
	}
	item.CurrentBranch = targetBranch
	item.StatusMsg = "Switched"
	item.Logs = append(item.Logs, fmt.Sprintf("󰄬 Switched branch to '%s'.", targetBranch))
	return nil
}

// CommitPushPRAndSwitchDefault commits unstaged changes, pushes to origin, creates/updates PR, and switches back to default branch.
func CommitPushPRAndSwitchDefault(ctx context.Context, item *RepoItem) error {
	if item == nil {
		return fmt.Errorf("repository is required")
	}
	if err := checkUnfinished(item.Path); err != nil {
		return err
	}
	if err := requireCheckout(ctx, item); err != nil {
		return err
	}
	defaultBranch, err := ResolveDefaultBranch(ctx, item.Path)
	if err != nil {
		return err
	}
	knownDefault := strings.TrimSpace(item.DefaultBranch)
	if knownDefault == "" || strings.EqualFold(knownDefault, "HEAD") {
		return fmt.Errorf("displayed default branch is unresolved; sync the repository and review it before publishing")
	}
	if knownDefault != defaultBranch {
		return fmt.Errorf("default branch changed from %q to %q; sync the repository and confirm publishing again", knownDefault, defaultBranch)
	}
	// Committing everything would commit conflict markers as if resolved.
	unfinished, err := readUnfinishedWork(ctx, item.Path)
	if err != nil {
		return fmt.Errorf("could not check for unfinished work (%s); nothing was committed or pushed", readFailure(err))
	}
	if unfinished != nil {
		// The TUI's one-line message can cut the advice off; the log keeps it.
		item.Logs = append(item.Logs, fmt.Sprintf("󰅙 '%s' %s; nothing was committed or pushed. %s, then try again.", item.Name, unfinished.problem, unfinished.next))
		return fmt.Errorf("%s %s; nothing was committed or pushed. %s, then try again", item.Name, unfinished.problem, unfinished.next)
	}
	if branchErr := ensureLocalDefaultBranch(ctx, item.Path, defaultBranch); branchErr != nil {
		return branchErr
	}
	branch, err := resolveCurrentBranch(ctx, item.Path)
	if err != nil {
		return err
	}
	if item.OriginalBranch != branch {
		item.ExistingPRURL = ""
	}
	item.DefaultBranch = defaultBranch
	item.CurrentBranch = branch
	item.OriginalBranch = branch
	if branch == "" || branch == item.DefaultBranch {
		return fmt.Errorf("cannot raise PR from default branch")
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	item.Logs = append(item.Logs, fmt.Sprintf("󰏫 Committing and pushing branch '%s' to raise/update PR...", branch))

	// add/commit are best-effort: if there's nothing to commit (or the commit
	// otherwise no-ops), we still want to push whatever's already committed.
	// Failures are logged rather than swallowed so they aren't invisible.
	if err := runCmd(proc.Command(ctx, "git", "-C", item.Path, "add", "-A")); err != nil {
		item.Logs = append(item.Logs, fmt.Sprintf("󰀪 git add -A failed (continuing): %v", err))
	}
	commitMsg := fmt.Sprintf("WIP: Updates on branch '%s'", branch)
	if err := runCmd(proc.Command(ctx, "git", "-C", item.Path, "commit", "-m", commitMsg)); err != nil {
		item.Logs = append(item.Logs, fmt.Sprintf("󰀪 git commit failed or had nothing to commit (continuing): %v", err))
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	pushCmd := proc.Command(ctx, "git", "-C", item.Path, "push", "-u", "origin", branch)
	var pushOut bytes.Buffer
	pushCmd.Stdout = &pushOut
	pushCmd.Stderr = &pushOut
	if err := runCmd(pushCmd); err != nil {
		// git reports rejections, auth failures and hook output on stderr; without
		// capturing it the caller only ever sees "exit status 1".
		detail := strings.TrimSpace(pushOut.String())
		item.Logs = append(item.Logs, fmt.Sprintf("󰅙 git push error: %v — %s", err, detail))
		if detail != "" {
			return fmt.Errorf("git push failed: %w: %s", err, detail)
		}
		return fmt.Errorf("git push failed: %w", err)
	}
	// Logged so an action stopped later, during the PR step, still shows the
	// push landed.
	item.Logs = append(item.Logs, fmt.Sprintf("󰄬 Pushed branch '%s' to origin.", branch))

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if item.ExistingPRURL == "" {
		prCmd := proc.Command(ctx, "gh", "pr", "create", "--fill", "--base", item.DefaultBranch, "--head", branch)
		prCmd.Dir = item.Path
		var prOut bytes.Buffer
		prCmd.Stdout = &prOut
		prCmd.Stderr = &prOut
		if err := runCmd(prCmd); err != nil {
			item.Logs = append(item.Logs, fmt.Sprintf("󰅙 gh pr create failed: %v — %s", err, strings.TrimSpace(prOut.String())))
			return fmt.Errorf("gh pr create failed: %w: %s", err, strings.TrimSpace(prOut.String()))
		}
		prURL := strings.TrimSpace(prOut.String())
		item.DraftPRURL = prURL
		item.ExistingPRURL = prURL
		item.Logs = append(item.Logs, fmt.Sprintf("󰄬 PR created: %s", prURL))
	} else {
		item.Logs = append(item.Logs, fmt.Sprintf("󰄬 Pushed commits to existing PR: %s", item.ExistingPRURL))
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	coCmd := proc.Command(ctx, "git", "-C", item.Path, "checkout", item.DefaultBranch)
	if err := runCmd(coCmd); err != nil {
		item.Logs = append(item.Logs, fmt.Sprintf("󰅙 Failed to switch back to default branch '%s': %v", item.DefaultBranch, err))
		return fmt.Errorf("failed to checkout '%s': %w", item.DefaultBranch, err)
	}
	item.CurrentBranch = item.DefaultBranch
	item.Status = StatusPRCreated
	item.StatusMsg = "PR Raised"
	item.Logs = append(item.Logs, fmt.Sprintf("󰄬 Switched back to default branch '%s'.", item.DefaultBranch))

	return nil
}

// CloneRepo clones a repository from GitHub organization into local path.
// It stops when ctx ends or after cloneTimeout. gh runs in its own process
// group, so a terminal Ctrl+C reaches it only through ctx.
func CloneRepo(parent context.Context, org, ghRepoName, targetPath string) error {
	if err := checkUnfinished(targetPath); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, cloneTimeout)
	defer cancel()
	cmd := proc.Command(ctx, "gh", "repo", "clone", fmt.Sprintf("%s/%s", org, ghRepoName), targetPath)
	out, err := combinedCmd(cmd)
	if detail := strings.TrimSpace(string(out)); err != nil && detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

// ValidateWorkspacePath rejects paths outside workspace, including existing symlinks.
func ValidateWorkspacePath(workspace, path string) error {
	root, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(target); resolveErr == nil {
		target = resolved
	} else if os.IsNotExist(resolveErr) {
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(target))
		if parentErr != nil {
			return fmt.Errorf("resolve target parent: %w", parentErr)
		}
		target = filepath.Join(parent, filepath.Base(target))
	} else {
		return fmt.Errorf("resolve target: %w", resolveErr)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("refusing path outside workspace: %s", path)
	}
	return nil
}

// ScanLocalDirectory returns names of all direct subdirectories in target path.
func ScanLocalDirectory(targetDir string) ([]string, error) {
	return scanLocalDirectory(context.Background(), targetDir)
}

func scanLocalDirectory(ctx context.Context, targetDir string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.Open(targetDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil {
			slog.Debug("close local directory scan", "path", targetDir, "error", closeErr)
		}
	}()

	var dirs []string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := dir.ReadDir(64)
		for _, entry := range entries {
			if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
				dirs = append(dirs, entry.Name())
			}
		}
		if errors.Is(err, io.EOF) {
			sort.Strings(dirs)
			return dirs, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

type directoryScan struct {
	done    chan struct{}
	entries []string
	err     error
	started time.Time
}

var directoryScans = struct {
	sync.Mutex
	active    map[string]*directoryScan
	abandoned map[string]int
}{active: make(map[string]*directoryScan), abandoned: make(map[string]int)}

// ErrDirectoryScanInProgress means an earlier filesystem scan is still
// blocked. Joining it would make an explicit retry wait for the same work.
var ErrDirectoryScanInProgress = errors.New("local directory scan already in progress")

// ErrDirectoryScanStuck means a filesystem scan exceeded the recovery window
// and was abandoned so a later refresh can start a new attempt.
var ErrDirectoryScanStuck = errors.New("local directory scan appears stuck")

// ErrDirectoryScanUnresponsive means repeated filesystem scans have wedged;
// no more are started for that path during this process.
var ErrDirectoryScanUnresponsive = errors.New("workspace directory is unresponsive")

const directoryScanStuckAfter = 5 * time.Minute
const maxAbandonedDirectoryScans = 2

// ResetLocalDirectoryScanFailures allows an explicit user retry after the
// abandoned-scan cap has stopped automatic retries. It does not disturb a scan
// that is still registered as active.
func ResetLocalDirectoryScanFailures(targetDir string) {
	directoryScans.Lock()
	defer directoryScans.Unlock()
	if directoryScans.active[targetDir] == nil {
		delete(directoryScans.abandoned, targetDir)
	}
}

func finishDirectoryScan(targetDir string, scan *directoryScan, entries []string, err error) {
	directoryScans.Lock()
	defer directoryScans.Unlock()
	scan.entries = entries
	scan.err = err
	if directoryScans.active[targetDir] == scan {
		delete(directoryScans.active, targetDir)
	}
	// A successful completion proves the path recovered, even if this was an
	// older scan that had already been abandoned in favour of a new attempt.
	if err == nil {
		delete(directoryScans.abandoned, targetDir)
	}
	close(scan.done)
}

func ScanLocalDirectoryContext(ctx context.Context, targetDir string) ([]string, error) {
	directoryScans.Lock()
	scan := directoryScans.active[targetDir]
	if scan == nil && directoryScans.abandoned[targetDir] >= maxAbandonedDirectoryScans {
		directoryScans.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrDirectoryScanUnresponsive, targetDir)
	}
	if scan != nil {
		stuck := time.Since(scan.started) >= directoryScanStuckAfter
		if stuck {
			delete(directoryScans.active, targetDir)
			directoryScans.abandoned[targetDir]++
		}
		abandoned := directoryScans.abandoned[targetDir]
		directoryScans.Unlock()
		if stuck {
			if abandoned >= maxAbandonedDirectoryScans {
				return nil, fmt.Errorf("%w after %d abandoned scans: %s", ErrDirectoryScanUnresponsive, abandoned, targetDir)
			}
			return nil, fmt.Errorf("%w: %s", ErrDirectoryScanStuck, targetDir)
		}
		return nil, fmt.Errorf("%w: %s", ErrDirectoryScanInProgress, targetDir)
	}
	scan = &directoryScan{done: make(chan struct{}), started: time.Now()}
	directoryScans.active[targetDir] = scan
	go func() {
		entries, err := scanLocalDirectory(ctx, targetDir)
		finishDirectoryScan(targetDir, scan, entries, err)
	}()
	directoryScans.Unlock()
	select {
	case <-ctx.Done():
		slog.Warn("local directory scan still in progress", "path", targetDir, "error", ctx.Err())
		return nil, ctx.Err()
	case <-scan.done:
		return scan.entries, scan.err
	}
}
