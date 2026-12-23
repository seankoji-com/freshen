package tui

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/seankoji-com/freshen/internal/gittest"
	"github.com/seankoji-com/freshen/pkg/git"
)

// refreshAndSync runs the startup refresh and then a sync of everything it listed, with
// the real git reads and writes, calling between before the sync.
func refreshAndSync(t *testing.T, m Model, between func(Model)) Model {
	t.Helper()
	msg, ok := m.loadOrgReposCmd(false, m.OrgRefreshGeneration, nil)().(orgSyncedMsg)
	if !ok || msg.err != nil || msg.localErr != nil {
		t.Fatalf("refresh: %+v", msg)
	}
	next, _ := m.Update(msg)
	m = next.(Model)
	between(m)
	cmd := m.startSyncCmd(m.Repos, true, false)
	for {
		switch msg := cmd().(type) {
		case repoSyncMsg:
			m.applyRepoSnapshot(msg.repo)
			cmd = waitForSyncSnapshot(msg.snapshots, msg.bulk)
		case syncFinishedMsg:
			return m
		default:
			t.Fatalf("unexpected message %T", msg)
		}
	}
}

func repoNames(m Model) []string {
	names := make([]string, 0, len(m.Repos))
	for _, r := range m.Repos {
		names = append(names, r.Name)
	}
	return names
}

func actionIDs(t *testing.T, m Model, name string) []string {
	t.Helper()
	m.SelectedIndex = slices.IndexFunc(m.Repos, func(r *git.RepoItem) bool { return r.Name == name })
	m.ActiveFocus, m.Detail = FocusRepos, true
	m.captureActionTarget()
	if m.ActionTarget == nil || m.ActionTarget.Name != name {
		t.Fatalf("action target %+v, want %s", m.ActionTarget, name)
	}
	var ids []string
	for _, a := range m.menuActions() {
		ids = append(ids, a.id)
	}
	return ids
}

func offersBranchActions(ids []string) bool {
	return slices.Contains(ids, "switch") || slices.Contains(ids, "push") || slices.Contains(ids, "prune")
}

// In a workspace that is itself a checkout, a local refresh lists only the
// nested checkout, and syncing everything leaves the parent alone.
func TestLocalRefreshAndSyncIgnoreEnclosingCheckout(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		name := "nested checkout"
		if replaced {
			name = "replaced after discovery"
		}
		t.Run(name, func(t *testing.T) {
			w := gittest.NewWorkspace(t)
			m := newTestModel(w.Parent, "")
			var before string
			m = refreshAndSync(t, m, func(m Model) {
				if got := repoNames(m); !slices.Equal(got, []string{"nested"}) {
					t.Fatalf("listed %v, want only [nested]", got)
				}
				if replaced {
					w.ReplaceNested(t)
				}
				before = w.ParentState(t)
			})
			if after := w.ParentState(t); after != before {
				t.Errorf("sync changed the enclosing checkout\nbefore:\n%s\nafter:\n%s", before, after)
			}
			nested := repoNamed(m.Repos, "nested")
			want := git.StatusUpdated
			if replaced {
				want = git.StatusError
			}
			if nested.Status != want {
				t.Errorf("nested status %s, want %s; logs: %v", nested.Status, want, nested.Logs)
			}
			if got := offersBranchActions(actionIDs(t, m, "nested")); got == replaced {
				t.Errorf("branch actions offered = %v with replaced = %v", got, replaced)
			}
		})
	}
}

// An organization repository whose name matches an ordinary directory is
// listed, but neither its sync nor its actions can reach the parent.
func TestOrgRefreshAndSyncIgnoreEnclosingCheckout(t *testing.T) {
	w := gittest.NewWorkspace(t)
	stubOrgRefresh(t, []git.GHRepoInfo{
		{Name: "alpha", URL: w.Upstream},
		{Name: "beta", URL: w.Upstream},
		{Name: "nested", URL: w.Upstream},
	}, git.DirExists)
	scanLocalDirectoryContext = func(ctx context.Context, dir string) ([]string, error) {
		if dir != filepath.Clean(w.Parent) {
			t.Errorf("scanned %s", dir)
		}
		return git.ScanLocalDirectoryContext(ctx, dir)
	}
	var before string
	m := refreshAndSync(t, newTestModel(w.Parent, "org"), func(m Model) {
		for name, want := range map[string]bool{"alpha": false, "beta": false, "nested": true} {
			if got := offersBranchActions(actionIDs(t, m, name)); got != want {
				t.Errorf("%s: branch actions offered = %v, want %v", name, got, want)
			}
		}
		before = w.ParentState(t)
	})
	if after := w.ParentState(t); after != before {
		t.Errorf("sync changed the enclosing checkout\nbefore:\n%s\nafter:\n%s", before, after)
	}
	for name, want := range map[string]git.RepoStatus{"alpha": git.StatusError, "beta": git.StatusError, "nested": git.StatusUpdated} {
		if r := repoNamed(m.Repos, name); r == nil || r.Status != want {
			t.Errorf("%s: %+v, want status %s", name, r, want)
		}
	}
}
