package tui

import (
	"context"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/seankoji-com/freshen/pkg/git"
	"github.com/seankoji-com/freshen/pkg/jobs"
)

type TabType int

const (
	TabLogs TabType = iota
	TabBranches
	TabIssues
	TabPRs
)

// --- Top-level screens ---
type FocusType int

const (
	FocusRepos FocusType = iota
	FocusRunners
	FocusJobs
	FocusOverview
	FocusConcerns
)

// --- Sync and Refresh Intervals ---
const (
	repoTickInterval       = 5 * time.Minute
	repoCountsStaleTTL     = 30 * time.Minute
	orgLocalRefreshTimeout = 2 * time.Minute
	orgRemoteRefreshBudget = 3*time.Minute + 15*time.Second
	orgRefreshStuckAfter   = orgRemoteRefreshBudget + orgLocalRefreshTimeout + 10*time.Second
	runnerJobTickInterval  = 10 * time.Second
	jobQueueTickInterval   = 20 * time.Second

	// pollBackoffCap bounds the exponential backoff applied to the runner and
	// job-queue polls after consecutive fetch failures, so a tripped API quota
	// isn't pinned at zero overnight by a fixed-interval poll.
	pollBackoffCap = 5 * time.Minute
)

// Fetch-source keys for the per-poller backoff counters. The runner poll and
// the job-queue poll fail independently, so each tracks its own streak — a
// healthy fetch on one must not reset the backoff the other has earned.
const (
	fetchSourceRunners  = "runners"
	fetchSourceJobQueue = "jobQueue"
)

// backoffInterval doubles base once per consecutive failure, capped at
// pollBackoffCap. With no failures recorded it returns base unchanged.
func backoffInterval(base time.Duration, consecutiveErrors int) time.Duration {
	d := base
	capInterval := max(base, pollBackoffCap)
	for i := 0; i < consecutiveErrors && d < capInterval; i++ {
		d *= 2
	}
	if d > capInterval {
		d = capInterval
	}
	return d
}

// --- Log highlighting patterns (styles live in theme.go) ---
var (
	reFail       = regexp.MustCompile(`^FAIL\b`)
	rePass       = regexp.MustCompile(`\bPASS\b`)
	reOK         = regexp.MustCompile(`^\s*ok\b`)
	reErrorStart = regexp.MustCompile(`(?i)^(error|failed|failure|conflict|panic)(?::|\s)`)
	reMakeError  = regexp.MustCompile(`(?i)\bmake(?:\[[0-9]+\])?:.*\bError [0-9]+\b`)
	reFailures   = regexp.MustCompile(`(?i)\b[1-9][0-9]* failures\b`)
	reSyncInfo   = regexp.MustCompile(`(?i)^(?:󰓦\s+)?Starting sync for \S+$|^(?:\s+)?Branch: \S+ \| Default: \S*(?: \| Unstaged: (?:true|false))?$|^ On default branch '[^']+' \(clean\)\. Running git pull --no-rebase origin \S+\.\.\.$|^ On default branch '[^']+' \(dirty\)\. Stashing local changes \(including untracked files\), pulling origin \S+, then restoring them\.\.\.$|^(?:Deleted local branch|Kept branch registered to a worktree|Kept branch with local-only commits): \S+$`)
	reErrorWord  = regexp.MustCompile(`(?i)(?:^|\s)(failed|failure)(?:[.,;:!]|\s|$)`)
	reTimestamp  = regexp.MustCompile(`\[\d{2}:\d{2}:\d{2}\]|\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	reCmd        = regexp.MustCompile(`\b(git pull|git push|git fetch|git rebase|git checkout|git stash|git add|gh pr create|gh pr list|gh repo list|go test|go build|shellcheck)\b`)
	reURL        = regexp.MustCompile(`https?://[^\s]+`)
	reQuoted     = regexp.MustCompile(`'[^']+'`)
)

// --- Messages for Bubble Tea Update Loop ---

// syncFinishedMsg reports that a sync stream has closed. bulk distinguishes the
// all-repositories sync, which drives the IsSyncing banner, from a single-repo
// re-sync that must not clear it.
type syncFinishedMsg struct{ bulk bool }

// repoSyncMsg carries one snapshot from a background sync, along with the stream
// it came from so the update loop can wait for the next one.
type repoSyncMsg struct {
	repo      *git.RepoItem
	snapshots <-chan *git.RepoItem
	bulk      bool
}

type repoTickMsg time.Time

type runnerJobTickMsg time.Time

type jobQueueTickMsg time.Time

func repoTickCmd() tea.Cmd {
	return tea.Every(repoTickInterval, func(t time.Time) tea.Msg {
		return repoTickMsg(t)
	})
}

// runnerJobTickCmd schedules the next runner poll after d, which callers widen
// via backoffInterval once fetches start failing.
func runnerJobTickCmd(d time.Duration) tea.Cmd {
	return tea.Every(d, func(t time.Time) tea.Msg {
		return runnerJobTickMsg(t)
	})
}

// jobQueueTickCmd drives the job-queue refresh on its own, slower cadence.
// GitHub has no org-wide workflow-runs endpoint, so each poll costs one API
// call per tracked repository; at 20s a ~20-repo org stays well inside the
// 5,000 requests/hour limit, while the runner panel keeps its 10s refresh.
// d is widened via backoffInterval once fetches start failing.
func jobQueueTickCmd(d time.Duration) tea.Cmd {
	return tea.Every(d, func(t time.Time) tea.Msg {
		return jobQueueTickMsg(t)
	})
}

type loadedRunnersMsg struct {
	docker, mac []string
	runners     []*jobs.RunnerItem
	err         error
}

type orgSyncedMsg struct {
	repos      []*git.RepoItem
	err        error
	countsErr  error
	localErr   error
	generation uint64
	// autoSync is true only for the initial load; periodic refreshes only
	// update displayed repo metadata and must not trigger a full
	// stash/pull/apply sync of every dirty repo.
	autoSync bool
}

type loadedIssuesMsg struct {
	repoName string
	issues   []git.IssueItem
	err      error
}

type loadedPRsMsg struct {
	repoName string
	prs      []git.PRItem
	err      error
}

// --- Bubble Tea Model ---

type Model struct {
	Detail             bool
	ShowHelp           bool
	Search             textinput.Model
	Filtering          bool
	ScreenCursor       [5]string
	JobCursor          string
	OpenRun            *jobs.RunItem
	OpenJobID          string
	ActionsFilter      int
	QueueView          bool
	HelpOffset         int
	MenuOpen           bool
	MenuIndex          int
	PendingAction      string
	ActionTarget       *git.RepoItem
	ActionURL          string
	BusyAction         string
	LastActionsRefresh time.Time
	queuePollInterval  time.Duration
	RunLoading         bool
	RepoDetailLoading  string            // repository path whose branch details are being read
	RepoDetailQueued   string            // repository path to read once RepoDetailLoading completes
	BranchDetailsRev   map[string]uint64 // per repository path, snapshots that replaced its branch details; a detail read started before the latest is discarded
	RepoStateRev       map[string]uint64 // per repository path, sync and action snapshots applied; an organization refresh started before the latest keeps that snapshot's state
	OrgRefreshRevs     map[string]uint64 // RepoStateRev when the running organization refresh started
	LogLoading         string            // job ID whose log request is in flight
	LogLoadingSince    time.Time
	LogSeq             uint64            // identity of the newest log request; older responses are discarded
	EmptyLogs          map[string]bool   // job IDs whose last log fetch succeeded with no lines
	LogErrors          map[string]string // job IDs whose last log fetch failed, with the reason
	cancelLogFetch     context.CancelFunc

	TargetDir              string
	TargetOrg              string
	Concurrency            int
	Repos                  []*git.RepoItem
	RemovedRepoPaths       map[string]uint64
	Runners                []*jobs.RunnerItem
	JobQueue               []*jobs.JobItem
	SelectedIndex          int
	SelectedRunnerIndex    int
	SelectedTagIndex       int
	ActiveFocus            FocusType
	ActiveTab              TabType
	IsSyncing              bool
	IsOrgSyncing           bool
	OrgSyncStartedAt       time.Time
	OrgRefreshGeneration   uint64
	NotifyOrgCountsError   bool
	PendingOrgRefresh      bool
	OrgRefreshFailed       bool
	LastOrgRefresh         time.Time
	IsJobQueueLoading      bool
	IsRunnersLoading       bool
	TotalCount             int
	ToastMsg               string
	ToastPriority          int // higher priority overrides lower; 0 = none, 1 = info, 2 = error
	ToastAt                time.Time
	ToastSeq               uint64
	LastRunnersRefresh     time.Time // last successful runner fetch
	LastRunnersAttempt     time.Time // last runner fetch started, successful or not
	ConsecutiveErrors      map[string]int
	RunnerFetchFailed      bool
	RunnerPermissionDenied bool
	JobQueueFetchFailed    bool
	RepoCountsFetchFailed  bool
	LocalScanFailed        bool
	LocalScanInProgress    bool
	LocalScanStuck         bool
	LocalScanUnresponsive  bool
	ActionsCoverage        string
	// JobDurationHistory retains historical timing samples, never used as completion progress.
	JobDurationHistory map[string][]time.Duration

	Spinner                   spinner.Model
	dockerTargets, macTargets []string
	pulse                     int
	reduceMotion              bool
	ProgressBar               progress.Model
	Viewport                  viewport.Model
	Width                     int
	Height                    int

	// ctx is cancelled on quit (via key or OS signal) to abort in-flight git
	// operations instead of letting them keep running after the UI exits.
	// bgWG tracks those operations so the caller can wait for them to
	// actually stop before the process exits.
	ctx    context.Context
	cancel context.CancelFunc
	bgWG   *sync.WaitGroup
}

// NewModel constructs the TUI model. ctx should be cancelled by the caller
// (e.g. on quit or an OS signal) to abort in-flight background git
// operations; bgWG tracks those operations for a bounded shutdown wait.
func NewModel(targetDir, targetOrg string, concurrency int, ctx context.Context, cancel context.CancelFunc, bgWG *sync.WaitGroup) Model {
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = th.fg(th.secondary)

	vp := viewport.New(60, 15)
	vp.KeyMap = viewport.KeyMap{} // Screen navigation and detail scrolling have one owner.
	search := textinput.New()
	search.Prompt = "/ "
	search.Placeholder = "Filter by name, repository, branch or status"
	search.CharLimit = 100
	search.PromptStyle = th.fg(th.secondary)
	search.TextStyle = th.body
	search.PlaceholderStyle = th.dim

	return Model{
		TargetDir:            targetDir,
		Search:               search,
		TargetOrg:            targetOrg,
		Concurrency:          concurrency,
		Repos:                make([]*git.RepoItem, 0),
		RemovedRepoPaths:     make(map[string]uint64),
		BranchDetailsRev:     make(map[string]uint64),
		Runners:              make([]*jobs.RunnerItem, 0),
		JobQueue:             make([]*jobs.JobItem, 0),
		SelectedIndex:        0,
		SelectedRunnerIndex:  0,
		ActiveFocus:          FocusOverview,
		ActiveTab:            TabLogs,
		IsOrgSyncing:         true,
		OrgSyncStartedAt:     time.Now(),
		OrgRefreshGeneration: 1,
		// Runners and the job queue are only fetched when a GitHub owner is
		// configured (see Init) — without one, these flags would never be
		// cleared and their panels would show "Fetching..." forever.
		IsJobQueueLoading: targetOrg != "",
		IsRunnersLoading:  targetOrg != "",
		Spinner:           s,
		reduceMotion:      os.Getenv("FRESHEN_REDUCE_MOTION") != "",
		ProgressBar:       th.newProgress(),
		Viewport:          vp,
		ctx:               ctx,
		cancel:            cancel,
		bgWG:              bgWG,
	}
}

func (m Model) Init() tea.Cmd {
	previous := cloneRepoItems(m.Repos)
	if m.TargetOrg == "" {
		return tea.Batch(m.Spinner.Tick, m.loadOrgReposCmd(false, m.OrgRefreshGeneration, previous), repoTickCmd())
	}
	return tea.Batch(
		m.Spinner.Tick,
		m.loadOrgReposCmd(false, m.OrgRefreshGeneration, previous),
		m.loadRunnersCmd(),
		m.loadJobQueueCmd(),
		repoTickCmd(),
		runnerJobTickCmd(runnerJobTickInterval),
		jobQueueTickCmd(jobQueueTickInterval),
	)
}
