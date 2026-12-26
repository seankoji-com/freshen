package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/seankoji-com/freshen/internal/fleet"
	"github.com/seankoji-com/freshen/pkg/jobs"
)

// Only explicit self-hosted requests distinguish these jobs from hosted work.
// Labels cannot tell us about runner group access or repository policy.
func fleetRequest(j *jobs.JobItem) bool {
	return j.RunID != 0 && !j.IsRunHeader && j.Status == jobs.JobQueued && j.RunnerName == "" &&
		(j.Run == nil || (!j.Run.JobsStale && j.Run.JobsError == "")) && hasLabel(j.Labels, "self-hosted")
}

func hasLabel(tags []string, label string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool { return strings.EqualFold(tag, label) })
}

func matchesRequest(r *jobs.RunnerItem, j *jobs.JobItem) bool {
	for _, label := range j.Labels {
		if !hasLabel(r.Tags, label) {
			return false
		}
	}
	return true
}

func (m Model) fleetKnown() bool {
	return !m.RunnerPermissionDenied && !m.RunnerFetchFailed && !m.LastRunnersRefresh.IsZero() && time.Since(m.LastRunnersRefresh) < 3*runnerJobTickInterval
}

func (m Model) queueKnown() bool {
	return !m.JobQueueFetchFailed && m.ActionsCoverage == "" && !m.LastActionsRefresh.IsZero() &&
		time.Since(m.LastActionsRefresh) < 3*max(jobQueueTickInterval, m.queuePollInterval)
}

func (m Model) matchHint(j *jobs.JobItem) string {
	if !fleetRequest(j) || !m.fleetKnown() || !m.queueKnown() {
		return ""
	}
	var idle, busy, other int
	for _, r := range m.Runners {
		if !matchesRequest(r, j) {
			continue
		}
		switch r.Status {
		case jobs.RunnerIdle:
			idle++
		case jobs.RunnerRunning:
			busy++
		default:
			other++
		}
	}
	switch {
	case idle > 0:
		return countPhrase(idle, "idle label match", "idle label matches")
	case busy > 0:
		return fmt.Sprintf("%d busy · no idle match", busy)
	case other > 0:
		return "Matching runners unavailable"
	default:
		return "No visible label match"
	}
}

func (m Model) hasFleetRequest() bool {
	first, _ := m.oldestFleetRequest()
	return first != nil
}

func (m Model) oldestFleetRequest() (*jobs.JobItem, int) {
	if !m.queueKnown() {
		return nil, 0
	}
	var first *jobs.JobItem
	count := 0
	for _, j := range m.JobQueue {
		if !fleetRequest(j) {
			continue
		}
		count++
		if first == nil || (!j.CreatedAt.IsZero() && (first.CreatedAt.IsZero() || j.CreatedAt.Before(first.CreatedAt))) {
			first = j
		}
	}
	return first, count
}

func (m Model) fleetRows() int {
	if m.ActiveFocus != FocusRunners || !m.fleetKnown() || m.bodyHeight() < 7 || m.Width < 40 || m.Search.Value() != "" {
		return 0
	}
	return 2
}

// One cell per runner, in list order. Animate only active slots, using the
// existing spinner clock so motion never issues requests or moves selection.
func (m Model) fleetStrip(width int) []string {
	var b strings.Builder
	b.WriteString(th.tileLabel.Render("FLEET") + "  ")
	limit := min(24, width/3)
	online := make(map[string]bool)
	for i, r := range m.Runners {
		if r.Status == jobs.RunnerRunning || r.Status == jobs.RunnerIdle {
			online[r.Name] = true
		}
		if i >= limit {
			continue
		}
		k, _ := runnerKind(r.Status)
		cell := "·"
		switch r.Status {
		case jobs.RunnerRunning:
			cell = string([]rune("▅▆▇█▇▆")[(m.pulse/4+i)%6])
		case jobs.RunnerIdle:
			cell = "▂"
		case jobs.RunnerOffline:
			cell = "×"
		}
		b.WriteString(th.fg(th.kindColor(k)).Render(cell))
	}
	if len(m.Runners) > limit {
		fmt.Fprintf(&b, " +%d", len(m.Runners)-limit)
	}
	if len(m.Runners) == 0 {
		b.WriteString("No registrations")
	}
	var missing []string
	for _, pool := range []struct {
		name    string
		targets []string
	}{{"Docker", m.dockerTargets}, {"macOS", m.macTargets}} {
		if len(pool.targets) == 0 {
			continue
		}
		up := 0
		for _, name := range pool.targets {
			if online[name] || online[fleet.LegacyName(name)] {
				up++
			} else {
				missing = append(missing, name)
			}
		}
		fmt.Fprintf(&b, "  %s %d/%d", pool.name, up, len(pool.targets))
	}
	if len(missing) > 0 {
		b.WriteString(th.warning.Render("  Check " + strings.Join(missing, ", ")))
	}
	first, count := m.oldestFleetRequest()
	line := th.dim.Render("No self-hosted requests in queue · freshen fleet status")
	switch {
	case !m.queueKnown():
		line = th.dim.Render("Queue coverage incomplete · press 2 for Actions")
	case first != nil:
		age := ""
		if !first.CreatedAt.IsZero() {
			age = " · oldest " + jobs.FormatDuration(max(0, time.Since(first.CreatedAt)))
		}
		line = th.status(kindQueued, fmt.Sprintf("%d queued%s", count, age)) + "  " + m.matchHint(first) + " · " + first.Name + " · " + strings.Join(first.Labels, ", ")
	}
	return []string{fitLine(b.String(), width), fitLine(line, width)}
}
