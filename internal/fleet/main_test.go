//go:build darwin || linux

package fleet

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunUnknownFlag(t *testing.T) {
	err := run([]string{"--wat"})
	if err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("run([--wat]) err = %v, want unknown-flag error", err)
	}
}

func TestRunFlagRequiresValue(t *testing.T) {
	for _, args := range [][]string{{"--labels"}, {"--org"}} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "requires a value") {
			t.Errorf("run(%v) err = %v, want requires-a-value error", args, err)
		}
	}
}

func TestRunBareCountFailsWithoutClientID(t *testing.T) {
	useTempConfig(t) // deterministic: no fleet.conf, no client id anywhere
	err := run([]string{"5"})
	if err == nil || !strings.Contains(err.Error(), "GITHUB_CLIENT_ID") {
		t.Fatalf("run([5]) err = %v, want missing-client-id error", err)
	}
}

func TestRunCountParsingErrors(t *testing.T) {
	useTempConfig(t)
	for _, args := range [][]string{{"1", "2", "3"}, {"abc"}, {"1", "abc"}} {
		if err := run(args); err == nil {
			t.Errorf("run(%v) expected an error", args)
		}
	}
}

func TestIsCommand(t *testing.T) {
	for _, s := range []string{"setup", "status", "config", "login", "refresh"} {
		if !isCommand(s) {
			t.Errorf("isCommand(%q) = false", s)
		}
	}
	for _, s := range []string{"", "5", "foo", "help", "configs"} {
		if isCommand(s) {
			t.Errorf("isCommand(%q) = true", s)
		}
	}
}

func TestCmdRefreshRequiresDockerOnPath(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Org = "seankoji-com"
	c.LinuxCount = 1
	// An empty PATH must fail loudly, not silently inspect nothing and report
	// "nothing to do" — the 2026-09-12 recurrence happened exactly this way
	// (launchd's PATH lacked OrbStack's docker).
	t.Setenv("PATH", "")
	err := cmdRefresh(c, nil)
	if err == nil || !strings.Contains(err.Error(), "docker not found") {
		t.Fatalf("cmdRefresh err = %v, want docker-not-found error", err)
	}
}

// A stopped Docker daemon must fail before any GitHub call: otherwise every
// container reads as missing and each scheduled run mints unusable JIT runners.
func TestCmdRefreshRequiresReachableDaemon(t *testing.T) {
	useTempConfig(t)
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, "printf '%s\\n' \"$*\" >> \"$DOCKER_ARGS\"\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	c := defaultConfig()
	c.Org = "seankoji-com"
	c.LinuxCount = 1
	err := cmdRefresh(c, nil)
	if err == nil || !strings.Contains(err.Error(), "docker daemon not reachable") {
		t.Fatalf("cmdRefresh err = %v, want daemon-not-reachable error", err)
	}
	calls, _ := os.ReadFile(capture)
	if strings.TrimSpace(string(calls)) != "info --format {{.ServerVersion}}" {
		t.Fatalf("docker calls = %q, want only the daemon check", calls)
	}
}

func TestCmdRefreshRequiresOrg(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig() // no org
	// Must fail before any docker/auth work, so the scheduled job reports a
	// config problem instead of silently doing nothing.
	err := cmdRefresh(c, nil)
	if err == nil || !strings.Contains(err.Error(), "ORG is not set") {
		t.Fatalf("cmdRefresh err = %v, want ORG-not-set error", err)
	}
}

func TestParseCountsAndApplyErrors(t *testing.T) {
	c := defaultConfig()
	if err := parseCountsAndApply(c, []string{"1", "2", "3"}); err == nil ||
		!strings.Contains(err.Error(), "expected 1-2 counts") {
		t.Errorf("too many counts err = %v", err)
	}
	if err := parseCountsAndApply(c, []string{"abc"}); err == nil ||
		!strings.Contains(err.Error(), "linux count must be a number") {
		t.Errorf("non-numeric linux err = %v", err)
	}
	if err := parseCountsAndApply(c, []string{"1", "xyz"}); err == nil ||
		!strings.Contains(err.Error(), "macos count must be a number") {
		t.Errorf("non-numeric macos err = %v", err)
	}
}

func TestParseCountsAndApplyAppliesBeforeAuth(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	// Auth (resolveToken) fails first without a client id, but the counts must
	// already be recorded on the config before that point.
	err := parseCountsAndApply(c, []string{"5", "2"})
	if err == nil || !strings.Contains(err.Error(), "GITHUB_CLIENT_ID") {
		t.Fatalf("err = %v, want missing-client-id error", err)
	}
	if c.LinuxCount != 5 || c.MacCount != 2 {
		t.Errorf("counts not applied: linux=%d macos=%d", c.LinuxCount, c.MacCount)
	}
}

func TestCmdConfigSetPersists(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()

	if err := cmdConfig(c, []string{"set", "ORG=seankoji-com", "LINUX_COUNT=5", "MAX_COUNT_TOTAL=12"}); err != nil {
		t.Fatalf("cmdConfig set: %v", err)
	}
	if c.Org != "seankoji-com" || c.LinuxCount != 5 || c.MaxTotal != 12 {
		t.Errorf("config not updated: %+v", c)
	}
	data, err := os.ReadFile(filepath.Join(configDir(), "fleety.conf"))
	if err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	for _, want := range []string{"ORG=seankoji-com", "LINUX_COUNT=5", "MAX_COUNT_TOTAL=12"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("config file missing %q:\n%s", want, data)
		}
	}
}

func TestCmdConfigSetErrors(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"set", "LINUX_COUNT=abc"}, "must be an integer"},
		{[]string{"set", "NOPE=1"}, "unknown config key"},
		{[]string{"set", "ORG"}, "expects k=v"},
	}
	for _, tc := range cases {
		if err := cmdConfig(c, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("cmdConfig(%v) err = %v, want containing %q", tc.args, err, tc.want)
		}
	}
}

func TestConfigSetKeys(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	c := defaultConfig()

	checks := []struct {
		key, val string
		check    func(*Config) bool
	}{
		{"ORG", "acme", func(c *Config) bool { return c.Org == "acme" }},
		{"LINUX_COUNT", "3", func(c *Config) bool { return c.LinuxCount == 3 }},
		{"MACOS_COUNT", "4", func(c *Config) bool { return c.MacCount == 4 }},
		{"EXTRA_LABELS", "gpu", func(c *Config) bool { return c.ExtraLabels == "gpu" }},
		{"GITHUB_CLIENT_ID", "Iv1.abc", func(c *Config) bool { return c.ClientID == "Iv1.abc" }},
		{"RUNNER_BASE", "~/r", func(c *Config) bool { return c.RunnerBase == "/home/tester/r" }},
		{"CPUS", "2.5", func(c *Config) bool { return c.CPUS == "2.5" }},
		{"MEM_LIMIT", "6g", func(c *Config) bool { return c.MemLimit == "6g" }},
		{"MAX_COUNT_TOTAL", "12", func(c *Config) bool { return c.MaxTotal == 12 }},
		{"IMAGE", "img:1", func(c *Config) bool { return c.Image == "img:1" }},
	}
	for _, tc := range checks {
		if err := c.set(tc.key, tc.val); err != nil {
			t.Errorf("set(%s=%s): %v", tc.key, tc.val, err)
			continue
		}
		if !tc.check(c) {
			t.Errorf("set(%s=%s) did not take effect: %+v", tc.key, tc.val, c)
		}
	}

	for _, tc := range []struct{ key, val string }{
		{"LINUX_COUNT", "x"},
		{"MACOS_COUNT", "x"},
		{"MAX_COUNT_TOTAL", "x"},
	} {
		if err := c.set(tc.key, tc.val); err == nil {
			t.Errorf("set(%s=%s) should fail on non-integer", tc.key, tc.val)
		}
	}
	// The per-pool maxima are gone: setting one must point at the replacement
	// rather than silently ignore it.
	for _, key := range []string{"MAX_COUNT_LINUX", "MAX_COUNT_MACOS"} {
		if err := c.set(key, "8"); err == nil || !strings.Contains(err.Error(), "MAX_COUNT_TOTAL") {
			t.Errorf("set(%s) err = %v, want a MAX_COUNT_TOTAL replacement error", key, err)
		}
	}
	// The shared budget must cover the pair already configured.
	if err := c.set("MAX_COUNT_TOTAL", "6"); err == nil {
		t.Errorf("set(MAX_COUNT_TOTAL=6) accepted with LINUX_COUNT=%d MACOS_COUNT=%d", c.LinuxCount, c.MacCount)
	}
	if err := c.set("LINUX_COUNT", "9"); err == nil {
		t.Errorf("set(LINUX_COUNT=9) accepted alongside MACOS_COUNT=%d under MAX_COUNT_TOTAL=%d", c.MacCount, c.MaxTotal)
	}
	if err := c.set("NO_SUCH_KEY", "1"); err == nil {
		t.Error("set(unknown key) should fail")
	}
}

func TestContainsStr(t *testing.T) {
	list := []string{"alpha", "beta"}
	if !containsStr(list, "alpha") {
		t.Error("containsStr missing existing element")
	}
	if containsStr(list, "gamma") || containsStr(nil, "x") {
		t.Error("containsStr false positive")
	}
}

func TestRenderPool(t *testing.T) {
	res := &ReconcileResult{Outcomes: map[string]string{
		"alpha": "created",
		"beta":  "already running",
		"zeta":  "torn down", // excess: running but no longer wanted
	}}

	// Capture stderr output from renderPool (non-TTY: plain text fallback).
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	renderPool([]string{"alpha", "beta"}, res)
	os.Stderr = old
	_ = w.Close()
	out, _ := io.ReadAll(r)
	got := string(out)

	for _, want := range []string{"alpha", "created", "beta", "already running", "zeta", "torn down"} {
		if !strings.Contains(got, want) {
			t.Errorf("renderPool output missing %q:\n%s", want, got)
		}
	}

	// Empty or nil results produce no output and never panic.
	r2, w2, _ := os.Pipe()
	os.Stderr = w2
	renderPool(Letters[:3], &ReconcileResult{Outcomes: map[string]string{}})
	renderPool(Letters[:3], nil)
	os.Stderr = old
	_ = w2.Close()
	out2, _ := io.ReadAll(r2)
	if len(out2) != 0 {
		t.Errorf("empty/nil result wrote %q", out2)
	}
}

// writeConf saves a fleety.conf for org acme with the given LINUX_COUNT and
// returns a reload that reads it back, as run() builds one.
func writeConf(t *testing.T, linux int) func() (*Config, error) {
	t.Helper()
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = linux
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	return load
}

// refreshDockerStub records each docker call in $DOCKER_ARGS. A runner whose
// letter is listed in $RUNNING is up; any other has exited and stays exited
// after compose up, so it reads as a failed start.
const refreshDockerStub = `printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$1" in
  info) echo 27.0.0;;
  inspect)
    letter=${4#github-runner-mbp-}
    case " $RUNNING " in *" $letter "*) up=1;; *) up=;; esac
    case "$3" in
      *State*) if [ -n "$up" ]; then echo "running cid-$letter"; else echo "exited cid-$letter"; fi;;
      *Image*) echo "$CONFIGURED_IMAGE";;
      *) echo PATH=/usr/bin;;
    esac;;
  ps)
    letter=${3#name=^github-runner-mbp-}
    letter=${letter%$}
    case " $RUNNING " in *" $letter "*) echo "github-runner-mbp-$letter";; esac;;
esac
exit 0
`

func refreshStub(t *testing.T, running string) (calls string) {
	t.Helper()
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	calls = filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", calls)
	t.Setenv("RUNNING", running)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	stubDocker(t, refreshDockerStub)
	return calls
}

// The backstop re-reads fleety.conf under fleet.lock: a count lowered after
// this run loaded its config must not bring the torn-down runner back.
func TestRefreshRereadsCountUnderFleetLock(t *testing.T) {
	calls := refreshStub(t, "alpha")
	reload := writeConf(t, 1)
	c := defaultConfig() // loaded before `fleety 1` lowered the count
	c.Org = "acme"
	c.LinuxCount = 2
	if err := cmdRefresh(c, reload); err != nil {
		t.Fatal(err)
	}
	if text := readCalls(calls); strings.Contains(text, "mbp-beta") || strings.Contains(text, "compose") {
		t.Fatalf("refresh acted on beta after LINUX_COUNT dropped to 1:\n%s", text)
	}
}

// A runner the live supervisor is backing off is left to it: the backstop
// must not mint the registration the backoff is holding back.
func TestRefreshLeavesSupervisorBackoffAlone(t *testing.T) {
	calls := refreshStub(t, "alpha")
	reload := writeConf(t, 2)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Minute).Unix()
	if err := os.WriteFile(supervisorBackoffPath(), []byte("beta "+strconv.FormatInt(until, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := reload()
	if err := cmdRefresh(c, reload); err != nil {
		t.Fatal(err)
	}
	// The inventory may read beta's state; nothing else may touch it.
	for _, line := range strings.Split(readCalls(calls), "\n") {
		if strings.Contains(line, "mbp-beta") && !strings.HasPrefix(line, "inspect --format {{.State.Status}} {{.Id}} ") {
			t.Fatalf("refresh touched beta while the supervisor was backing it off:\n%s", readCalls(calls))
		}
	}

	// An expired entry, or one from a supervisor that is not live, is ignored.
	if err := os.WriteFile(supervisorBackoffPath(), []byte("beta 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := supervisorBackoff(time.Now()); len(got) != 0 {
		t.Fatalf("expired backoff still honoured: %v", got)
	}
}

// A runner that does not stay up after compose up fails the refresh, so the
// scheduled job's exit status and log say so. Housekeeping runs only after
// the runners were checked.
func TestRefreshReportsRunnersThatFailedToStart(t *testing.T) {
	calls := refreshStub(t, "alpha")
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	c.token = "tok"
	err := cmdRefresh(c, nil)
	if err == nil || !strings.Contains(err.Error(), "did not stay up") || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("err=%v, want a failed-start error naming beta", err)
	}
	text := readCalls(calls)
	check := strings.Index(text, "ps --filter name=^github-runner-mbp-beta$")
	prune := strings.Index(text, "up -d docker-prune")
	if check < 0 || prune < check {
		t.Fatalf("housekeeping ran before the runner check:\n%s", text)
	}
}

// SIGTERM (launchd unloading the job) cancels the run instead of killing the
// process: running docker commands and their children are killed and reaped,
// and only then is fleet.lock released.
func TestRefreshSIGTERMStopsChildrenAndReleasesLock(t *testing.T) {
	useTempConfig(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("CHILD_PID", pidFile)
	stubDocker(t, `case "$1" in info) exit 0;; esac
/bin/sleep 30 &
echo $! > "$CHILD_PID"
wait
`)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 1
	done := make(chan error, 1)
	go func() { done <- cmdRefresh(c, nil) }()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatal("docker stub never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "interrupted by a signal") {
			t.Fatalf("err=%v, want an interrupted error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh kept running after SIGTERM")
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("docker's child %d outlived the refresh", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatalf("fleet.lock still held after SIGTERM: %v", err)
	}
	unlock()
}

// `fleety <n>` records the new count in fleety.conf under fleet.lock before
// tearing anything down, so the supervisor and refresh, which re-read it
// under the same lock, do not recreate the runners it removes. Flag overrides
// for this run stay out of the file.
func TestApplyCountsSavesCountBeforeTeardown(t *testing.T) {
	useTempConfig(t)
	t.Setenv("HOME", t.TempDir()) // RUNNER_BASE defaults under $HOME; keep teardown off real runner dirs
	reload := writeConf(t, 3)
	snapshot := filepath.Join(t.TempDir(), "conf-at-teardown")
	t.Setenv("CONF", configPath())
	t.Setenv("SNAPSHOT", snapshot)
	stubDocker(t, `case "$*" in
  *" stop "*) [ -f "$SNAPSHOT" ] || /bin/cp "$CONF" "$SNAPSHOT";;
  "ps --filter name=^github-runner-mbp-alpha$"*|"ps --filter name=^github-runner-mbp-beta$"*|"ps --filter name=^github-runner-mbp-gamma$"*)
    n=${3#name=^}; echo "${n%$}";;
esac
exit 0
`)
	old := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"total_count":0,"runners":[]}`)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	c, _ := reload()
	c.token = "tok"
	c.ExtraLabels = "from-a-flag"
	if err := parseCountsAndApply(c, []string{"1"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatalf("no teardown happened: %v", err)
	}
	if !strings.Contains(string(b), "LINUX_COUNT=1\n") || !strings.Contains(string(b), "MACOS_COUNT=0\n") {
		t.Fatalf("fleety.conf at teardown:\n%s\nwant LINUX_COUNT=1 already saved", b)
	}
	if strings.Contains(string(b), "from-a-flag") {
		t.Fatalf("a flag override was persisted:\n%s", b)
	}
}
