//go:build darwin || linux

package fleet

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReviewReplayKeepsDeathRetryDeadline(t *testing.T) {
	useTempConfig(t)
	s := newSupervisor(nil)
	now := time.Now()
	s.ids["alpha"] = "same-container"
	s.started["alpha"] = now.Add(-time.Second)
	ev := dieEvent{id: "same-container", name: runnerContainerPrefix + "alpha", exitCode: "1", at: now, received: now}
	s.onDie(ev)
	first := s.pending["alpha"]
	ev.received = now.Add(4 * time.Second)
	s.onDie(ev)
	if !s.pending["alpha"].Equal(first) {
		t.Fatalf("replayed same death postponed retry by %s", s.pending["alpha"].Sub(first))
	}
}

func TestReviewBackoffPublishedAfterRefreshSnapshot(t *testing.T) {
	calls := refreshStub(t, "alpha")
	writeConf(t, 2)
	minted := stubJITTransport(t)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	c, _ := load()
	reload := func() (*Config, error) {
		// The supervisor publishes outside fleet.lock. Inject publication after
		// refresh's pre-lock snapshot, before refresh makes its locked decision.
		until := time.Now().Add(time.Minute).Unix()
		if err := writeFileAtomic(supervisorBackoffPath(), []byte(fmt.Sprintf("beta %d\n", until)), 0600); err != nil {
			return nil, err
		}
		fresh, err := load()
		if err == nil {
			fresh.token = "fixture"
		}
		return fresh, err
	}
	_ = cmdRefresh(c, reload)
	if len(*minted) != 0 {
		t.Fatalf("minted %v despite active backoff before locked decision; calls:\n%s", *minted, readCalls(calls))
	}
}

func TestReviewConfigEditPreservesConcurrentDownscale(t *testing.T) {
	useTempConfig(t)
	writeConf(t, 3)
	stale, _ := load() // config set loaded its starting snapshot
	unlock, err := lockFile(fleetLockPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := persistCounts(1, 0); err != nil {
		t.Fatal(err)
	}
	unlock() // fleety 1 has persisted the downscale
	if err := cmdConfig(stale, []string{"set", "EXTRA_LABELS=changed"}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := load()
	if fresh.LinuxCount != 1 {
		t.Fatalf("config edit restored LINUX_COUNT=%d after downscale to 1", fresh.LinuxCount)
	}
}

func TestReviewSuccessfulJobBeforeVerificationDoesNotBackOff(t *testing.T) {
	refreshStub(t, "") // compose succeeds, but post-compose ps is already empty
	writeConf(t, 1)
	stubJITTransport(t)
	f := newSupervisor(func() (*Config, error) {
		c, e := load()
		if e == nil {
			c.token = "fixture"
		}
		return c, e
	})
	f.pending["alpha"] = time.Now()
	f.runDue(context.Background())
	now := time.Now()
	f.onDie(dieEvent{id: "new", name: runnerContainerPrefix + "alpha", exitCode: "0", received: now})
	if f.failures["alpha"] != 0 || f.pending["alpha"].After(now) {
		t.Fatalf("clean completion retained failures=%d retry delay=%s", f.failures["alpha"], f.pending["alpha"].Sub(now))
	}
}

func TestReviewGumCancellationStopsDescendants(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "child.pid")
	t.Setenv("REVIEW_CHILD_PID", pidPath)
	script := "#!/bin/sh\n/bin/sleep 30 &\necho $! > \"$REVIEW_CHILD_PID\"\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "gum"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	// This is runWithSpinner's TTY path. Its child is intentionally a simple
	// stand-in for docker compose; SIGKILL cannot let gum clean up the child.
	_, runErr := runTimed(3*time.Second, "", true, "gum", "spin", "--", "docker", "compose")
	b, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("pid file: %v; run: %v", err, runErr)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }() // exact PID created by this test
	waitDead(t, pid, 1*time.Second)
}

func TestReviewRealGumCancellationStopsDescendants(t *testing.T) {
	gumPath, lookupErr := exec.LookPath("gum")
	if lookupErr != nil {
		t.Skip("gum not found; skipping real gum cancellation test")
	}
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "child.pid")
	scriptPath := filepath.Join(dir, "child.sh")
	t.Setenv("REVIEW_CHILD_PID", pidPath)
	script := "#!/bin/sh\necho $$ > \"$REVIEW_CHILD_PID\"\nexec /bin/sleep 30\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, runErr := runTimed(3*time.Second, "", false, gumPath, "spin", "--", scriptPath)
	b, lookupErr := os.ReadFile(pidPath)
	if lookupErr != nil {
		t.Fatalf("pid file: %v; run: %v", lookupErr, runErr)
	}
	pid, lookupErr := strconv.Atoi(strings.TrimSpace(string(b)))
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	waitDead(t, pid, 1*time.Second)
}

func waitDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("child PID %d remains alive after timeout", pid)
	}
}
