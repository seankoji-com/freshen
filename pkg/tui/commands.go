package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/seankoji-com/freshen/internal/fleet"
	"github.com/seankoji-com/freshen/pkg/git"
	"github.com/seankoji-com/freshen/pkg/jobs"
)

// fetchOrgRunners is the runner API call, swappable so tests can count requests.
var fetchOrgRunners = jobs.FetchOrgRunners

func (m Model) loadRunnersCmd() tea.Cmd {
	org := m.TargetOrg
	return func() tea.Msg {
		runners, err := fetchOrgRunners(org)
		docker, mac := fleet.Targets(org)
		return loadedRunnersMsg{runners: runners, err: err, docker: docker, mac: mac}
	}
}

// startRunnerFetch marks a runner request in flight and returns it.
func (m *Model) startRunnerFetch() tea.Cmd {
	m.IsRunnersLoading = true
	m.LastRunnersAttempt = time.Now()
	return m.loadRunnersCmd()
}

// runnersVisible reports whether the current screen renders runner data.
// Repositories, the runs list and Concerns do not, so the runner poll pauses there.
func (m Model) runnersVisible() bool {
	return m.ActiveFocus == FocusRunners || m.ActiveFocus == FocusOverview || (m.ActiveFocus == FocusJobs && m.QueueView)
}

// resumeRunnerPolling refreshes runner data on entering a screen that shows it,
// unless a request is in flight or the last attempt is within the current
// (backed-off) poll interval. Runner ticks resume fetching from then on.
func (m *Model) resumeRunnerPolling() tea.Cmd {
	if !m.runnersVisible() || m.TargetOrg == "" || m.RunnerPermissionDenied || m.IsRunnersLoading {
		return nil
	}
	interval := backoffInterval(runnerJobTickInterval, m.ConsecutiveErrors[fetchSourceRunners])
	if !m.LastRunnersAttempt.IsZero() && time.Since(m.LastRunnersAttempt) < interval {
		return nil
	}
	return m.startRunnerFetch()
}

type loadedJobQueueMsg struct {
	queue   []*jobs.JobItem
	history map[string][]time.Duration
	err     error
}

func (m Model) loadJobQueueCmd() tea.Cmd {
	// Collect repo names from loaded repos
	repos := make([]string, 0, len(m.Repos))
	for _, r := range m.Repos {
		repoName := r.GHRepoName
		if repoName == "" {
			repoName = r.Name
		}
		if !r.IsArchived && repoName != "" {
			repos = append(repos, repoName)
		}
	}
	// Re-fetch terminal results once for runs we were watching as active, and
	// retry failed detail requests. Unopened historical runs remain lazy.
	var refreshRunIDs []int64
	seen := map[int64]bool{}
	for _, j := range m.JobQueue {
		if j.Run != nil && (!terminalStatus(j.Run.Status) || j.Run.JobsError != "" || j.Run.JobsStale) && !seen[j.RunID] {
			refreshRunIDs = append(refreshRunIDs, j.RunID)
			seen[j.RunID] = true
		}
	}
	return func() tea.Msg {
		// If repos not loaded yet, fetch from org API inside the closure
		// to avoid blocking the main goroutine (was a main-thread-blocking bug).
		repoList := repos
		if len(repoList) == 0 {
			orgRepos, err := git.FetchOrgRepos(m.ctx, m.TargetOrg)
			if err != nil {
				return loadedJobQueueMsg{err: err}
			}
			if err == nil {
				for _, r := range orgRepos {
					if !r.IsArchived {
						repoList = append(repoList, r.Name)
					}
				}
			}
		}
		queue, history, err := jobs.FetchOrgJobQueue(m.TargetOrg, repoList, refreshRunIDs...)
		return loadedJobQueueMsg{queue: queue, history: history, err: err}
	}
}

type loadedJobLogsMsg struct {
	jobID   string // JobItem.ID to match
	seq     uint64 // request identity; see Model.LogSeq
	ghJobID int64
	logs    []string
	err     error
}

// fetchJobLogs is the log download, swappable so tests can count requests and
// control completion order.
var fetchJobLogs = jobs.FetchJobLogsContext

// logFetchTimeout bounds a whole log request. The direct download and every
// jobs-list page of the step-status fallback share one context, so a request
// answers within this time even when each gh call is slow, and LogLoading
// always clears.
const logFetchTimeout = 40 * time.Second

// logFetchStuckAfter is a backstop for a response that never arrives despite
// that deadline. The stuck request is cancelled before a new one starts, and
// its late response is discarded by its sequence number.
const logFetchStuckAfter = logFetchTimeout + 5*time.Second

// startLogFetch marks a log request for job in flight and returns it. Only one
// log request runs at a time, so polling cannot stack requests behind a slow
// one, and each carries a sequence number so an overtaken response cannot
// replace newer lines. Opening another job replaces the request in flight.
func (m *Model) startLogFetch(job *jobs.JobItem) tea.Cmd {
	if job == nil || job.RunID == 0 {
		return nil
	}
	// A request for this job already running answers soon. A request for
	// another job is from a job the user has left: cancel it so the open
	// job's log loads now, and LogSeq discards its late response.
	if m.LogLoading == job.ID && time.Since(m.LogLoadingSince) < logFetchStuckAfter {
		return nil
	}
	if m.cancelLogFetch != nil {
		m.cancelLogFetch()
	}
	parent := m.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, logFetchTimeout)
	m.cancelLogFetch = cancel
	m.LogSeq++
	m.LogLoading = job.ID
	m.LogLoadingSince = time.Now()
	org, repo, runID, ghJobID, jobName, jobID, seq := m.TargetOrg, job.Repo, job.RunID, job.GHJobID, job.Name, job.ID, m.LogSeq
	return func() tea.Msg {
		defer cancel()
		lines, resolvedGHJobID, err := fetchJobLogs(ctx, org, repo, runID, ghJobID, jobName, 200)
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("no answer from GitHub within %s", logFetchTimeout)
		}
		return loadedJobLogsMsg{jobID: jobID, seq: seq, ghJobID: resolvedGHJobID, logs: lines, err: err}
	}
}

// loadLogsIfSelectedJobRunning refreshes the open job's log tail while the job
// runs, or returns nil for an idle job or when a request is already in flight.
func (m *Model) loadLogsIfSelectedJobRunning() tea.Cmd {
	if m.ActiveFocus != FocusJobs || m.OpenJobID == "" {
		return nil
	}
	j := m.openJob()
	if j != nil && j.Status == jobs.JobRunning {
		return m.startLogFetch(j)
	}
	return nil
}

var scanLocalDirectoryContext = git.ScanLocalDirectoryContext

// fetchOrgRepos and fetchOrgRepoCounts read the organization during a
// refresh; tests swap them so no test reaches GitHub.
var (
	fetchOrgRepos      = git.FetchOrgRepos
	fetchOrgRepoCounts = git.FetchOrgRepoCounts
)

// dirExists probes each organization repository's checkout during a refresh;
// tests swap it to fail or hang.
var dirExists = git.DirExists

// readLocalCheckout reads each checkout's branches during a refresh; tests
// swap it to fail or hang.
var readLocalCheckout = git.ReadLocalCheckout

// keepKnownBranches fills the branches a refresh could not read from the
// previous record of the same checkout and marks the record stale, so a
// failed read never blanks a branch the list already knew.
func keepKnownBranches(item, prev *git.RepoItem) {
	item.LocalMetadataStale = true
	if prev == nil {
		return
	}
	if item.CurrentBranch == "" {
		item.CurrentBranch = prev.CurrentBranch
		item.OriginalBranch = prev.CurrentBranch
	}
	if item.DefaultBranch == "" {
		item.DefaultBranch = prev.DefaultBranch
	}
}

// unreadLocalRepo is the record for a workspace directory a refresh could not
// tell is a checkout and has no earlier record of: listed as unreadable, so
// nothing acts on it as cloned or not cloned.
func unreadLocalRepo(name, path string, err error) *git.RepoItem {
	return &git.RepoItem{
		Name:               name,
		Path:               path,
		CheckoutUnknown:    true,
		LocalMetadataStale: true,
		Status:             git.StatusError,
		StatusMsg:          "Read Err",
		ErrorErr:           err,
		Logs:               []string{fmt.Sprintf("Could not read %s: %v; press r to retry.", path, err)},
	}
}

func (m Model) loadOrgReposCmd(autoSync bool, generation uint64, previous []*git.RepoItem) tea.Cmd {
	return func() tea.Msg {
		if m.TargetOrg == "" {
			localCtx, cancel := context.WithTimeout(m.ctx, orgLocalRefreshTimeout)
			defer cancel()
			entries, err := scanLocalDirectoryContext(localCtx, m.TargetDir)
			if err != nil {
				return orgSyncedMsg{repos: cloneRepoItems(previous), localErr: err, autoSync: autoSync, generation: generation}
			}
			previousByPath := make(map[string]*git.RepoItem, len(previous))
			for _, item := range previous {
				previousByPath[item.Path] = item
			}
			repos := make([]*git.RepoItem, 0, len(entries))
			var readFailures []string
			for _, name := range entries {
				if localCtx.Err() != nil {
					break
				}
				path := filepath.Join(m.TargetDir, name)
				checkout, readErr := readLocalCheckout(localCtx, path)
				if localCtx.Err() != nil {
					break
				}
				if readErr != nil {
					readFailures = append(readFailures, fmt.Sprintf("%s: %v", name, readErr))
				}
				switch {
				case readErr != nil && !checkout.IsRepo:
					// An earlier record comes back through appendMissingRepos.
					if previousByPath[path] == nil {
						repos = append(repos, unreadLocalRepo(name, path, readErr))
					}
				case checkout.IsRepo:
					item := &git.RepoItem{Name: name, Path: path, CurrentBranch: checkout.CurrentBranch, OriginalBranch: checkout.CurrentBranch, DefaultBranch: checkout.DefaultBranch, Ahead: checkout.Ahead, Behind: checkout.Behind, HasUpstream: checkout.HasUpstream, Status: git.StatusPending, Logs: []string{}}
					if readErr != nil {
						keepKnownBranches(item, previousByPath[path])
					}
					repos = append(repos, item)
				}
			}
			if err := localCtx.Err(); err != nil {
				return orgSyncedMsg{repos: appendMissingRepos(repos, previous), localErr: err, autoSync: autoSync, generation: generation}
			}
			if len(readFailures) > 0 {
				slog.Warn("could not check local checkouts", "failures", readFailures)
				err := fmt.Errorf("could not check %d local checkouts: %s", len(readFailures), strings.Join(readFailures, "; "))
				return orgSyncedMsg{repos: appendMissingRepos(repos, previous), localErr: err, autoSync: autoSync, generation: generation}
			}
			return orgSyncedMsg{repos: repos, autoSync: false, generation: generation}
		}
		remoteCtx, remoteCancel := context.WithTimeout(m.ctx, orgRemoteRefreshBudget)
		orgRepos, err := fetchOrgRepos(remoteCtx, m.TargetOrg)
		if err != nil {
			remoteCancel()
			return orgSyncedMsg{repos: nil, err: err, autoSync: autoSync, generation: generation}
		}

		orgCounts, countsErr := fetchOrgRepoCounts(remoteCtx, m.TargetOrg)
		remoteCancel()
		countsFetchedAt := time.Now()
		if countsErr != nil {
			slog.Warn("org repo counts fetch failed", "org", m.TargetOrg, "error", countsErr)
		}

		localCtx, cancel := context.WithTimeout(m.ctx, orgLocalRefreshTimeout)
		defer cancel()
		entries, localErr := scanLocalDirectoryContext(localCtx, m.TargetDir)
		if localErr != nil {
			slog.Warn("local repository scan incomplete", "path", m.TargetDir, "error", localErr)
			entries = nil
		}

		repoMap := make(map[string]*git.RepoItem)
		previousByPath := make(map[string]*git.RepoItem, len(previous))
		for _, item := range previous {
			previousByPath[item.Path] = item
		}
		var probeFailures []string

		for _, ghRepo := range orgRepos {
			localDir, ok := git.GetLocalDirName(ghRepo.Name)
			if !ok {
				// An unusable name must never be joined onto TargetDir: the join would
				// resolve to TargetDir itself, so the item's Path — which delete and
				// sync act on — would point at the whole repos root.
				slog.Warn("skipping repo with no safe local directory name", "repo", ghRepo.Name)
				continue
			}
			localPath := filepath.Join(m.TargetDir, localDir)

			// Could not tell whether the checkout exists, or whether the
			// directory is one: keep what the last refresh knew, or list the
			// repository as unreadable, rather than report it not cloned or
			// drop an archived one.
			keepUnprobed := func(probeErr error) {
				probeFailures = append(probeFailures, fmt.Sprintf("%s: %v", localDir, probeErr))
				item := unprobedRepo(previousByPath[localPath], ghRepo, localDir, localPath, probeErr)
				if counts, found := orgCounts[ghRepo.Name]; found {
					item.OpenIssuesCount = counts.Issues
					item.OpenPRsCount = counts.PRs
					item.HasLoadedCounts = true
					item.CountsStale = false
					item.CountsUpdatedAt = countsFetchedAt
				}
				repoMap[localDir] = item
			}
			localExists, probeErr := dirExists(localCtx, localPath)
			if probeErr != nil {
				keepUnprobed(probeErr)
				continue
			}
			var checkout git.LocalCheckout
			var readErr error
			if localExists {
				checkout, readErr = readLocalCheckout(localCtx, localPath)
				if readErr != nil && !checkout.IsRepo {
					keepUnprobed(readErr)
					continue
				}
			}

			if ghRepo.IsArchived && !localExists {
				continue
			}

			item := &git.RepoItem{
				Name:          localDir,
				AmbiguousPath: ghRepo.AmbiguousPath,
				GHRepoName:    ghRepo.Name,
				Path:          localPath,
				URL:           ghRepo.URL,
				IsArchived:    ghRepo.IsArchived,
				IsNew:         !localExists,
				// Something other than a checkout is there. Branch actions run
				// in it could reach an enclosing checkout, so none is offered.
				CheckoutUnknown: localExists && !checkout.IsRepo,
				Status:          git.StatusPending,
				Logs:            make([]string, 0),
			}

			if checkout.IsRepo {
				item.CurrentBranch = checkout.CurrentBranch
				item.OriginalBranch = checkout.CurrentBranch
				item.Ahead, item.Behind, item.HasUpstream = checkout.Ahead, checkout.Behind, checkout.HasUpstream
				item.DefaultBranch = checkout.DefaultBranch
				if readErr != nil {
					probeFailures = append(probeFailures, fmt.Sprintf("%s: %v", localDir, readErr))
					keepKnownBranches(item, previousByPath[localPath])
				}
			}

			if counts, found := orgCounts[ghRepo.Name]; found {
				item.OpenIssuesCount = counts.Issues
				item.OpenPRsCount = counts.PRs
				item.HasLoadedCounts = true
				item.CountsUpdatedAt = countsFetchedAt
			}

			if ghRepo.IsArchived {
				item.Status = git.StatusArchived
				item.StatusMsg = "Archived"
			}

			repoMap[localDir] = item
		}

		for _, name := range entries {
			if localCtx.Err() != nil {
				break
			}
			if _, exists := repoMap[name]; exists {
				continue
			}
			path := filepath.Join(m.TargetDir, name)
			checkout, readErr := readLocalCheckout(localCtx, path)
			if localCtx.Err() != nil {
				break
			}
			if readErr != nil {
				probeFailures = append(probeFailures, fmt.Sprintf("%s: %v", name, readErr))
				if !checkout.IsRepo {
					// An earlier record comes back through appendMissingRepos.
					if previousByPath[path] == nil {
						repoMap[name] = unreadLocalRepo(name, path, readErr)
					}
					continue
				}
			}
			if !checkout.IsRepo {
				continue
			}
			item := &git.RepoItem{
				Name:           name,
				GHRepoName:     git.GetGHRepoName(name),
				Path:           path,
				URL:            fmt.Sprintf("https://github.com/%s/%s", m.TargetOrg, git.GetGHRepoName(name)),
				CurrentBranch:  checkout.CurrentBranch,
				DefaultBranch:  checkout.DefaultBranch,
				OriginalBranch: checkout.CurrentBranch,
				Status:         git.StatusPending,
				Logs:           make([]string, 0),
			}
			if readErr != nil {
				keepKnownBranches(item, previousByPath[path])
			}

			if counts, found := orgCounts[item.GHRepoName]; found {
				item.OpenIssuesCount = counts.Issues
				item.OpenPRsCount = counts.PRs
				item.HasLoadedCounts = true
				item.CountsUpdatedAt = countsFetchedAt
			}

			repoMap[name] = item
		}
		if err := localCtx.Err(); err != nil && localErr == nil {
			localErr = err
		}
		if len(probeFailures) > 0 {
			slog.Warn("could not check local checkouts", "failures", probeFailures)
			if localErr == nil {
				localErr = fmt.Errorf("could not check %d local checkouts: %s", len(probeFailures), strings.Join(probeFailures, "; "))
			}
		}

		result := make([]*git.RepoItem, 0, len(repoMap))
		for _, item := range repoMap {
			result = append(result, item)
		}
		if localErr != nil {
			result = appendMissingRepos(result, previous)
		}

		sort.Slice(result, func(i, j int) bool {
			return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
		})

		return orgSyncedMsg{repos: result, err: nil, countsErr: countsErr, localErr: localErr, autoSync: autoSync, generation: generation}
	}
}

func (m *Model) startOrgRefresh(autoSync, notifyCountsErr bool) tea.Cmd {
	if notifyCountsErr {
		m.NotifyOrgCountsError = true
	}
	now := time.Now()
	if m.IsOrgSyncing && (m.OrgSyncStartedAt.IsZero() || now.Sub(m.OrgSyncStartedAt) < orgRefreshStuckAfter) {
		if notifyCountsErr {
			m.PendingOrgRefresh = true
			m.setToast("Repository refresh already in progress; another refresh is queued.", 1)
		}
		return nil
	}
	m.IsOrgSyncing = true
	m.OrgSyncStartedAt = now
	m.OrgRefreshGeneration++
	// The refresh reads each checkout from here on; a sync or action
	// snapshot that lands before it answers is newer for that repository.
	m.OrgRefreshRevs = maps.Clone(m.RepoStateRev)
	previous := cloneRepoItems(m.Repos)
	return m.loadOrgReposCmd(autoSync, m.OrgRefreshGeneration, previous)
}

func cloneRepoItems(items []*git.RepoItem) []*git.RepoItem {
	clones := make([]*git.RepoItem, 0, len(items))
	for _, item := range items {
		clones = append(clones, item.Clone())
	}
	return clones
}

// unprobedRepo is the refresh record for a repository whose checkout could not
// be probed. With an earlier record it keeps that record's local state, marked
// stale; without one it is listed as unreadable, never as not cloned, so a
// clone or delete cannot follow from a probe that only failed.
func unprobedRepo(prev *git.RepoItem, ghRepo git.GHRepoInfo, localDir, localPath string, probeErr error) *git.RepoItem {
	if prev != nil {
		item := prev.Clone()
		item.IsArchived = ghRepo.IsArchived
		item.URL = ghRepo.URL
		item.LocalMetadataStale = true
		item.CountsStale = item.HasLoadedCounts
		return item
	}
	return &git.RepoItem{
		Name:               localDir,
		GHRepoName:         ghRepo.Name,
		Path:               localPath,
		URL:                ghRepo.URL,
		IsArchived:         ghRepo.IsArchived,
		CheckoutUnknown:    true,
		LocalMetadataStale: true,
		Status:             git.StatusError,
		StatusMsg:          "Read Err",
		ErrorErr:           probeErr,
		Logs:               []string{fmt.Sprintf("Could not check whether %s is cloned (%v); press r to retry.", localPath, probeErr)},
	}
}

func appendMissingRepos(items, previous []*git.RepoItem) []*git.RepoItem {
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.Path] = true
	}
	for _, item := range previous {
		if !seen[item.Path] {
			clone := item.Clone()
			clone.LocalMetadataStale = true
			clone.CountsStale = clone.HasLoadedCounts
			items = append(items, clone)
		}
	}
	return items
}

func (m Model) fetchIssuesCmd(repoName, ghRepoName string) tea.Cmd {
	return func() tea.Msg {
		issues, err := git.FetchOpenIssuesList(m.TargetOrg, ghRepoName)
		return loadedIssuesMsg{repoName: repoName, issues: issues, err: err}
	}
}

func (m Model) fetchPRsCmd(repoName, ghRepoName string) tea.Cmd {
	return func() tea.Msg {
		prs, err := git.FetchOpenPRsList(m.TargetOrg, ghRepoName)
		return loadedPRsMsg{repoName: repoName, prs: prs, err: err}
	}
}

// bgGuard wraps task with bgWG tracking: Add(1) runs immediately (on the
// caller's goroutine, before any `go` statement), and Done() is deferred
// inside the returned function so it always fires once task completes,
// whether that function is invoked inline or launched in a new goroutine.
// This is the single choke point background git tasks must go through so
// the bgWG guard can't be skipped at a launch site.
func (m Model) bgGuard(task func()) func() {
	if m.bgWG != nil {
		m.bgWG.Add(1)
	}
	return func() {
		if m.bgWG != nil {
			defer m.bgWG.Done()
		}
		task()
	}
}

// syncConcurrency bounds how many repositories are synced at once.
const syncConcurrency = 4

// syncRepositoryFn abstracts git.SyncRepository behind a package-level func
// var so tests can control per-repo sync timing and observe the worker
// pool's concurrency limit and cancellation behavior in startSyncCmd without
// touching real git repos on disk.
var syncRepositoryFn = git.SyncRepository

// startSyncCmd syncs the given repositories in the background and streams their
// state back into the update loop, one message per state change.
//
// The workers never touch the model's RepoItems: each gets a private clone and
// publishes owned snapshots. Only Update — which Bubble Tea runs on a single
// goroutine — writes to m.Repos, so the render path never reads a struct while
// a sync is writing to it.
func (m Model) startSyncCmd(items []*git.RepoItem, bulk bool, safeOnly bool) tea.Cmd {
	// Clone here, on the update goroutine, before any worker exists.
	work := make([]*git.RepoItem, 0, len(items))
	for _, item := range items {
		if item.IsArchived {
			continue
		}
		work = append(work, item.Clone())
	}
	if len(work) == 0 {
		return func() tea.Msg { return syncFinishedMsg{bulk: bulk} }
	}

	ctx := m.ctx
	snapshots := make(chan *git.RepoItem, len(work))

	// bgGuard keeps the shutdown accounting at a single choke point: Add(1)
	// happens here on the update goroutine, Done() once the stream closes.
	run := m.bgGuard(func() {
		defer close(snapshots)

		var wg sync.WaitGroup
		concurrency := m.Concurrency
		if concurrency <= 0 {
			concurrency = syncConcurrency
		}
		sem := make(chan struct{}, concurrency)

	producer:
		for _, r := range work {
			if ctx.Err() != nil {
				break producer
			}

			// Acquiring must stay cancellable: a wedged worker would
			// otherwise block this loop forever, so the ctx check above is
			// never reached again and bgGuard's Done() never fires.
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break producer
			}
			wg.Add(1)

			go func(r *git.RepoItem) {
				defer wg.Done()
				defer func() { <-sem }()

				syncRepositoryFn(ctx, r, func(snapshot *git.RepoItem) {
					// Give up on quit rather than block on an undrained channel.
					select {
					case snapshots <- snapshot:
					case <-ctx.Done():
					}
				}, safeOnly)
			}(r)
		}

		wg.Wait()
	})
	go run()

	return waitForSyncSnapshot(snapshots, bulk)
}

// waitForSyncSnapshot turns the next snapshot on the stream into a message,
// or reports the sync finished once the stream closes.
func waitForSyncSnapshot(snapshots <-chan *git.RepoItem, bulk bool) tea.Cmd {
	return func() tea.Msg {
		snapshot, ok := <-snapshots
		if !ok {
			return syncFinishedMsg{bulk: bulk}
		}
		return repoSyncMsg{repo: snapshot, snapshots: snapshots, bulk: bulk}
	}
}

// applyRepoSnapshot copies the sync-owned fields of a snapshot onto the live
// model item. It runs on the update goroutine — the only writer of m.Repos —
// and leaves issue/PR state alone, since other commands own that.
func (m *Model) applyRepoSnapshot(snapshot *git.RepoItem) {
	if snapshot == nil {
		return
	}
	for _, item := range m.Repos {
		if item.Name != snapshot.Name {
			continue
		}
		copyRepoState(item, snapshot)
		// A section the snapshot could not read keeps its earlier entries,
		// which the detail labels alongside the failure.
		item.BranchDetails = mergeBranchDetails(item.BranchDetails, snapshot.BranchDetails)
		m.invalidateBranchReads(item.Path)
		if m.RepoStateRev == nil {
			m.RepoStateRev = make(map[string]uint64)
		}
		m.RepoStateRev[item.Path]++
		return
	}
}

// copyRepoState copies the fields a sync or action owns, other than
// BranchDetails, from src onto dst.
func copyRepoState(dst, src *git.RepoItem) {
	dst.IsNew = src.IsNew
	dst.CheckoutUnknown = src.CheckoutUnknown
	dst.Status = src.Status
	dst.StatusMsg = src.StatusMsg
	dst.OriginalBranch = src.OriginalBranch
	dst.CurrentBranch = src.CurrentBranch
	dst.DefaultBranch = src.DefaultBranch
	dst.Ahead = src.Ahead
	dst.Behind = src.Behind
	dst.HasUpstream = src.HasUpstream
	dst.HasUnstagedChanges = src.HasUnstagedChanges
	dst.ExistingPRURL = src.ExistingPRURL
	dst.Stashed = src.Stashed
	dst.DraftPRURL = src.DraftPRURL
	dst.ErrorErr = src.ErrorErr
	dst.Logs = src.Logs
}

func copyToClipboard(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "windows":
		cmd = exec.Command("clip")
	default:
		if _, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.Command("wl-copy")
		} else if _, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.Command("xclip", "-selection", "clipboard")
		} else if _, err := exec.LookPath("xsel"); err == nil {
			cmd = exec.Command("xsel", "--clipboard", "--input")
		} else {
			return fmt.Errorf("no clipboard command found (install wl-clipboard, xclip, or xsel)")
		}
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// noteFetchFailure records a consecutive runner/job-queue fetch failure and
// logs the moment the poll cadence first widens past its baseline.
func (m *Model) noteFetchFailure(source string, base time.Duration) {
	if m.ConsecutiveErrors == nil {
		m.ConsecutiveErrors = make(map[string]int)
	}
	m.ConsecutiveErrors[source]++
	streak := m.ConsecutiveErrors[source]
	if next := backoffInterval(base, streak); next > base {
		slog.Warn("backing off polls after consecutive fetch failures",
			"source", source, "consecutiveErrors", streak, "interval", next)
	}
}

// noteFetchSuccess clears this source's failure streak, logging the return to
// the baseline poll cadence when a backoff was in effect. Streaks for other
// sources are left alone so one healthy endpoint cannot cancel the backoff a
// different, still-failing endpoint has earned.
func (m *Model) noteFetchSuccess(source string) {
	if streak := m.ConsecutiveErrors[source]; streak > 0 {
		slog.Warn("resuming baseline poll interval after successful fetch",
			"source", source, "consecutiveErrors", streak)
	}
	// delete rather than assign: it is a no-op on a nil map.
	delete(m.ConsecutiveErrors, source)
}

// Toasts are transient: information expires after toastInfoTTL and errors,
// which also leave a persistent marker on the relevant screen, after
// toastErrorTTL. Neither can hide the key hints, which have their own row.
const (
	toastInfoTTL  = 6 * time.Second
	toastErrorTTL = 15 * time.Second
)

type toastExpiredMsg struct{ seq uint64 }

func toastTTL(priority int) time.Duration {
	if priority >= 2 {
		return toastErrorTTL
	}
	return toastInfoTTL
}

// toastVisible reports whether the current toast is still within its lifetime.
// Rendering checks this too, so a dropped expiry message cannot pin a toast.
func (m Model) toastVisible(now time.Time) bool {
	return m.ToastMsg != "" && (m.ToastAt.IsZero() || now.Sub(m.ToastAt) < toastTTL(m.ToastPriority))
}

// setToast sets a toast message with the given priority. Higher priority toasts
// (error=2) override lower ones (info=1) while they are visible, and equal
// priorities replace. Each toast gets a sequence number so only its own expiry
// message can clear it.
func (m *Model) setToast(msg string, priority int) {
	if priority < m.ToastPriority && m.toastVisible(time.Now()) {
		return
	}
	m.ToastMsg = msg
	m.ToastPriority = priority
	m.ToastAt = time.Now()
	m.ToastSeq++
}

func (m *Model) clearToast() {
	m.ToastMsg = ""
	m.ToastPriority = 0
}

func toastExpireCmd(seq uint64, ttl time.Duration) tea.Cmd {
	return tea.Tick(ttl, func(time.Time) tea.Msg { return toastExpiredMsg{seq: seq} })
}

// Budget the organisation sweep to roughly 3,000 requests/hour, leaving room
// for runner polling and explicit detail requests. Small workspaces keep 20s.
func (m Model) actionsPollInterval() time.Duration {
	active := 0
	for _, r := range m.actionRuns() {
		if !terminalStatus(r.run.Status) {
			active++
		}
	}
	return max(jobQueueTickInterval, time.Duration(6*len(m.Repos)+active)*1200*time.Millisecond)
}

// invalidateBranchReads advances path's BranchDetailsRev, so a detail read
// started before its branch state was replaced is discarded on arrival.
func (m *Model) invalidateBranchReads(path string) {
	if m.BranchDetailsRev == nil {
		m.BranchDetailsRev = make(map[string]uint64)
	}
	m.BranchDetailsRev[path]++
}

// repoDetailsLoadedMsg carries a branch read and the repository's
// BranchDetailsRev when it started.
type repoDetailsLoadedMsg struct {
	repo *git.RepoItem
	rev  uint64
	// branchErr is why a branch the read retried is still unresolved.
	branchErr error
}

// loadRepoDetail starts every request the open repository detail needs, then
// renders it, so the first frame already shows their loading state.
func (m *Model) loadRepoDetail() tea.Cmd {
	cmd := tea.Batch(m.loadRepoDetails(), m.triggerTabFetch())
	m.updateViewport()
	return cmd
}

// loadRepoDetails reads the selected repository's branches and worktrees. One
// read runs at a time; a request for another repository while one is in
// flight is queued and started when the current one completes.
func (m *Model) loadRepoDetails() tea.Cmd {
	if m.SelectedIndex < 0 || m.SelectedIndex >= len(m.Repos) {
		return nil
	}
	repo := m.Repos[m.SelectedIndex].Clone()
	if repo.IsNew {
		return nil
	}
	if m.RepoDetailLoading != "" {
		if m.RepoDetailLoading != repo.Path {
			m.RepoDetailQueued = repo.Path
		}
		return nil
	}
	m.RepoDetailQueued = ""
	m.RepoDetailLoading = repo.Path
	rev := m.BranchDetailsRev[repo.Path]
	parent := m.ctx
	if parent == nil {
		parent = context.Background()
	}
	// The deadline covers every git read, so a hung command ends the
	// request, clears RepoDetailLoading and lets a queued read start.
	ctx, cancel := context.WithTimeout(parent, repoDetailTimeout)
	return func() tea.Msg {
		defer cancel()
		// A branch a clone or refresh could not read is read again here, as
		// the list refresh reads it, so r in the detail resolves it.
		var branchErr error
		if repo.CurrentBranch == "" || repo.DefaultBranch == "" {
			checkout, err := readLocalCheckout(ctx, repo.Path)
			if checkout.IsRepo {
				if repo.CurrentBranch == "" {
					repo.CurrentBranch = checkout.CurrentBranch
					repo.Ahead, repo.Behind, repo.HasUpstream = checkout.Ahead, checkout.Behind, checkout.HasUpstream
				}
				if repo.DefaultBranch == "" {
					repo.DefaultBranch = checkout.DefaultBranch
				}
			}
			if err != nil && (repo.CurrentBranch == "" || repo.DefaultBranch == "") {
				branchErr = err
			}
		}
		repo.BranchDetails = getRepoBranchDetails(ctx, repo.Path, repo.DefaultBranch)
		return repoDetailsLoadedMsg{repo: repo, rev: rev, branchErr: branchErr}
	}
}

// getRepoBranchDetails is the branch and worktree read, swappable so tests
// can block or fail it.
var getRepoBranchDetails = git.GetRepoBranchDetails

// getCurrentBranch and the repository actions are swappable for the same
// reason.
var (
	getCurrentBranch = git.GetOriginalBranch
	switchBranch     = git.SwitchBranch
	publishRepo      = git.CommitPushPRAndSwitchDefault
	pruneRepo        = git.PruneBranchesAndWorktrees
)

// repoActionTimeout bounds the change a switch, push or prune action makes, so
// a hung git or gh fails the action and frees BusyAction. Steps that finished
// before the deadline stay done and are listed in the repository log.
var repoActionTimeout = 5 * time.Minute

// repoDetailTimeout bounds one repository's branch, worktree and status
// reads together.
var repoDetailTimeout = 30 * time.Second

// mergeBranchDetails applies a new read over the cached one. A section whose
// read failed keeps its cached entries, which the detail labels as earlier
// data alongside the failure.
func mergeBranchDetails(cached, fresh git.BranchWorktreeDetails) git.BranchWorktreeDetails {
	if fresh.BranchesErr != "" {
		fresh.Branches, fresh.LocalBranches, fresh.RemoteBranches = cached.Branches, cached.LocalBranches, cached.RemoteBranches
	}
	if fresh.WorktreesErr != "" {
		fresh.Worktrees = cached.Worktrees
	}
	if fresh.StatusErr != "" {
		fresh.ChangedFiles = cached.ChangedFiles
	}
	return fresh
}

// openRepoDetailPath is the path of the repository whose detail is open, or "".
func (m Model) openRepoDetailPath() string {
	if !m.Detail || (m.ActiveFocus != FocusRepos && m.ActiveFocus != FocusConcerns) ||
		m.SelectedIndex < 0 || m.SelectedIndex >= len(m.Repos) {
		return ""
	}
	return m.Repos[m.SelectedIndex].Path
}
