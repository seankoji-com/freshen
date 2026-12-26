//go:build darwin || linux

package fleet

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLaunchAgentRunning(t *testing.T) {
	const header = "PID\tStatus\tLabel\n"
	const name = "actions.runner.acme.mac-alpha"
	for _, tc := range []struct {
		list        string
		up, unknown bool
	}{
		{header + "42\t0\t" + name, true, false},
		{header + "42\t0\t" + name + "-other", false, false},
		{header + "-\t0\t" + name, false, true},
		{"", false, true},
		{header + "42\t0", false, true},
	} {
		up, err := launchAgentRunning(tc.list, name)
		if up != tc.up || (err != nil) != tc.unknown {
			t.Errorf("list %q: up=%v err=%v", tc.list, up, err)
		}
	}
}

func TestProvisionMacOSConfigEnvironment(t *testing.T) { testProvisionMacOS(t, false) }

func TestProvisionMacOSLeavesABusyOldNameAlone(t *testing.T) { testProvisionMacOS(t, true) }

func testProvisionMacOS(t *testing.T, oldBusy bool) {
	useTempConfig(t)
	home := filepath.Join(t.TempDir(), "home with spaces")
	t.Setenv("HOME", home)
	bin := t.TempDir()
	originalPath := bin + ":/inherited/bin"
	t.Setenv("PATH", originalPath)
	t.Setenv("FLEETY_TEST_ENV", "preserved=value")
	c := defaultConfig()
	c.Org, c.RunnerBase = "acme", t.TempDir()
	dir := filepath.Join(c.RunnerBase, "mac-alpha")
	cache := filepath.Join(c.RunnerBase, "_cache")
	orbBin := filepath.Join(home, ".orbstack", "bin")
	for _, path := range []string{dir, cache, orbBin} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("fixture archive")
	if err := os.WriteFile(filepath.Join(cache, "actions-runner-osx-arm64-1.0.tar.gz"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	round5HTTP(t, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/repos/actions/runner/releases/latest":
			return 200, fmt.Sprintf(`{"tag_name":"v1.0","body":"<!-- BEGIN SHA osx-arm64 -->%x<!-- END SHA osx-arm64 -->"}`, sha256.Sum256(data))
		case "/orgs/acme/actions/runners/registration-token":
			return 201, `{"token":"fixture"}`
		case "/orgs/acme/actions/runners":
			return 200, fmt.Sprintf(`{"total_count":1,"runners":[{"id":5,"name":"mac-alpha","status":"offline","busy":%t}]}`, oldBusy)
		case "/orgs/acme/actions/runners/5":
			deleted = append(deleted, r.Method)
			return 204, ""
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			return 500, `{}`
		}
	})
	for path, body := range map[string]string{
		filepath.Join(bin, "uname"):     "#!/bin/sh\nprintf 'arm64\\n'\n",
		filepath.Join(bin, "tar"):       "#!/bin/sh\nexit 0\n",
		filepath.Join(orbBin, "docker"): "#!/bin/sh\nprintf 'fixture docker\\n'\n",
		filepath.Join(dir, "config.sh"): `#!/bin/sh
printf '%s\n' "$PATH" "$FLEETY_TEST_ENV" "$HOME" > config-env
printf '%s\n' "$@" > config-args
docker > docker-output
`,
		filepath.Join(dir, "svc.sh"): `#!/bin/sh
SVC_NAME="actions.runner.acme.mbp-macos-alpha"
printf '%s\n' "$1" "$PATH" "$FLEETY_TEST_ENV" >> service-env
`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	err := c.provisionMacOS([]string{"alpha"}, "fixture")
	if oldBusy {
		var busy *busyRunnerError
		_, configured := os.Stat(filepath.Join(dir, "config-args"))
		if !errors.As(err, &busy) || !os.IsNotExist(configured) || len(deleted) != 0 {
			t.Fatalf("busy old-name runner touched: err=%v config=%v deleted=%v", err, configured, deleted)
		}
		return
	}
	if svc, _ := os.ReadFile(filepath.Join(dir, "svc.sh")); !strings.Contains(string(svc), `SVC_NAME="actions.runner.acme.mac-alpha"`) {
		t.Errorf("launchd label not kept: %s", svc)
	}
	if len(deleted) != 1 || deleted[0] != "DELETE" {
		t.Errorf("stale old-name entry not removed: %v", deleted)
	}
	if err != nil {
		t.Fatal(err)
	}
	wantPath := orbBin + ":/opt/homebrew/bin:/usr/local/bin:" + originalPath
	for name, want := range map[string]string{
		"config-env":    wantPath + "\npreserved=value\n" + home + "\n",
		"docker-output": "fixture docker\n",
		"config-args": strings.Join([]string{"--url", "https://github.com/acme", "--token", "fixture",
			"--name", "mbp-macos-alpha", "--labels", "self-hosted,macOS,ARM64,host-mbp",
			"--work", "_work", "--unattended", "--replace", ""}, "\n"),
		"service-env": "install\n" + originalPath + "\npreserved=value\nstart\n" + originalPath + "\npreserved=value\n",
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := os.Getenv("PATH"); got != originalPath {
		t.Errorf("parent PATH changed to %q, want %q", got, originalPath)
	}
}

func TestMacOSConfigEmptyPathEnvironment(t *testing.T) {
	for _, unset := range []bool{false, true} {
		t.Run(fmt.Sprintf("unset=%t", unset), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home with spaces")
			t.Setenv("HOME", home)
			t.Setenv("PATH", "")
			if unset {
				if err := os.Unsetenv("PATH"); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("FLEETY_TEST_ENV", "preserved=value")
			dir := t.TempDir()
			if err := runDirEnv(dir, []string{"PATH=" + macOSConfigPath()}, "/bin/sh", "-c",
				`printf '%s\n' "$PATH" "$FLEETY_TEST_ENV" "$HOME" > config-env`); err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(home, ".orbstack", "bin") + ":/opt/homebrew/bin:/usr/local/bin\npreserved=value\n" + home + "\n"
			got, err := os.ReadFile(filepath.Join(dir, "config-env"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("config-env = %q, want %q", got, want)
			}
			if path, present := os.LookupEnv("PATH"); path != "" || present == unset {
				t.Errorf("parent PATH = (%q, %t), want empty with present=%t", path, present, !unset)
			}
		})
	}
}

func TestMacOSConfigPathOmitsNonAbsoluteHome(t *testing.T) {
	cases := []struct {
		name string
		home string
		want string
	}{
		{"absolute", "/Users/runner", "/Users/runner/.orbstack/bin:/opt/homebrew/bin:/usr/local/bin:/inherited/bin"},
		{"absolute with spaces", "/Users/run ner", "/Users/run ner/.orbstack/bin:/opt/homebrew/bin:/usr/local/bin:/inherited/bin"},
		{"empty", "", "/opt/homebrew/bin:/usr/local/bin:/inherited/bin"},
		{"relative", "relative/home", "/opt/homebrew/bin:/usr/local/bin:/inherited/bin"},
		{"dot", ".", "/opt/homebrew/bin:/usr/local/bin:/inherited/bin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			t.Setenv("PATH", "/inherited/bin")
			got := macOSConfigPath()
			if got != tc.want {
				t.Fatalf("macOSConfigPath() = %q, want %q", got, tc.want)
			}
			for _, part := range strings.Split(got, string(os.PathListSeparator)) {
				if part == "" || !filepath.IsAbs(part) {
					t.Fatalf("macOSConfigPath() = %q contains non-absolute entry %q", got, part)
				}
			}
		})
	}
}

func TestMacOSConfigEmptyHomeEnvironment(t *testing.T) {
	// An unset or empty HOME must never hand config.sh a relative PATH entry,
	// which would silently drop OrbStack docker from the recorded service PATH.
	for _, unset := range []bool{false, true} {
		t.Run(fmt.Sprintf("unset=%t", unset), func(t *testing.T) {
			t.Setenv("HOME", "")
			t.Setenv("PATH", "")
			if unset {
				if err := os.Unsetenv("HOME"); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("FLEETY_TEST_ENV", "preserved=value")
			dir := t.TempDir()
			if err := runDirEnv(dir, []string{"PATH=" + macOSConfigPath()}, "/bin/sh", "-c",
				`printf '%s\n' "$PATH" "$FLEETY_TEST_ENV" > config-env`); err != nil {
				t.Fatal(err)
			}
			want := "/opt/homebrew/bin:/usr/local/bin\npreserved=value\n"
			got, err := os.ReadFile(filepath.Join(dir, "config-env"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("config-env = %q, want %q", got, want)
			}
			if home, present := os.LookupEnv("HOME"); home != "" || present == unset {
				t.Errorf("parent HOME = (%q, %t), want empty with present=%t", home, present, !unset)
			}
		})
	}
}

func TestComposeServices(t *testing.T) {
	c := defaultConfig()
	got := c.composeServices([]string{"alpha", "beta"})
	want := []string{"github-runner-mbp-alpha", "github-runner-mbp-beta"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("composeServices = %v, want %v", got, want)
	}
	if got := c.composeServices(nil); len(got) != 0 {
		t.Errorf("composeServices(nil) = %v, want empty", got)
	}
}

func TestParseAccessToken(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"present", "PATH=/usr/bin\nACCESS_TOKEN=gho_abc\nLANG=en_US.UTF-8\n", "gho_abc", true},
		{"present last, no trailing newline", "LANG=C\nACCESS_TOKEN=gho_xyz", "gho_xyz", true},
		{"absent", "PATH=/usr/bin\nLANG=C\n", "", false},
		{"empty value", "ACCESS_TOKEN=\n", "", true},
		{"prefix of another var is not a match", "MY_ACCESS_TOKEN=nope\n", "", false},
	}
	for _, tc := range cases {
		got, ok := parseAccessToken(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: parseAccessToken = (%q,%v), want (%q,%v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestValidateCount(t *testing.T) {
	c := defaultConfig() // MaxTotal 10
	cases := []struct {
		mode  string
		count int
		ok    bool
	}{
		{"linux", 0, true},
		{"linux", 8, true},
		{"linux", 10, true},
		{"linux", 11, false},
		{"linux", -1, false},
		{"macos", 0, true},
		{"macos", 10, true},
		{"macos", 11, false},
		{"macos", -3, false},
	}
	for _, tc := range cases {
		err := c.validateCount(tc.mode, tc.count)
		if tc.ok && err != nil {
			t.Errorf("validateCount(%s,%d) = %v, want nil", tc.mode, tc.count, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("validateCount(%s,%d) = nil, want error", tc.mode, tc.count)
		}
	}
}

func TestPoolDiff(t *testing.T) {
	cases := []struct {
		name        string
		wanted, run []string
		wantMissing []string
		wantExcess  []string
		wantRunning []string // letters whose outcome is "already running"
	}{
		{
			name:        "some wanted missing",
			wanted:      []string{"alpha", "beta", "gamma"},
			run:         []string{"alpha"},
			wantMissing: []string{"beta", "gamma"},
			wantRunning: []string{"alpha"},
		},
		{
			name:        "excess running gets torn down",
			wanted:      []string{"alpha"},
			run:         []string{"alpha", "beta", "gamma"},
			wantExcess:  []string{"beta", "gamma"},
			wantRunning: []string{"alpha"},
		},
		{
			name:        "nothing running",
			wanted:      []string{"alpha", "beta"},
			run:         nil,
			wantMissing: []string{"alpha", "beta"},
		},
		{
			name:        "already at target",
			wanted:      []string{"alpha", "beta"},
			run:         []string{"beta", "alpha"}, // order of running doesn't matter
			wantRunning: []string{"alpha", "beta"},
		},
		{
			name:       "empty wanted tears everything down",
			wanted:     nil,
			run:        []string{"alpha", "beta"},
			wantExcess: []string{"alpha", "beta"},
		},
		{
			name:        "no overlap",
			wanted:      []string{"gamma"},
			run:         []string{"alpha", "beta"},
			wantMissing: []string{"gamma"},
			wantExcess:  []string{"alpha", "beta"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			missing, excess, outcomes := poolDiff(tc.wanted, tc.run)
			if !reflect.DeepEqual(missing, tc.wantMissing) {
				t.Errorf("missing = %v, want %v", missing, tc.wantMissing)
			}
			if !reflect.DeepEqual(excess, tc.wantExcess) {
				t.Errorf("excess = %v, want %v", excess, tc.wantExcess)
			}
			for _, l := range tc.wantRunning {
				if outcomes[l] != "already running" {
					t.Errorf("outcomes[%s] = %q, want %q", l, outcomes[l], "already running")
				}
			}
			for _, l := range tc.wantMissing {
				if _, ok := outcomes[l]; ok {
					t.Errorf("outcomes unexpectedly set for missing %s", l)
				}
			}
			for _, l := range tc.wantExcess {
				if _, ok := outcomes[l]; ok {
					t.Errorf("outcomes unexpectedly set for excess %s", l)
				}
			}
		})
	}
}

func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "exists")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !fileExists(p) {
		t.Errorf("fileExists(%s) = false", p)
	}
	if fileExists(filepath.Join(dir, "missing")) {
		t.Error("fileExists(missing) = true")
	}
}

func TestReconcileValidationBeforeWork(t *testing.T) {
	c := defaultConfig()
	// count beyond max must fail before any exec/network happens.
	if _, err := c.reconcile("linux", 99, "unused-token"); err == nil {
		t.Error("reconcile with count 99 should fail validation")
	}
}
