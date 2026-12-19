//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These assertions describe the required behavior and intentionally fail at
// d0f31db. All Docker, GitHub and native-service operations are fixtures.
func TestRound4QuickExitBackoffMustPrecedeRefresh(t *testing.T) {
	refreshStub(t, "")
	writeConf(t, 1)
	minted := stubJITTransport(t)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s := newSupervisor(load)
	now := time.Now()
	s.ids["alpha"] = "crashed"
	s.started["alpha"] = now.Add(-time.Second)
	s.onDie(dieEvent{id: "crashed", name: runnerContainerPrefix + "alpha", exitCode: "1", received: now})
	if !s.pending["alpha"].After(now) {
		t.Fatal("fixture did not establish quick-exit backoff")
	}
	// session calls gather for 500ms after onDie and only publishes after
	// runDue. A separate refresh can acquire fleet.lock during that interval.
	c, err := load()
	if err != nil {
		t.Fatal(err)
	}
	c.token = "fixture"
	_ = cmdRefresh(c, nil)
	if len(*minted) != 0 {
		t.Fatalf("refresh minted %v during the quick-exit backoff before publication", *minted)
	}
}

func TestRound4SupervisorPublicationMustPreserveRefreshBackoff(t *testing.T) {
	refreshStub(t, "beta")
	writeConf(t, 2)
	minted := stubJITTransport(t)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := load()
	if err != nil {
		t.Fatal(err)
	}
	c.token = "fixture"
	s := newSupervisor(load)
	_ = cmdRefresh(c, nil) // alpha fails; replaceExited publishes under lock.
	if !containsStr(supervisorBackoff(time.Now()), "alpha") {
		t.Fatal("fixture did not publish refresh's alpha backoff")
	}
	// A different runner now backs off in the supervisor. Its next publication
	// must preserve alpha, which is owned by the concurrent refresh pass.
	s.fail([]string{"beta"}, errors.New("fixture failure"))
	s.publishBackoff(time.Now())
	if !containsStr(supervisorBackoff(time.Now()), "alpha") {
		t.Error("supervisor overwrote refresh's unexpired alpha backoff")
	}
	_ = cmdRefresh(c, nil)
	if len(*minted) != 1 {
		t.Fatalf("minted %v, want only the first alpha registration until backoff expires", *minted)
	}
}

func TestRound4ConfigCountsMustRespectBounds(t *testing.T) {
	for _, setting := range []string{"LINUX_COUNT=-1", "MACOS_COUNT=-1", "LINUX_COUNT=16", "MACOS_COUNT=16"} {
		t.Run(setting, func(t *testing.T) {
			useTempConfig(t)
			if err := cmdConfig(defaultConfig(), []string{setting}); err == nil {
				t.Fatalf("config set accepted and persisted invalid count %s", setting)
			}
		})
	}
	// Pools split one budget: a count that is valid alone can still overflow it.
	t.Run("combined budget", func(t *testing.T) {
		useTempConfig(t)
		c := defaultConfig()
		if err := cmdConfig(c, []string{"LINUX_COUNT=6"}); err != nil {
			t.Fatal(err)
		}
		if err := cmdConfig(c, []string{"MACOS_COUNT=5"}); err == nil {
			t.Fatal("config set accepted linux 6 + macos 5 above MAX_COUNT_TOTAL")
		}
	})
}

func TestRound4RefreshMustRespectConfiguredMaximum(t *testing.T) {
	refreshStub(t, "")
	writeConf(t, 1)
	c := defaultConfig()
	c.Org = "acme"
	// A hand-edited (or pre-budget) config may persist LINUX_COUNT beyond the
	// shared budget; refresh must still never mint past MAX_COUNT_TOTAL.
	c.LinuxCount = c.maxCount() + 1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	c.token = "fixture"
	minted := stubJITTransport(t)
	_ = cmdRefresh(c, nil)
	if len(*minted) > c.maxCount() {
		t.Fatalf("refresh minted %d runners despite MAX_COUNT_TOTAL=%d", len(*minted), c.maxCount())
	}
}

func TestRound4ReconcileMustReturnProvisionFailure(t *testing.T) {
	refreshStub(t, "")
	old := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"message":"unavailable"}`)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	c := defaultConfig()
	c.Org = "acme"
	res, err := c.reconcile("linux", 1, "fixture")
	if err == nil {
		t.Fatalf("reconcile returned success after GitHub 503 prevented all provisioning: %+v", res.Outcomes)
	}
}

func TestRound4NativeCommandsMustHonorCancellation(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran-after-cancellation")
	script := filepath.Join(dir, "svc.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n: > ran-after-cancellation\n"), 0700); err != nil {
		t.Fatal(err)
	}
	old := opCtx
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // The SIGTERM handler has already canceled the operation.
	opCtx = ctx
	t.Cleanup(func() { opCtx = old })
	err := runDir(dir, "./svc.sh", "stop")
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Errorf("native service command ignored canceled opCtx: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("native service command executed after operation cancellation")
	}
}

func TestRound4FailedMacStopMustPreserveRunner(t *testing.T) {
	c := defaultConfig()
	c.Org, c.RunnerBase = "acme", t.TempDir()
	dir := filepath.Join(c.RunnerBase, "mac-alpha")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"svc.sh", "config.sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho 'launchctl failed' >&2\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	deleted := false
	old := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"token":"fixture"}`
		if r.Method == http.MethodGet {
			body = `{"total_count":1,"runners":[{"id":42,"name":"mac-alpha","status":"online","busy":false}]}`
		}
		if r.Method == http.MethodDelete {
			deleted = true
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	if err := c.teardownMacOS([]string{"alpha"}, "fixture"); err == nil {
		t.Error("native teardown reported success after stop, uninstall and config remove all failed")
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		t.Error("deleted runner directory despite failed service shutdown")
	}
	if deleted {
		t.Error("deleted GitHub registration despite unconfirmed service shutdown")
	}
}

func TestRound4RefreshMustReportUnknownContainerState(t *testing.T) {
	useTempConfig(t)
	stubDocker(t, "case \"$1\" in info) exit 0;; esac\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	c := defaultConfig()
	c.Org, c.LinuxCount = "acme", 1
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh returned success and all-running message after daemon disappeared between info and inspect")
	}
}

func TestRound4TeardownMustReturnGitHubDeleteFailure(t *testing.T) {
	refreshStub(t, "") // All container removal commands succeed.
	old := httpClient
	deleteAttempted := false
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		body := `{"total_count":1,"runners":[{"id":42,"name":"mbp-alpha","status":"offline","busy":false}]}`
		if r.Method == http.MethodDelete {
			deleteAttempted = true
			status, body = http.StatusForbidden, `{"message":"forbidden"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	c := defaultConfig()
	c.Org = "acme"
	err := c.teardownLinux([]string{"alpha"}, "fixture")
	if !deleteAttempted {
		t.Fatal("fixture did not attempt GitHub registration deletion")
	}
	if err == nil {
		t.Fatal("teardown returned success after GitHub rejected registration deletion with HTTP 403")
	}
}
