package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seankoji-com/freshen/pkg/proc"
)

type RunnerStatus string

const (
	RunnerIdle        RunnerStatus = "IDLE"
	RunnerRunning     RunnerStatus = "RUNNING"
	RunnerOffline     RunnerStatus = "OFFLINE"
	RunnerMaintenance RunnerStatus = "MAINTENANCE"
	RunnerUnknown     RunnerStatus = "UNKNOWN"
)

type JobStatus string

const (
	JobQueued    JobStatus = "QUEUED"
	JobRunning   JobStatus = "RUNNING"
	JobPassed    JobStatus = "PASSED"
	JobFailed    JobStatus = "FAILED"
	JobCancelled JobStatus = "CANCELLED"
	JobSkipped   JobStatus = "SKIPPED"
	JobWaiting   JobStatus = "WAITING"
	JobUnknown   JobStatus = "UNKNOWN"
)

type RunnerItem struct {
	ID            string
	Name          string
	Platform      string
	Status        RunnerStatus
	CurrentJobID  string
	CurrentJob    string
	Tags          []string
	OutputLogs    []string
	LastHeartbeat time.Time
	StepCount     int
}

// RunItem describes a workflow invocation. Its result is independent of its jobs.
type RunItem struct {
	ID          int64
	Number      int
	Attempt     int
	Workflow    string
	Title       string
	Repo        string
	Branch      string
	Event       string
	Status      JobStatus
	CreatedAt   time.Time
	StartedAt   time.Time
	CompletedAt time.Time
	JobsKnown   bool
	JobsStale   bool
	JobsError   string
}

type JobItem struct {
	Run         *RunItem
	Steps       []GHJobStep
	Labels      []string
	CreatedAt   time.Time
	CompletedAt time.Time
	ID          string
	Name        string
	Repo        string
	Branch      string
	Event       string
	PRNumber    int
	PRTitle     string
	PRURL       string
	Status      JobStatus
	RunnerID    string
	RunnerName  string
	QueuedAt    string
	Duration    string
	Logs        []string
	Seconds     int
	StartedAt   time.Time
	RunID       int64 // GitHub workflow run ID
	GHJobID     int64 // GitHub job ID within the run (populated lazily)
	IsRunHeader bool  // True when this JobItem is a run-level header, not a specific job
	// WorkflowName is the GitHub Actions workflow's own name (e.g. "CI"),
	// distinct from Name (which is "repo / job name" for display). It's the
	// key historical duration estimates are grouped by, since a job's own
	// Name has no reliable run-identity segment to key off (see
	// buildJobItemFromJob: Name never embeds the workflow name).
	WorkflowName string
}

// SanitizeTerminal strips control characters from GitHub-sourced free text (titles,
// branch names, job/run/runner names) before it reaches terminal rendering. This
// prevents ANSI/OSC escape injection when such text is interpolated into raw escape
// sequences (e.g. OSC 8 hyperlinks) or otherwise written to the terminal. Tabs
// become spaces; other C0 controls, DEL, and C1 controls are removed. Other Unicode
// characters pass through unchanged.
func SanitizeTerminal(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' {
			b.WriteString("    ")
			continue
		}
		if r < 0x20 || (r >= 0x7F && r <= 0x9F) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseNumericID extracts the integer portion of a job ID string (e.g. "#123" -> 123).
// Returns 0 if parsing fails, so the sort remains stable (string fallback).
func parseNumericID(id string) int {
	s := strings.TrimPrefix(id, "#")
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return 0
}

// --- GitHub API response types ---

type GHRunnerLabel struct {
	Name string `json:"name"`
}

type GHRunnerInfo struct {
	ID     int             `json:"id"`
	Name   string          `json:"name"`
	OS     string          `json:"os"`
	Status string          `json:"status"`
	Busy   bool            `json:"busy"`
	Labels []GHRunnerLabel `json:"labels"`
}

type GHRunnersResponse struct {
	TotalCount int            `json:"total_count"`
	Runners    []GHRunnerInfo `json:"runners"`
}

type GHPullRequestInfo struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"html_url"`
}

type GHWorkflowRun struct {
	ID           int64               `json:"id"`
	RunNumber    int                 `json:"run_number"`
	RunAttempt   int                 `json:"run_attempt"`
	Conclusion   string              `json:"conclusion"`
	Name         string              `json:"name"`
	DisplayTitle string              `json:"display_title"`
	Status       string              `json:"status"`
	Event        string              `json:"event"`
	HeadBranch   string              `json:"head_branch"`
	CreatedAt    string              `json:"created_at"`
	UpdatedAt    string              `json:"updated_at"`
	RunStartedAt string              `json:"run_started_at"`
	CompletedAt  string              `json:"completed_at"`
	RunnerName   string              `json:"runner_name"`
	RunnerID     int                 `json:"runner_id"`
	PullRequests []GHPullRequestInfo `json:"pull_requests"`
	Repository   struct {
		Name string `json:"name"`
	} `json:"repository"`
}

type GHWorkflowRunsResponse struct {
	TotalCount   int             `json:"total_count"`
	WorkflowRuns []GHWorkflowRun `json:"workflow_runs"`
}

type GHJobStep struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Number     int    `json:"number"`
}

type GHJobInfo struct {
	ID          int64       `json:"id"`
	Name        string      `json:"name"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion"`
	StartedAt   string      `json:"started_at"`
	CreatedAt   string      `json:"created_at"`
	CompletedAt string      `json:"completed_at"`
	Labels      []string    `json:"labels"`
	RunnerName  string      `json:"runner_name"`
	RunnerID    int64       `json:"runner_id"`
	Steps       []GHJobStep `json:"steps"`
}

type GHJobsResponse struct {
	TotalCount int         `json:"total_count"`
	Jobs       []GHJobInfo `json:"jobs"`
}

// ghCommandTimeout is the maximum duration for any gh CLI invocation.
const ghCommandTimeout = 30 * time.Second

// API pagination page sizes
const (
	runnersPageSize = 100
	jobsPageSize    = 50
)

// runGH is the indirection point for every gh invocation, so tests can supply
// canned API responses instead of shelling out. Cancelling ctx kills the gh
// process, so a caller's deadline bounds a multi-call operation as a whole.
var runGH = runGHCommand

// runGHCommand runs gh with the given args, capturing both stdout and stderr.
// Returns the stdout bytes. On failure, the error includes stderr content.
// It is a package variable (rather than a plain func) so tests can substitute
// a fake implementation instead of shelling out to the real gh CLI.
var runGHCommand = defaultRunGHCommand

func defaultRunGHCommand(parent context.Context, args ...string) ([]byte, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, ghCommandTimeout)
	defer cancel()

	cmd := proc.Command(ctx, "gh", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := proc.Run(cmd)
	if parentErr := parent.Err(); parentErr != nil {
		return nil, parentErr
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("gh api call timed out after %s: args=%v", ghCommandTimeout, args)
	}
	if err != nil {
		return nil, classifyGHError(stderr.String(), err)
	}
	return stdout.Bytes(), nil
}

// classifyGHError converts a failed gh invocation's stderr and exec error into
// the error returned to callers: rate-limit responses are normalized to a
// stable message, and multiline stderr is trimmed to its first line so UI
// toasts don't get flooded with dumps.
func classifyGHError(stderrOut string, execErr error) error {
	errStr := strings.TrimSpace(stderrOut)
	if strings.Contains(errStr, "API rate limit exceeded") {
		return fmt.Errorf("GitHub API rate limit exceeded")
	}
	if firstLine, _, ok := strings.Cut(errStr, "\n"); ok && firstLine != "" {
		errStr = firstLine
	}
	if errStr != "" {
		return fmt.Errorf("gh api: %s", errStr)
	}
	return fmt.Errorf("gh api: %w", execErr)
}

// FormatDuration renders a time.Duration in the same style as a job's own
// Duration field (e.g. "5m40s"), for displaying historical estimates
// computed outside this package.
func FormatDuration(d time.Duration) string {
	return formatDuration(int(d.Seconds()))
}

// formatDuration returns a human-readable duration string from seconds.
func formatDuration(secs int) string {
	if secs <= 0 {
		return "-"
	}
	if secs >= 60 {
		return fmt.Sprintf("%dm %ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%ds", secs)
}

// formatQueuedAgo returns a relative-time string from a timestamp.
func formatQueuedAgo(timestamp string) string {
	if timestamp == "" {
		return "-"
	}
	t, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return "-"
	}
	ago := int(time.Since(t).Seconds())
	if ago >= 3600 {
		return fmt.Sprintf("%dh %dm ago", ago/3600, (ago%3600)/60)
	}
	if ago >= 60 {
		return fmt.Sprintf("%dm ago", ago/60)
	}
	if ago > 0 {
		return fmt.Sprintf("%ds ago", ago)
	}
	return "just now"
}

// extractPRInfo extracts PR number, title, and URL from a workflow run.
func extractPRInfo(run GHWorkflowRun, org, repo string) (prNum int, prTitle string, prURL string) {
	if len(run.PullRequests) > 0 {
		prNum = run.PullRequests[0].Number
		prTitle = SanitizeTerminal(run.PullRequests[0].Title)
		prURL = run.PullRequests[0].URL
		if prURL == "" && prNum != 0 {
			prURL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", org, repo, prNum)
		}
	}
	if prTitle == "" && run.DisplayTitle != "" {
		prTitle = SanitizeTerminal(run.DisplayTitle)
	}
	return
}

// buildJobItemFromJob creates a JobItem from a GHJobInfo (standard jobs path).
func buildJobItemFromJob(j GHJobInfo, run GHWorkflowRun, repo string) *JobItem {
	js := jobStatusFromGH(j.Status, j.Conclusion)

	displayName := fmt.Sprintf("%s / %s", repo, SanitizeTerminal(j.Name))

	duration, startedAt, secs := parseDuration(j.StartedAt)
	queuedAgo := formatQueuedAgo(j.CreatedAt)
	completedAt, _ := time.Parse(time.RFC3339, j.CompletedAt)
	createdAt, _ := time.Parse(time.RFC3339, j.CreatedAt)
	if !completedAt.IsZero() && !startedAt.IsZero() {
		secs = max(0, int(completedAt.Sub(startedAt).Seconds()))
		duration = formatDuration(secs)
	}
	for i := range j.Steps {
		j.Steps[i].Name = SanitizeTerminal(j.Steps[i].Name)
	}
	for i := range j.Labels {
		j.Labels[i] = SanitizeTerminal(j.Labels[i])
	}

	jobItem := &JobItem{
		ID:  fmt.Sprintf("#%d", j.ID),
		Run: runItem(run, repo), Steps: j.Steps, Labels: j.Labels, CreatedAt: createdAt, CompletedAt: completedAt,
		Name:         displayName,
		Repo:         repo,
		Branch:       SanitizeTerminal(run.HeadBranch),
		Event:        run.Event,
		Status:       js,
		RunnerName:   SanitizeTerminal(j.RunnerName),
		QueuedAt:     queuedAgo,
		Duration:     duration,
		Seconds:      secs,
		StartedAt:    startedAt,
		RunID:        run.ID,
		GHJobID:      j.ID,
		WorkflowName: SanitizeTerminal(run.Name),
	}
	if j.RunnerID != 0 {
		jobItem.RunnerID = fmt.Sprintf("runner-%d", j.RunnerID)
	}
	return jobItem
}

// buildJobItemFromRun creates a JobItem from a workflow run (fallback when no jobs available).
func buildJobItemFromRun(run GHWorkflowRun, repo string) *JobItem {
	js := jobStatusFromGH(run.Status, run.Conclusion)

	name := run.DisplayTitle
	if name == "" {
		name = run.Name
	}
	displayName := fmt.Sprintf("%s / %s", repo, SanitizeTerminal(name))

	duration, startedAt, secs := parseDuration(run.RunStartedAt)
	queuedAgo := formatQueuedAgo(run.CreatedAt)

	job := &JobItem{
		ID:  fmt.Sprintf("run:%d", run.ID),
		Run: runItem(run, repo), IsRunHeader: true,
		Name:         displayName,
		Repo:         repo,
		Branch:       SanitizeTerminal(run.HeadBranch),
		Event:        run.Event,
		Status:       js,
		RunnerName:   SanitizeTerminal(run.RunnerName),
		QueuedAt:     queuedAgo,
		Duration:     duration,
		Seconds:      secs,
		StartedAt:    startedAt,
		RunID:        run.ID,
		WorkflowName: SanitizeTerminal(run.Name),
	}
	if run.RunnerID != 0 {
		job.RunnerID = fmt.Sprintf("runner-%d", run.RunnerID)
	}
	return job
}

// parseDuration parses an RFC 3339 timestamp and returns a formatted duration string,
// the parsed time.Time for further use, and elapsed seconds.
func parseDuration(timestamp string) (string, time.Time, int) {
	if timestamp == "" {
		return "-", time.Time{}, 0
	}
	t, err := time.Parse(time.RFC3339, timestamp)
	if err != nil || t.IsZero() {
		return "-", time.Time{}, 0
	}
	secs := max(0, int(time.Since(t).Seconds()))
	return formatDuration(secs), t, secs
}

// jobStatusFromGH maps GitHub API status/conclusion to our JobStatus.
func jobStatusFromGH(status, conclusion string) JobStatus {
	switch conclusion {
	case "success":
		return JobPassed
	case "failure", "timed_out", "startup_failure", "stale":
		return JobFailed
	case "cancelled":
		return JobCancelled
	case "skipped", "neutral":
		return JobSkipped
	case "action_required":
		return JobWaiting
	}
	switch status {
	case "in_progress":
		return JobRunning
	case "queued", "requested":
		return JobQueued
	case "waiting", "pending", "action_required":
		return JobWaiting
	default:
		return JobUnknown
	}
}

func runItem(run GHWorkflowRun, repo string) *RunItem {
	created, _ := time.Parse(time.RFC3339, run.CreatedAt)
	started, _ := time.Parse(time.RFC3339, run.RunStartedAt)
	completed, _ := time.Parse(time.RFC3339, run.CompletedAt)
	return &RunItem{ID: run.ID, Number: run.RunNumber, Attempt: run.RunAttempt,
		Workflow: SanitizeTerminal(run.Name), Title: SanitizeTerminal(run.DisplayTitle), Repo: repo,
		Branch: SanitizeTerminal(run.HeadBranch), Event: SanitizeTerminal(run.Event),
		Status: jobStatusFromGH(run.Status, run.Conclusion), CreatedAt: created, StartedAt: started, CompletedAt: completed}
}

// FetchRunJobs retrieves every job in the latest attempt, including terminal results.
func FetchRunJobs(org, repo string, runID int64) ([]GHJobInfo, error) {
	return fetchRunJobs(context.Background(), org, repo, runID)
}

func fetchRunJobs(ctx context.Context, org, repo string, runID int64) ([]GHJobInfo, error) {
	var result []GHJobInfo
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		endpoint := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?filter=latest&per_page=%d", org, repo, runID, jobsPageSize)
		if page > 1 {
			endpoint += fmt.Sprintf("&page=%d", page)
		}
		out, err := runGH(ctx, "api", endpoint)
		if err != nil {
			return nil, err
		}
		var response GHJobsResponse
		if err := json.Unmarshal(out, &response); err != nil {
			return nil, err
		}
		result = append(result, response.Jobs...)
		if len(response.Jobs) < jobsPageSize || len(result) >= response.TotalCount {
			return result, nil
		}
	}
}

// JobsForRun converts API jobs without guessing run identity from display names.
func JobsForRun(run *RunItem, infos []GHJobInfo) []*JobItem {
	result := make([]*JobItem, 0, len(infos))
	for _, info := range infos {
		item := buildJobItemFromJob(info, GHWorkflowRun{ID: run.ID, Name: run.Workflow, HeadBranch: run.Branch, Event: run.Event}, run.Repo)
		item.Run = run
		result = append(result, item)
	}
	return result
}

// FetchOrgRunners queries GitHub API for all registered organization runners.
func FetchOrgRunners(org string) ([]*RunnerItem, error) {
	out, err := runGH(context.Background(), "api", fmt.Sprintf("/orgs/%s/actions/runners?per_page=%d", org, runnersPageSize))
	if err != nil {
		return nil, err
	}

	var resp GHRunnersResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse runners JSON: %w", err)
	}
	if len(resp.Runners) == runnersPageSize {
		slog.Warn("runners result may be truncated at page size", "org", org, "pageSize", runnersPageSize)
	}

	var parsed []*RunnerItem
	for _, r := range resp.Runners {
		st := RunnerIdle
		if r.Status == "offline" {
			st = RunnerOffline
		} else if r.Busy {
			st = RunnerRunning
		}

		var tags []string
		platform := r.OS
		for _, lbl := range r.Labels {
			tags = append(tags, SanitizeTerminal(lbl.Name))
			if lbl.Name == "ARM64" || lbl.Name == "X64" || lbl.Name == "x86_64" {
				platform = fmt.Sprintf("%s/%s", r.OS, lbl.Name)
			}
		}

		item := &RunnerItem{
			ID:            fmt.Sprintf("runner-%d", r.ID),
			Name:          SanitizeTerminal(r.Name),
			Platform:      SanitizeTerminal(platform),
			Status:        st,
			CurrentJobID:  "-",
			CurrentJob:    "-",
			Tags:          tags,
			LastHeartbeat: time.Now(),
		}
		parsed = append(parsed, item)
	}

	return parsed, nil
}

// MergeRunners preserves existing log history and cross-references active running jobs in queue.
func MergeRunners(newRunners []*RunnerItem, existing []*RunnerItem, jobQueue []*JobItem) []*RunnerItem {
	existingLogs := make(map[string][]string)
	existingSteps := make(map[string]int)
	for _, r := range existing {
		if len(r.OutputLogs) > 0 {
			existingLogs[r.Name] = r.OutputLogs
			existingSteps[r.Name] = r.StepCount
		}
	}

	// Map active running jobs to runners by runner name
	activeJobMap := make(map[string]*JobItem)
	for _, j := range jobQueue {
		if j.Status == JobRunning && j.RunnerName != "" {
			activeJobMap[j.RunnerName] = j
		}
	}

	for _, r := range newRunners {
		if logs, found := existingLogs[r.Name]; found {
			r.OutputLogs = logs
			r.StepCount = existingSteps[r.Name]
		} else {
			r.OutputLogs = []string{
				fmt.Sprintf("[%s] Runner online: %s (%s)", time.Now().Format("15:04:05"), r.Name, r.Platform),
				fmt.Sprintf("[%s] Labels: %s", time.Now().Format("15:04:05"), strings.Join(r.Tags, ", ")),
			}
		}

		// Cross-reference job queue to set current job on runner
		if job, active := activeJobMap[r.Name]; active {
			r.Status = RunnerRunning
			r.CurrentJobID = job.ID
			r.CurrentJob = job.Name
		}
	}

	return newRunners
}

// jobQueueConcurrency bounds how many repositories are polled in parallel.
const jobQueueConcurrency = 6

// jobQueueRunsPerRepo is how many recent runs are inspected per repository.
// Runs come back newest-first and active ones are always the newest, so this
// window comfortably covers anything still queued or in progress.
const jobQueueRunsPerRepo = 30

// activeRunStatuses are the workflow-run statuses that belong in the queue view.
var activeRunStatuses = map[string]bool{
	"queued":          true,
	"in_progress":     true,
	"waiting":         true,
	"pending":         true,
	"requested":       true,
	"action_required": true,
}

// repoQueueResult is one repository's contribution to the org job queue.
type repoQueueResult struct {
	jobs    []*JobItem
	history map[string][]time.Duration
	err     error
}

// FetchOrgJobQueue polls GitHub for active workflow runs across the tracked repositories.
//
// GitHub exposes no org-wide "list workflow runs" endpoint (/orgs/{org}/actions/runs
// is a 404), so each repository is polled individually. Repos are fetched
// concurrently, and a single unfiltered request per repo covers every active status
// at once rather than one request per (repo, status) pair.
//
// A repository that fails on its own is logged and skipped; an error is only
// returned when the whole sweep fails or GitHub reports a rate limit, so one
// renamed or inaccessible repo cannot blank out the queue.
//
// The second return value is completed-run durations observed on this same
// fetch, keyed by workflow name (JobItem.WorkflowName) — a byproduct of the
// unfiltered runs listing every repo already pages through, so estimating a
// running job's total time needs no extra API calls. Callers accumulate
// these across polls (each fetch only has a handful of samples per key).
// QueueFetchError distinguishes incomplete coverage from a failed sweep.
// Partial data should remain visible without backing off healthy repositories.
type QueueFetchError struct {
	Partial       bool
	Failed, Total int
	Cause         error
}

func (e *QueueFetchError) Error() string { return e.Cause.Error() }
func (e *QueueFetchError) Unwrap() error { return e.Cause }

func FetchOrgJobQueue(org string, repos []string, refreshRunIDs ...int64) ([]*JobItem, map[string][]time.Duration, error) {
	if len(repos) == 0 {
		return nil, nil, nil
	}

	refresh := make(map[int64]bool, len(refreshRunIDs))
	for _, id := range refreshRunIDs {
		refresh[id] = true
	}
	results := make([]repoQueueResult, len(repos))
	sem := make(chan struct{}, jobQueueConcurrency)
	var wg sync.WaitGroup

	for i, repo := range repos {
		wg.Add(1)
		go func(idx int, repoName string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			repoJobs, history, err := fetchRepoJobQueue(org, repoName, refresh)
			results[idx] = repoQueueResult{jobs: repoJobs, history: history, err: err}
		}(i, repo)
	}
	wg.Wait()

	// Merge in the caller's repo order so the queue stays deterministic across polls.
	var allJobs []*JobItem
	seenJobIDs := make(map[string]bool)
	history := make(map[string][]time.Duration)
	var failures []error
	failedRepos := 0
	rateLimited := false

	for i, res := range results {
		if res.err != nil {
			slog.Warn("workflow runs fetch failed for repo", "org", org, "repo", repos[i], "error", res.err)
			failures = append(failures, res.err)
			if len(res.jobs) == 0 {
				failedRepos++
			}
			if strings.Contains(res.err.Error(), "rate limit") {
				rateLimited = true
			}
		}
		for _, j := range res.jobs {
			if seenJobIDs[j.ID] {
				continue
			}
			seenJobIDs[j.ID] = true
			allJobs = append(allJobs, j)
		}
		for name, samples := range res.history {
			history[name] = append(history[name], samples...)
		}
	}

	sorted := FilterAndSortJobQueue(allJobs)
	if rateLimited {
		return sorted, history, fmt.Errorf("GitHub API rate limit exceeded")
	}
	if len(failures) > 0 {
		return sorted, history, &QueueFetchError{Partial: len(allJobs) > 0, Failed: failedRepos, Total: len(repos), Cause: fmt.Errorf("actions incomplete: %d of %d repositories had fetch errors (%v)", len(failures), len(repos), failures[0])}
	}
	return sorted, history, nil
}

// fetchRepoJobQueue returns the active job items for a single repository,
// plus completed-run durations observed on the same unfiltered runs page —
// see FetchOrgJobQueue for how that history is used.
func fetchRepoJobQueue(org, repo string, refresh map[int64]bool) ([]*JobItem, map[string][]time.Duration, error) {
	out, err := runGH(context.Background(),
		"api",
		fmt.Sprintf("/repos/%s/%s/actions/runs?per_page=%d", org, repo, jobQueueRunsPerRepo),
	)
	if err != nil {
		return nil, nil, err
	}

	var resp GHWorkflowRunsResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, nil, fmt.Errorf("failed to parse workflow runs JSON: %w", err)
	}

	var coverageErr error
	// A full recent page can hide old queued runs. Fetch active states separately.
	if len(resp.WorkflowRuns) >= jobQueueRunsPerRepo {
	activeStates:
		for _, status := range []string{"queued", "in_progress", "waiting", "pending", "requested"} {
			for page := 1; ; page++ {
				out, err := runGH(context.Background(), "api", fmt.Sprintf("/repos/%s/%s/actions/runs?status=%s&per_page=100&page=%d", org, repo, status, page))
				if err != nil {
					coverageErr = err
					break activeStates
				}
				var active GHWorkflowRunsResponse
				if err := json.Unmarshal(out, &active); err != nil {
					coverageErr = err
					break activeStates
				}
				resp.WorkflowRuns = append(resp.WorkflowRuns, active.WorkflowRuns...)
				if len(active.WorkflowRuns) < 100 || page*100 >= active.TotalCount {
					break
				}
			}
		}
	}
	var repoJobs []*JobItem
	seenRunIDs := make(map[int64]bool)
	history := make(map[string][]time.Duration)
	for _, run := range resp.WorkflowRuns {
		if seenRunIDs[run.ID] {
			continue
		}
		seenRunIDs[run.ID] = true
		header := buildJobItemFromRun(run, repo)
		header.PRNumber, header.PRTitle, header.PRURL = extractPRInfo(run, org, repo)
		repoJobs = append(repoJobs, header)
		if !activeRunStatuses[run.Status] {
			if d, ok := runDuration(run); ok {
				history[run.Name] = append(history[run.Name], d)
			}
			if !refresh[run.ID] {
				continue
			}
		}
		infos, err := FetchRunJobs(org, repo, run.ID)
		if err != nil {
			header.Run.JobsError = SanitizeTerminal(err.Error())
			continue
		}
		header.Run.JobsKnown = true
		for _, item := range JobsForRun(header.Run, infos) {
			item.PRNumber, item.PRTitle, item.PRURL = header.PRNumber, header.PRTitle, header.PRURL
			repoJobs = append(repoJobs, item)
		}
	}

	return repoJobs, history, coverageErr
}

// runDuration returns a completed run's wall-clock duration, or false if
// either timestamp is missing/unparseable (e.g. an older run predating a
// field, or a run that never actually started).
func runDuration(run GHWorkflowRun) (time.Duration, bool) {
	if run.RunStartedAt == "" || run.CompletedAt == "" {
		return 0, false
	}
	start, err := time.Parse(time.RFC3339, run.RunStartedAt)
	if err != nil {
		return 0, false
	}
	end, err := time.Parse(time.RFC3339, run.CompletedAt)
	if err != nil {
		return 0, false
	}
	d := end.Sub(start)
	if d <= 0 {
		return 0, false
	}
	return d, true
}

// FetchJobLogs fetches the step log output for a specific running workflow job.
//
// When the caller already knows the job's ID (every job opened from a listed
// run does), the log is requested directly: one API call per refresh instead of
// listing the run's jobs first. The jobs list is fetched only to resolve a job
// by name or to build the step-status fallback when GitHub withholds the log,
// and an explicit ID never falls back to a different job.
func FetchJobLogs(org, repo string, runID, targetGHJobID int64, targetJobName string, maxLines int) ([]string, int64, error) {
	return FetchJobLogsContext(context.Background(), org, repo, runID, targetGHJobID, targetJobName, maxLines)
}

// FetchJobLogsContext is FetchJobLogs bounded by ctx. The download and every
// jobs-list page share ctx, so its deadline caps the whole request rather than
// each gh call, and cancelling it stops the request before its next call.
func FetchJobLogsContext(ctx context.Context, org, repo string, runID, targetGHJobID int64, targetJobName string, maxLines int) ([]string, int64, error) {
	if targetGHJobID != 0 {
		if logOut, err := runGH(ctx, "api", fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", org, repo, targetGHJobID)); err == nil {
			return logTail(logOut, maxLines), targetGHJobID, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	infos, err := fetchRunJobs(ctx, org, repo, runID)
	if err != nil {
		return nil, 0, fmt.Errorf("jobs list: %w", err)
	}
	jobsResp := GHJobsResponse{Jobs: infos}

	var jobID int64
	var steps []GHJobStep

	// 1. Try matching targetGHJobID directly
	if targetGHJobID != 0 {
		for _, j := range jobsResp.Jobs {
			if j.ID == targetGHJobID {
				jobID = j.ID
				steps = j.Steps
				break
			}
		}
	}

	if targetGHJobID != 0 && jobID == 0 {
		return nil, 0, fmt.Errorf("job %d is not in the latest attempt of run %d", targetGHJobID, runID)
	}

	// 2. Try matching targetJobName -- exact match first, then substring fallback
	if jobID == 0 && targetJobName != "" {
		for _, j := range jobsResp.Jobs {
			if j.Name == targetJobName {
				jobID = j.ID
				steps = j.Steps
				break
			}
		}
		// substring fallback only if exact match not found
		if jobID == 0 {
			for _, j := range jobsResp.Jobs {
				if strings.Contains(targetJobName, j.Name) || strings.Contains(j.Name, targetJobName) {
					jobID = j.ID
					steps = j.Steps
					break
				}
			}
		}
	}

	// 3. Fallback to first in_progress job
	if jobID == 0 {
		for _, j := range jobsResp.Jobs {
			if j.Status == "in_progress" {
				jobID = j.ID
				steps = j.Steps
				break
			}
		}
	}

	// 4. Fallback to first job in response
	if jobID == 0 && len(jobsResp.Jobs) > 0 {
		jobID = jobsResp.Jobs[0].ID
		steps = jobsResp.Jobs[0].Steps
	}

	if jobID == 0 {
		return nil, 0, fmt.Errorf("no job found for run %d", runID)
	}

	// Step 2: fetch raw log text, unless the direct request above already failed.
	var logOut []byte
	if targetGHJobID == 0 {
		logOut, err = runGH(ctx, "api", fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", org, repo, jobID))
	} else {
		err = fmt.Errorf("log download unavailable")
	}
	if err != nil {
		// Fall back to step names if logs unavailable
		lines := []string{"Log download unavailable; showing GitHub step status."}
		for _, s := range steps {
			glyph := "○"
			if s.Status == "in_progress" {
				glyph = "▶"
			} else if s.Conclusion == "success" {
				glyph = "✓"
			} else if s.Conclusion == "failure" {
				glyph = "✗"
			} else if s.Conclusion == "skipped" {
				glyph = "⊘"
			}
			lines = append(lines, fmt.Sprintf("  %s  Step %d: %s", glyph, s.Number, SanitizeTerminal(s.Name)))
		}
		return lines, jobID, nil
	}

	return logTail(logOut, maxLines), jobID, nil
}

// logTail returns the last maxLines non-empty lines of a raw log, sanitised
// for terminal display.
func logTail(raw []byte, maxLines int) []string {
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line != "" {
			lines = append(lines, SanitizeTerminal(line))
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}

// jobSortKey returns a stable sort key: running first, then by numeric ID.
func jobSortKey(j *JobItem) (isRunning int, numericID int, stringID string) {
	if j.Status == JobRunning {
		isRunning = 0
	} else {
		isRunning = 1
	}
	return isRunning, parseNumericID(j.ID), j.ID
}

// FilterAndSortJobQueue preserves terminal results and sorts running jobs first.
func FilterAndSortJobQueue(queue []*JobItem) []*JobItem {
	filtered := append([]*JobItem(nil), queue...)

	sort.SliceStable(filtered, func(i, j int) bool {
		irI, nidI, sidI := jobSortKey(filtered[i])
		irJ, nidJ, sidJ := jobSortKey(filtered[j])
		if irI != irJ {
			return irI < irJ
		}
		if nidI != 0 && nidJ != 0 && nidI != nidJ {
			return nidI < nidJ
		}
		return sidI < sidJ
	})

	return filtered
}

// PollStep refreshes running job durations from their real elapsed start times.
// Uses the same sort comparator as FilterAndSortJobQueue for consistency.
func PollStep(runners []*RunnerItem, jobQueue []*JobItem) {
	for _, j := range jobQueue {
		if j.Status == JobRunning && !j.StartedAt.IsZero() && (j.Run == nil || !j.Run.JobsStale) {
			j.Seconds = int(time.Since(j.StartedAt).Seconds())
			j.Duration = formatDuration(j.Seconds)
		}
	}

	for _, r := range runners {
		if r.Status != RunnerOffline {
			r.LastHeartbeat = time.Now()
		}
	}

	sort.SliceStable(jobQueue, func(i, j int) bool {
		irI, nidI, sidI := jobSortKey(jobQueue[i])
		irJ, nidJ, sidJ := jobSortKey(jobQueue[j])
		if irI != irJ {
			return irI < irJ
		}
		if nidI != 0 && nidJ != 0 && nidI != nidJ {
			return nidI < nidJ
		}
		return sidI < sidJ
	})
}

// DefaultRunners returns an empty slice -- used only in tests without GitHub access.
func DefaultRunners() []*RunnerItem {
	return []*RunnerItem{}
}

// DefaultJobQueue returns an empty slice -- used only in tests without GitHub access.
func DefaultJobQueue() []*JobItem {
	return []*JobItem{}
}
