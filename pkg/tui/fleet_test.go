package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/seankoji-com/freshen/pkg/jobs"
)

func TestFleetVisibility(t *testing.T) {
	m := smokeFixtureModel()
	m.ActiveFocus = FocusRunners
	m.dockerTargets = []string{"mbp-alpha"}
	m.macTargets = []string{"mac-builder"}
	j := m.JobQueue[3]
	j.Labels = []string{"SELF-hosted", "arm64"}
	screen := stripped(renderAt(m, 112, 24))
	for _, want := range []string{"Docker 0/1", "macOS 1/1", "Check mbp-alpha", "1 busy · no idle match"} {
		if !strings.Contains(screen, want) {
			t.Error(want)
		}
	}
	if !strings.Contains(m.runnerDetailContent(), "Queued label match") {
		t.Error("missing queue")
	}
	m.Runners[0].Status = jobs.RunnerIdle
	if !strings.Contains(m.matchHint(j), "idle label") {
		t.Error("missing idle capacity")
	}
	j.Labels = append(j.Labels, "gpu")
	if m.matchHint(j) != "No visible label match" {
		t.Error("partial label match")
	}
	j.Labels = []string{"ubuntu-latest"}
	if m.matchHint(j) != "" {
		t.Error("hosted job")
	}
	j.Labels = []string{"self-hosted"}
	m.RunnerPermissionDenied = true
	if m.matchHint(j) != "" || strings.Contains(stripped(renderAt(m, 112, 24)), "Docker 0/1") {
		t.Error("permission fallback")
	}
	m.RunnerPermissionDenied = false
	m.LastRunnersRefresh = time.Now().Add(-time.Hour)
	if m.matchHint(j) != "" {
		t.Error("stale inventory")
	}
}

func TestFleetQueueFreshness(t *testing.T) {
	m := smokeFixtureModel()
	m.ActiveFocus, m.QueueView = FocusJobs, true
	j := m.JobQueue[3]
	j.CreatedAt = time.Time{}
	rows := stripped(m.listContentWidth(130))
	if !strings.Contains(rows, "no idle match") || strings.Contains(rows, "Waiting 0s") {
		t.Errorf("missing timestamp should only suppress elapsed time: %s", rows)
	}
	m.ActiveFocus = FocusRunners
	m.LastActionsRefresh = time.Now().Add(-time.Hour)
	if m.hasFleetRequest() || m.matchHint(j) != "" || strings.Contains(m.runnerDetailContent(), "Queued label match") {
		t.Error("stale queue still offers live demand")
	}
	if line := stripped(m.fleetStrip(50)[1]); !strings.Contains(line, "Queue coverage incomplete · press 2 for Actions") {
		t.Errorf("expected unknown demand: %s", line)
	}
}

func TestFleetWidePreview(t *testing.T) {
	previous := lipgloss.ColorProfile()
	saved := th
	t.Cleanup(func() { th = saved })
	th = newThemeMode(false, false)
	lipgloss.SetColorProfile(0)
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })
	m := demoFixtureModel()
	m.ActiveFocus = FocusRunners
	m.ScreenCursor[FocusRunners] = "runner-1"
	m.macTargets = []string{"mac-builder"}
	m.dockerTargets = []string{"mbp-alpha", "mbp-beta"}
	m.JobQueue[3].CreatedAt = time.Now().Add(-96 * time.Second)
	screen := renderAt(m, 150, 19)
	t.Log("\n" + screen)
	for _, want := range []string{"Queued label matches", "Docker 1/2", "mbp-alpha", "Check mbp-beta"} {
		if !strings.Contains(stripped(screen), want) {
			t.Errorf("runner preview missing %q", want)
		}
	}
}

func TestFleetCountsAnOldNameRegistrationForItsSlot(t *testing.T) {
	m := smokeFixtureModel()
	m.ActiveFocus = FocusRunners
	m.Runners = []*jobs.RunnerItem{{ID: "runner-1", Name: "mbp-alpha", Status: jobs.RunnerIdle}}
	m.dockerTargets = []string{"mbp-linux-alpha"}
	screen := stripped(renderAt(m, 112, 24))
	if !strings.Contains(screen, "Docker 1/1") || strings.Contains(screen, "Check ") {
		t.Errorf("old-name registration not counted:\n%s", screen)
	}
}

func TestFleetJump(t *testing.T) {
	m := smokeFixtureModel()
	m.ActiveFocus = FocusRunners
	m.screenKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("v")})
	if m.ActiveFocus != FocusJobs || !m.QueueView || m.selectionKey() != "#3" {
		t.Fatal("expected queued deployment")
	}
}

func TestFleetPulse(t *testing.T) {
	m := smokeFixtureModel()
	before := stripped(m.fleetStrip(100)[0])
	m.pulse = 12
	if after := stripped(m.fleetStrip(100)[0]); before == after || len(before) != len(after) {
		t.Fatal(before, after)
	}
}
