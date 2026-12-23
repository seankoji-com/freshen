package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seankoji-com/freshen/internal/gittest"
)

// Only the root of a working tree is a checkout. Git answers "inside a work
// tree" for every directory below one too, and for a directory whose own .git
// it cannot use, where acting would change the enclosing checkout.
func TestReadIsGitRepoAcceptsOnlyRoots(t *testing.T) {
	w := gittest.NewWorkspace(t)
	gittest.Git(t, w.Parent, "worktree", "add", "-b", "side", filepath.Join(w.Parent, "worktree"))
	gittest.Git(t, w.Parent, "-c", "protocol.file.allow=always", "submodule", "add", w.Upstream, "submodule")
	gittest.Git(t, w.Parent, "init", "--bare", filepath.Join(w.Parent, "bare"))
	if err := os.MkdirAll(filepath.Join(w.Parent, "broken", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		dir     string
		want    bool
		wantErr string
	}{
		{dir: ".", want: true},
		{dir: "nested", want: true},
		{dir: "worktree", want: true},
		{dir: "submodule", want: true},
		{dir: "alpha"},
		{dir: "beta"},
		{dir: "bare"},
		{dir: "nested/alpha"},
		{dir: "worktree/alpha"},
		{dir: "broken", wantErr: "not treat"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			path := filepath.Join(w.Parent, tc.dir)
			got, err := readIsGitRepo(context.Background(), path)
			if got != tc.want || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("readIsGitRepo = %v, %v; want %v, error %q", got, err, tc.want, tc.wantErr)
			}
			if IsGitRepo(path) != tc.want {
				t.Fatalf("IsGitRepo = %v, want %v", !tc.want, tc.want)
			}
			checkout, err := ReadLocalCheckout(context.Background(), path)
			if checkout.IsRepo != tc.want || (err == nil) != (tc.wantErr == "") {
				t.Fatalf("ReadLocalCheckout = %+v, %v; want IsRepo %v", checkout, err, tc.want)
			}
		})
	}
}

// A workspace reached through a symlink still finds its checkouts, and a link
// to an ordinary directory is still not one.
func TestReadIsGitRepoFollowsLinkedWorkspace(t *testing.T) {
	w := gittest.NewWorkspace(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(w.Parent, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for dir, want := range map[string]bool{"nested": true, "alpha": false} {
		if got, err := readIsGitRepo(context.Background(), filepath.Join(link, dir)); got != want || err != nil {
			t.Errorf("%s = %v, %v; want %v", dir, got, err, want)
		}
	}
}

// Whatever a sync is pointed at, it never changes the enclosing checkout: it
// neither syncs it nor clones into it, and it reports none of its state.
func TestSyncNeverTouchesEnclosingCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, dir, status string
		prepare           func(t *testing.T, w *gittest.Workspace)
	}{
		{name: "directory with files", dir: "alpha", status: "Not a checkout"},
		{name: "empty directory", dir: "beta", status: "Not a checkout"},
		{name: "checkout replaced after discovery", dir: "nested", status: "Not a checkout", prepare: func(t *testing.T, w *gittest.Workspace) {
			if !IsGitRepo(w.Nested) {
				t.Fatal("nested checkout not discovered")
			}
			w.ReplaceNested(t)
		}},
		{name: "unusable .git", dir: "beta", status: "Read Err", prepare: func(t *testing.T, w *gittest.Workspace) {
			if err := os.Mkdir(filepath.Join(w.Parent, "beta", ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := gittest.NewWorkspace(t)
			if tc.prepare != nil {
				tc.prepare(t, w)
			}
			gittest.Git(t, w.Parent, "fetch", "--quiet") // Parent now has divergence to leak.
			before := w.ParentState(t)

			item := &RepoItem{Name: tc.dir, Path: filepath.Join(w.Parent, tc.dir), URL: w.Upstream, Logs: []string{}}
			SyncRepository(context.Background(), item, nil, false)

			if after := w.ParentState(t); after != before {
				t.Errorf("sync changed the enclosing checkout\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if item.Status != StatusError || item.StatusMsg != tc.status {
				t.Errorf("status %s %q, want ERROR %q; logs: %v", item.Status, item.StatusMsg, tc.status, item.Logs)
			}
			if item.HasUpstream || item.Behind != 0 || item.CurrentBranch != "" {
				t.Errorf("item carries the enclosing checkout's state: %+v", item)
			}
			if tc.status == "Not a checkout" && !item.CheckoutUnknown {
				t.Error("branch actions stay available on a directory that is not a checkout")
			}
		})
	}
}

// checkActionRefused runs action on a checkout that was replaced after
// discovery, by an ordinary directory and by one whose .git git cannot use.
// The parent is on a feature branch with local edits and a stale branch, so a
// switch, push or prune that reached it would show.
func checkActionRefused(t *testing.T, action func(context.Context, *RepoItem) error) {
	t.Helper()
	for _, brokenGit := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken .git=%v", brokenGit), func(t *testing.T) {
			w := gittest.NewWorkspace(t)
			withFakeGHDefaultBranch(t, func(string) (string, error) { return "main", nil })
			gittest.Git(t, w.Parent, "branch", "stale")
			gittest.Git(t, w.Parent, "checkout", "-b", "feature")
			w.ReplaceNested(t)
			if brokenGit {
				if err := os.Mkdir(filepath.Join(w.Nested, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			before := w.ParentState(t)

			item := &RepoItem{Name: "nested", Path: w.Nested, CurrentBranch: "feature", OriginalBranch: "feature", DefaultBranch: "main"}
			err := action(context.Background(), item)

			if after := w.ParentState(t); after != before {
				t.Errorf("the action changed the enclosing checkout\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Errorf("action returned %v, want a refusal", err)
			}
			if !brokenGit && !item.CheckoutUnknown {
				t.Error("branch actions stay available on a directory that is not a checkout")
			}
		})
	}
}

func TestSwitchNeverTouchesEnclosingCheckout(t *testing.T) {
	checkActionRefused(t, func(ctx context.Context, item *RepoItem) error { return SwitchBranch(ctx, item, "main") })
}

func TestPushNeverTouchesEnclosingCheckout(t *testing.T) {
	checkActionRefused(t, CommitPushPRAndSwitchDefault)
}

func TestPruneNeverTouchesEnclosingCheckout(t *testing.T) {
	checkActionRefused(t, func(ctx context.Context, item *RepoItem) error {
		_, err := PruneBranchesAndWorktrees(ctx, item)
		return err
	})
}
