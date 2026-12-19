//go:build darwin || linux

package fleet

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests assert required behavior and fail at 7de3211. Every external
// operation uses a fixture; no installed fleet or GitHub state is touched.
func round5HTTP(t *testing.T, respond func(*http.Request) (int, string)) {
	t.Helper()
	old := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := respond(r)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
}

func TestRound5ReconcileMustReturnDownscaleFailure(t *testing.T) {
	refreshStub(t, "alpha beta")
	// Listing succeeds, but the daemon refuses all removal commands.
	stubDocker(t, `case "$1" in
  ps|inspect) `+refreshDockerStub+`
  ;;
  *) echo 'daemon unavailable' >&2; exit 1;;
esac
`)
	c := defaultConfig()
	c.Org = "acme"
	res, err := c.reconcile("linux", 1, "fixture")
	if err == nil {
		t.Fatalf("downscale returned success with beta still running: %v", res.Outcomes)
	}
}

func TestRound5ReconcileMustFailWhenComposeSucceedsButRunnerDoesNotStart(t *testing.T) {
	refreshStub(t, "")
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	res, err := c.reconcile("linux", 1, "fixture")
	if err == nil {
		t.Fatalf("reconcile returned success with no running runner: %v", res.Outcomes)
	}
}

func TestRound5ApplyCountsMustReturnMacFailure(t *testing.T) {
	refreshStub(t, "")
	writeConf(t, 0)
	c := defaultConfig()
	c.Org, c.token, c.RunnerBase = "acme", "fixture", t.TempDir()
	if err := os.Mkdir(filepath.Join(c.RunnerBase, "mac-alpha"), 0700); err != nil {
		t.Fatal(err)
	}
	round5HTTP(t, func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/remove-token") {
			return 503, `{"message":"unavailable"}`
		}
		return 200, `{"total_count":0,"runners":[]}`
	})
	if err := applyCounts(c, 0, 0); err == nil {
		t.Fatal("applyCounts returned success although macOS teardown failed with HTTP 503")
	}
}

func TestRound5MacRemoveSuccessDoesNotProveServiceStopped(t *testing.T) {
	c := defaultConfig()
	c.Org, c.RunnerBase = "acme", t.TempDir()
	dir := filepath.Join(c.RunnerBase, "mac-alpha")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"svc.sh":    "#!/bin/sh\nexit 1\n",
		"config.sh": "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	round5HTTP(t, func(*http.Request) (int, string) { return 200, `{"token":"fixture","total_count":0,"runners":[]}` })
	if err := c.teardownMacOS([]string{"alpha"}, "fixture"); err == nil {
		t.Error("successful config remove masked failed service stop and uninstall")
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		t.Error("deleted runner directory without confirming service shutdown")
	}
}

func TestRound5NativeProvisionMustReturnPerRunnerFailure(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Org, c.RunnerBase = "acme", t.TempDir()
	arch, err := osArch()
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(c.RunnerBase, "_cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("fixture archive")
	if err := os.WriteFile(filepath.Join(cache, "actions-runner-"+arch+"-1.0.tar.gz"), data, 0600); err != nil {
		t.Fatal(err)
	}
	round5HTTP(t, func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/latest") {
			return 200, fmt.Sprintf(`{"tag_name":"v1.0","body":"<!-- BEGIN SHA %s -->%x<!-- END SHA %s -->"}`, arch, sha256.Sum256(data), arch)
		}
		return 200, `{"token":"fixture"}`
	})
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tar"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := c.provisionMacOS([]string{"alpha"}, "fixture"); err == nil {
		t.Fatal("native provision returned success although extraction failed for every runner")
	}
}

func TestRound5RunDirMustBoundInheritedOutputPipes(t *testing.T) {
	setOpCtx(t, 50*time.Millisecond)
	began := time.Now()
	// The direct child exits immediately; its child retains stdout/stderr.
	// Sleep is finite so even the broken implementation leaves no process.
	err := runDir(t.TempDir(), "/bin/sh", "-c", "/bin/sleep 3 & exit 0")
	if elapsed := time.Since(began); elapsed > cmdWaitDelay+500*time.Millisecond {
		t.Errorf("runDir blocked %s after its direct child exited and context expired", elapsed)
	}
	if err == nil {
		t.Error("runDir reported success after its operation deadline expired")
	}
}

func TestRound5StaleSupervisorUpMustPreserveRefreshBackoff(t *testing.T) {
	refreshStub(t, "")
	writeConf(t, 2)
	minted := stubJITTransport(t)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s := newSupervisor(load)
	s.up["alpha"] = true // Last pass saw alpha up; its death has not arrived.
	c, err := load()
	if err != nil {
		t.Fatal(err)
	}
	c.token = "fixture"
	_ = cmdRefresh(c, nil) // Both replacements fail, publishing under fleet.lock.
	if !containsStr(supervisorBackoff(time.Now()), "alpha") {
		t.Fatal("fixture did not publish alpha backoff")
	}
	s.failures["beta"] = 1
	s.pending["beta"] = time.Now().Add(time.Minute)
	s.publishBackoff(time.Now()) // Another letter changes the supervisor's file.
	if !containsStr(supervisorBackoff(time.Now()), "alpha") {
		t.Error("stale up=true erased refresh's unexpired alpha backoff")
	}
	_ = cmdRefresh(c, nil)
	if len(*minted) != 2 {
		t.Errorf("minted %v; want only the original two attempts until backoff expires", *minted)
	}
}

func TestRound5NegativeLoadedMaximumMustNotPanicSupervisor(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Org, c.LinuxCount, c.MaxTotal = "acme", 1, -1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	c, err := load()
	if err != nil {
		return // Rejecting the invalid persisted maximum is safe.
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("accepted config crashes supervisor linuxLetters: %v", p)
		}
	}()
	_ = c.linuxLetters()
}

func TestRound5ReconcileMustRemoveStoppedExcess(t *testing.T) {
	calls := refreshStub(t, "alpha") // beta exists but has exited.
	writeConf(t, 2)
	deleted := false
	round5HTTP(t, func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			deleted = true
		}
		return 200, `{"total_count":1,"runners":[{"id":42,"name":"mbp-beta","status":"offline","busy":false}]}`
	})
	c := defaultConfig()
	c.Org = "acme"
	if c.containerState("beta") != "exited" {
		t.Fatal("fixture must contain an exited beta container")
	}
	if _, err := c.reconcile("linux", 1, "fixture"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCalls(calls), "rm -f "+runnerContainerPrefix+"beta") || !deleted {
		t.Fatal("downscale left the exited excess beta container and its registration untouched")
	}
}

func TestRound5ApplyCountsMustRevalidateFreshMaximum(t *testing.T) {
	refreshStub(t, "alpha beta")
	writeConf(t, 2)
	stale, loadErr := load() // Interactive command loads before acquiring fleet.lock.
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	stale.token, stale.RunnerBase = "fixture", t.TempDir()
	// Another process completes this edit before applyCounts acquires the lock.
	if err := cmdConfig(defaultConfig(), []string{"LINUX_COUNT=1", "MAX_COUNT_TOTAL=1"}); err != nil {
		t.Fatal(err)
	}
	round5HTTP(t, func(*http.Request) (int, string) { return 200, `{"total_count":0,"runners":[]}` })
	if err := applyCounts(stale, 2, 0); err != nil {
		return // Rejecting the now-out-of-bounds request is safe.
	}
	fresh, loadErr := load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if fresh.LinuxCount+fresh.MacCount > fresh.maxCount() {
		t.Fatalf("stale interactive config persisted %d runners above fresh MAX_COUNT_TOTAL=%d", fresh.LinuxCount+fresh.MacCount, fresh.maxCount())
	}
}
