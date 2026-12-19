//go:build darwin || linux

package fleet

import (
	"os"
	"strings"
	"testing"
)

func TestComposeKeepsCredentialsOutOfGeneratedFile(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Org = "test-org"
	c.token = "fixture-secret-must-not-persist"
	c.CPUS = "2.5"
	c.MemLimit = "4g"
	path, err := c.generateCompose()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if strings.Contains(body, c.token) {
		t.Fatal("OAuth token persisted")
	}
	for _, want := range []string{`restart: "no"`, "exec ./run.sh --jitconfig", "cpus: 2.5", "mem_limit: 4g", "memswap_limit: 4g", "image: alpine:3.24"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// JIT only: no long-lived GitHub credential may be wired into a runner.
	for _, banned := range []string{"ACCESS_TOKEN", "RUNNER_TOKEN"} {
		if strings.Contains(body, banned) {
			t.Errorf("compose still contains %q", banned)
		}
	}
	for _, letter := range Letters {
		if strings.Count(body, "  github-runner-mbp-"+letter+":") != 1 {
			t.Errorf("runner %s missing or duplicated", letter)
		}
		if strings.Count(body, "ACTIONS_RUNNER_JITCONFIG: ${"+jitEnvVar(letter)+":-}") != 1 {
			t.Errorf("runner %s JIT config variable missing or duplicated", letter)
		}
		if strings.Count(body, "  runner_workdir_"+letter+":") != 1 {
			t.Errorf("volume %s missing or duplicated", letter)
		}
	}
}

func TestComposeReportsBlockedConfigDirectory(t *testing.T) {
	useTempConfig(t)
	if err := os.WriteFile(configDir(), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if path, err := defaultConfig().generateCompose(); err == nil || path != "" {
		t.Fatalf("path=%q err=%v", path, err)
	}
	data, err := os.ReadFile(configDir())
	if err != nil || string(data) != "preserve" {
		t.Fatalf("existing file modified: %q %v", data, err)
	}
}

func TestComposeFileAndDirAreOwnerOnly(t *testing.T) {
	useTempConfig(t)
	// An install that predates the tightening has a world-readable file and dir.
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(composePath(), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := defaultConfig().generateCompose()
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, configDir(): 0o700} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s mode=%o want=%o", p, got, want)
		}
	}
}

// Healthy installs never regenerate the compose file, so the refresh itself
// must tighten the modes an older version left behind.
func TestRefreshTightensExistingConfigPerms(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(composePath(), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.Org = "acme" // LinuxCount 0: refresh returns early, after the migration
	if err := cmdRefresh(c, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{composePath(): 0o600, configDir(): 0o700} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s mode=%o want=%o", p, got, want)
		}
	}
}
