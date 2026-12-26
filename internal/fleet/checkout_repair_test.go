//go:build darwin || linux

package fleet

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func localGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func runCheckoutHook(root, workspace string) ([]byte, error) {
	cmd := exec.Command("bash", "-c", checkoutRepairHook)
	cmd.Env = append(os.Environ(), "FLEETY_SHARED_WORK_ROOT="+root, "GITHUB_WORKSPACE="+workspace)
	return cmd.CombinedOutput()
}

func TestCheckoutRepairRemovesInterruptedFetchOnly(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "repo", "repo")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	localGit(t, workspace, "init", "-q")
	partial := filepath.Join(workspace, ".git", "objects", "pack", "tmp_pack_interrupted")
	outside := filepath.Join(root, "cache-must-survive")
	for _, path := range []string{partial, outside, filepath.Join(workspace, "stale-file")} {
		if err := os.WriteFile(path, []byte("preserve outside workspace"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "cache-link")); err != nil {
		t.Fatal(err)
	}
	if out, err := runCheckoutHook(root, workspace); err != nil || !strings.Contains(string(out), "no valid HEAD") {
		t.Fatalf("hook: %v\n%s", err, out)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil || len(entries) != 0 {
		t.Fatalf("workspace must exist and be empty: %v %v", entries, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("deleted shared cache through symlink: %v", err)
	}
}

func TestCheckoutRepairPreservesHealthyAndNonGitWorkspaces(t *testing.T) {
	for _, healthy := range []bool{false, true} {
		t.Run(map[bool]string{false: "non-git", true: "healthy"}[healthy], func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "repo", "repo")
			if err := os.MkdirAll(workspace, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(workspace, "sentinel")
			if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if healthy {
				localGit(t, workspace, "init", "-q")
				localGit(t, workspace, "add", "sentinel")
				localGit(t, workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
			}
			if out, err := runCheckoutHook(root, workspace); err != nil || len(out) != 0 {
				t.Fatalf("hook: %v\n%s", err, out)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
				t.Fatalf("workspace changed: %q %v", data, err)
			}
		})
	}
}

func TestCheckoutRepairRefusesOutsideAndRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	localGit(t, outside, "init", "-q")
	for _, dir := range []string{root, outside} {
		if err := os.WriteFile(filepath.Join(dir, "sentinel"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "repo", "repo")
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{root, outside, link, filepath.Join(root, "repo") + "/../../" + filepath.Base(outside)} {
		if out, err := runCheckoutHook(root, workspace); err != nil || !strings.Contains(string(out), "::warning::") {
			t.Fatalf("unsafe workspace %q must warn and exit 0: %v %s", workspace, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, ".git")); err != nil {
		t.Fatalf("outside repository changed: %v", err)
	}
	for _, dir := range []string{root, outside} {
		if data, err := os.ReadFile(filepath.Join(dir, "sentinel")); err != nil || string(data) != "keep" {
			t.Fatalf("unsafe workspace changed: %q %v", data, err)
		}
	}
}

// Keep fixture PATHs closed: a missing or broken shim must never fall through
// to a host executable. Scripts use an absolute shell and sleep path.
func hookToolPath(t *testing.T, stubs map[string]string, omitted string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"bash", "git", "timeout", "find", "rm", "grep"} {
		if name == omitted {
			continue
		}
		path := filepath.Join(dir, name)
		if script, ok := stubs[name]; ok {
			if err := os.WriteFile(path, []byte("#!/bin/bash\n"+script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
		} else {
			tool, err := exec.LookPath(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tool, path); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

func TestCheckoutRepairErrorsAreAdvisory(t *testing.T) {
	for _, tc := range []struct {
		name, omitted string
		stubs         map[string]string
		env           map[string]string
		unset         string
	}{
		{name: "empty-git-directory"},
		{name: "workspace-unset", unset: "GITHUB_WORKSPACE"},
		{name: "workspace-empty", env: map[string]string{"GITHUB_WORKSPACE": ""}},
		{name: "root-unset", unset: "FLEETY_SHARED_WORK_ROOT"},
		{name: "root-empty", env: map[string]string{"FLEETY_SHARED_WORK_ROOT": ""}},
		{name: "missing-workspace", env: map[string]string{"GITHUB_WORKSPACE": "/fleety-fixture-does-not-exist"}},
		{name: "missing-root", env: map[string]string{"FLEETY_SHARED_WORK_ROOT": "/fleety-fixture-does-not-exist"}},
		{name: "missing-git", omitted: "git"},
		{name: "missing-timeout", omitted: "timeout"},
		{name: "broken-git", stubs: map[string]string{"git": "exit 126"}},
		{name: "missing-grep", omitted: "grep"},
		{name: "sparse-checks-error", stubs: map[string]string{"git": "[[ $1 == --version || \"$*\" == *rev-parse* ]] && exit 0\nexit 128"}},
		{name: "head-exit-126", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexit 126"}},
		{name: "head-exit-127", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexit 127"}},
		{name: "head-error", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexit 128"}},
		{name: "head-signal", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nkill -TERM $$"}},
		{name: "head-timeout", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexec /bin/sleep 20"}},
		{name: "cleanup-error", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexit 1", "find": "echo 'fixture: permission denied' >&2\nexit 1"}},
		{name: "cleanup-timeout", stubs: map[string]string{"git": "[[ $1 == --version ]] && exit 0\nexit 1", "rm": "exec /bin/sleep 20"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			workspace := filepath.Join(root, "repo", "repo")
			if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(workspace, "sentinel")
			if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name != "empty-git-directory" {
				localGit(t, workspace, "init", "-q")
				localGit(t, workspace, "add", "sentinel")
				localGit(t, workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
			}
			env := map[string]string{"FLEETY_SHARED_WORK_ROOT": root, "GITHUB_WORKSPACE": workspace, "PATH": hookToolPath(t, tc.stubs, tc.omitted)}
			for key, value := range tc.env {
				env[key] = value
			}
			delete(env, tc.unset)
			cmd := exec.Command("bash", "-c", checkoutRepairHook)
			for _, pair := range os.Environ() {
				key, _, _ := strings.Cut(pair, "=")
				if key != "PATH" && key != "GITHUB_WORKSPACE" && key != "FLEETY_SHARED_WORK_ROOT" {
					cmd.Env = append(cmd.Env, pair)
				}
			}
			for key, value := range env {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			started := time.Now()
			if err := cmd.Run(); err != nil {
				t.Fatalf("failure mode must exit 0: %v\n%s", err, stderr.String())
			}
			if !strings.Contains(stderr.String(), "::warning::") {
				t.Fatalf("missing stderr warning: %s", stderr.String())
			}
			limit := time.Duration(0)
			switch tc.name {
			case "head-timeout":
				limit = 8 * time.Second
			case "cleanup-timeout":
				limit = 13 * time.Second
			}
			if limit > 0 && time.Since(started) > limit {
				t.Fatalf("timeout did not bound hook: %s > %s", time.Since(started), limit)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
				t.Fatalf("workspace changed on error: %q %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(workspace, ".git")); err != nil && tc.name != "cleanup-error" {
				t.Fatalf("Git metadata changed on error: %v", err)
			}
		})
	}
}

func TestCheckoutRepairGitdirPointersAndDanglingHEAD(t *testing.T) {
	for _, kind := range []string{"healthy-pointer", "unborn-pointer", "missing-commit"} {
		t.Run(kind, func(t *testing.T) {
			root, gitdir := t.TempDir(), filepath.Join(t.TempDir(), "metadata")
			workspace := filepath.Join(root, "repo", "repo")
			if err := os.MkdirAll(workspace, 0700); err != nil {
				t.Fatal(err)
			}
			localGit(t, workspace, "init", "-q", "--separate-git-dir", gitdir)
			file := filepath.Join(workspace, "sentinel")
			if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "healthy-pointer":
				localGit(t, workspace, "add", "sentinel")
				localGit(t, workspace, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
			case "missing-commit":
				if err := os.WriteFile(filepath.Join(gitdir, "HEAD"), []byte("ref: refs/heads/missing\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(gitdir, "refs", "heads", "missing"), []byte(strings.Repeat("1", 40)+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := runCheckoutHook(root, workspace); err != nil {
				t.Fatalf("hook must exit 0: %v %s", err, out)
			}
			_, err := os.Stat(file)
			if kind == "healthy-pointer" && err != nil || kind != "healthy-pointer" && !os.IsNotExist(err) {
				t.Fatalf("unexpected workspace preservation for %s: %v", kind, err)
			}
			if _, err := os.Stat(filepath.Join(gitdir, "HEAD")); err != nil {
				t.Fatalf("followed gitdir pointer during cleanup: %v", err)
			}
		})
	}
}

func TestCheckoutRepairTimeoutAfterGitRemovalForcesReinit(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "repo", "repo")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	localGit(t, workspace, "init", "-q")
	file := filepath.Join(workspace, "remaining-file")
	if err := os.WriteFile(file, []byte("keep on timeout"), 0600); err != nil {
		t.Fatal(err)
	}
	realTimeout, err := exec.LookPath("timeout")
	if err != nil {
		t.Fatal(err)
	}
	path := hookToolPath(t, map[string]string{
		"timeout": fmt.Sprintf("if [[ $2 == 10s ]]; then shift 2; exec %q --kill-after=1s 0.1s \"$@\"; fi\nexec %q \"$@\"", realTimeout, realTimeout),
		"find":    "exec /bin/sleep 20",
	}, "")
	cmd := exec.Command("bash", "-c", checkoutRepairHook)
	cmd.Env = []string{"PATH=" + path, "FLEETY_SHARED_WORK_ROOT=" + root, "GITHUB_WORKSPACE=" + workspace}
	started := time.Now()
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "cleanup failed or timed out") {
		t.Fatalf("timeout must warn and exit 0: %v %s", err, out)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("cleanup deadline did not bound child processes")
	}
	if _, err := os.Lstat(filepath.Join(workspace, ".git")); !os.IsNotExist(err) {
		t.Fatalf("partial cleanup retained broken Git metadata: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("fixture must time out before remaining entries are removed: %v", err)
	}
}

func TestComposeEntrypointInstallsAndRunsCheckoutHook(t *testing.T) {
	for _, sparse := range []bool{false, true} {
		t.Run(map[bool]string{false: "unborn", true: "sparse"}[sparse], func(t *testing.T) {
			testRenderedCheckoutHook(t, sparse)
		})
	}
}

func testRenderedCheckoutHook(t *testing.T, sparse bool) {
	useTempConfig(t)
	path, composeErr := defaultConfig().generateCompose()
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	data, composeErr := os.ReadFile(path)
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	// Exercise the emitted Bash after Compose's dollar unescaping, including
	// heredoc indentation, hook export, and the app's normal EXIT cleanup.
	_, script, ok := strings.Cut(string(data), "    - |\n")
	if !ok {
		t.Fatal("missing entrypoint")
	}
	script, _, _ = strings.Cut(script, "\nservices:")
	var lines []string
	for _, line := range strings.Split(script, "\n") {
		lines = append(lines, strings.TrimPrefix(line, "      "))
	}
	script = strings.ReplaceAll(strings.Join(lines, "\n"), "$$", "$")
	root, appSource := t.TempDir(), t.TempDir()
	workspace := filepath.Join(root, "repo", "repo")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if sparse {
		commitFixture(t, workspace)
		localGit(t, workspace, "sparse-checkout", "set", "--no-cone", "/keep")
	} else {
		localGit(t, workspace, "init", "-q")
	}
	fixture := "#!/bin/bash\nset -eu\ntest -x \"$ACTIONS_RUNNER_HOOK_JOB_STARTED\"\nbash \"$ACTIONS_RUNNER_HOOK_JOB_STARTED\"\ntest ! -e \"$GITHUB_WORKSPACE/.git\"\n"
	if err := os.WriteFile(filepath.Join(appSource, "run.sh"), []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, "/actions-runner/.", appSource+"/.")
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "ACTIONS_RUNNER_JITCONFIG=fixture", "FLEETY_SHARED_WORK_ROOT="+root, "GITHUB_WORKSPACE="+workspace)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("entrypoint: %v\n%s", err, out)
	}
	apps, composeErr := filepath.Glob(filepath.Join(root, ".fleety-app.*"))
	if composeErr != nil || len(apps) != 0 {
		t.Fatalf("listener app leaked: %v %v", apps, composeErr)
	}
}
