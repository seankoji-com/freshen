//go:build darwin || linux

package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// commitFixture creates a repository with two committed files, "keep" and
// "other", isolated from the host's Git configuration.
func commitFixture(t *testing.T, workspace string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	localGit(t, workspace, "init", "-q")
	for _, name := range []string{"keep", "other"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	localGit(t, workspace, "add", "keep", "other")
	localGit(t, workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
}

func TestCheckoutRepairResetsSparseAndPartialCheckouts(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		setup        [][]string
	}{
		{"sparse", "sparse checkout enabled", [][]string{{"sparse-checkout", "set", "--no-cone", "/keep"}}},
		// The repository config says true while the worktree file says false.
		{"hidden-sparse", "sparse checkout enabled", [][]string{{"sparse-checkout", "disable"}, {"config", "--file", ".git/config", "core.sparseCheckout", "true"}}},
		{"skip-worktree", "skip-worktree entries", [][]string{{"update-index", "--skip-worktree", "other"}}},
		{"promisor", "partial clone", [][]string{{"config", "remote.origin.promisor", "true"}}},
		{"partial-filter", "partial clone", [][]string{{"config", "remote.origin.partialclonefilter", "blob:none"}}},
		{"partial-extension", "partial clone", [][]string{{"config", "core.repositoryformatversion", "1"}, {"config", "extensions.partialClone", "origin"}}},
		{"orphaned-promisor-pack", "partial clone", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "repo", "repo")
			commitFixture(t, workspace)
			if tc.setup == nil {
				pack := filepath.Join(workspace, ".git", "objects", "pack", "pack-fixture.promisor")
				if err := os.WriteFile(pack, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			sibling := filepath.Join(root, "other", "other")
			commitFixture(t, sibling)
			localGit(t, sibling, "sparse-checkout", "set", "--no-cone", "/keep")
			for _, args := range tc.setup {
				localGit(t, workspace, args...)
			}
			out, err := runCheckoutHook(root, workspace)
			if err != nil || !strings.Contains(string(out), tc.reason) {
				t.Fatalf("hook: %v\n%s", err, out)
			}
			entries, err := os.ReadDir(workspace)
			if err != nil || len(entries) != 0 {
				t.Fatalf("workspace must exist and be empty: %v %v", entries, err)
			}
			if _, err := os.Stat(filepath.Join(sibling, ".git")); err != nil {
				t.Fatalf("sibling repository changed: %v", err)
			}
		})
	}
}

func TestCheckoutRepairPreservesCheckoutAfterSparseDisable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup [][]string
	}{
		// What every actions/checkout run does; creates config.worktree.
		{"disable", [][]string{{"sparse-checkout", "disable"}}},
		{"promisor-false", [][]string{{"sparse-checkout", "disable"}, {"config", "remote.origin.promisor", "false"}}},
		{"promisor-off", [][]string{{"sparse-checkout", "disable"}, {"config", "remote.origin.promisor", "Off"}}},
		// Leaves info/sparse-checkout behind with every file present.
		{"sparse-then-disable", [][]string{{"sparse-checkout", "set", "--no-cone", "/keep"}, {"sparse-checkout", "disable"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "repo", "repo")
			commitFixture(t, workspace)
			for _, args := range tc.setup {
				localGit(t, workspace, args...)
			}
			if _, err := os.Stat(filepath.Join(workspace, ".git", "config.worktree")); err != nil {
				t.Fatalf("fixture lacks config.worktree: %v", err)
			}
			if out, err := runCheckoutHook(root, workspace); err != nil || len(out) != 0 {
				t.Fatalf("hook: %v\n%s", err, out)
			}
			for _, name := range []string{".git", "keep", "other"} {
				if _, err := os.Stat(filepath.Join(workspace, name)); err != nil {
					t.Fatalf("healthy workspace changed: %v", err)
				}
			}
		})
	}
}

// A broken checkout fails the job only if its Git metadata survives cleanup.
func TestCheckoutRepairSparseCleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		name, broken string
		wantExit     int
	}{
		{"git-metadata-remains", "rm", 1},
		{"git-metadata-removal-times-out", "rm", 1},
		{"only-files-remain", "find", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "repo", "repo")
			commitFixture(t, workspace)
			localGit(t, workspace, "sparse-checkout", "set", "--no-cone", "/keep")
			stub := "exit 1"
			if strings.HasSuffix(tc.name, "times-out") {
				stub = "exec /bin/sleep 20"
			}
			cmd := exec.Command("bash", "-c", checkoutRepairHook)
			cmd.Env = append(os.Environ(), "FLEETY_SHARED_WORK_ROOT="+root, "GITHUB_WORKSPACE="+workspace,
				"PATH="+hookToolPath(t, map[string]string{tc.broken: stub}, ""))
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.wantExit {
				t.Fatalf("exit: want %d, got %v\n%s", tc.wantExit, err, out)
			}
			if got := strings.Contains(string(out), "::error::"); got != (tc.wantExit == 1) {
				t.Fatalf("unexpected error annotation: %s", out)
			}
		})
	}
}
