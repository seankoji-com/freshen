//go:build darwin || linux

package fleet

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRound3RemovalMustRejectDaemonFailure(t *testing.T) {
	stubDocker(t, "echo 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	if err := removeContainer(runnerContainerPrefix + "alpha"); err == nil {
		t.Fatal("daemon failure was treated as confirmed container removal; teardown may delete a live runner's GitHub entry")
	}
}

func TestRound3ReconcileMustRejectUnknownPool(t *testing.T) {
	stubDocker(t, "echo 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	if running, err := defaultConfig().currentRunning("linux"); err == nil {
		t.Fatalf("daemon failure reported a known pool %v; reconcile will force-recreate all wanted runners", running)
	}
}

func TestRound3BackoffPublicationMustPrecedeUnlock(t *testing.T) {
	refreshStub(t, "")
	writeConf(t, 1)
	minted := stubJITTransport(t)
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	reload := func() (*Config, error) {
		c, err := load()
		if err == nil {
			c.token = "fixture"
		}
		return c, err
	}
	s := newSupervisor(reload)
	s.replace = func(ctx context.Context, letters []string) (replaceResult, error) {
		res, err := replaceUnderDeadline(ctx, reload, letters)
		if err != nil || len(res.failed) != 1 {
			t.Fatalf("expected one failed supervised start: %+v, %v", res, err)
		}
		// The supervised replacement has released fleet.lock. Schedule a refresh
		// here, before runDue can process the failure and publish its backoff.
		c, _ := reload()
		_ = refreshPool(c, reload)
		return res, err
	}
	s.pending["alpha"] = time.Now()
	s.runDue(context.Background())
	s.publishBackoff(time.Now())
	if len(*minted) != 1 {
		t.Fatalf("minted %d JIT registrations before failure backoff became visible, want 1: %v", len(*minted), *minted)
	}
}

func TestRound3CountMustFitLetterPool(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	if err := cmdConfig(c, []string{"MAX_COUNT_TOTAL=16"}); err != nil {
		return // Rejecting an impossible maximum is safe.
	}
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("accepted configuration causes reconcile to panic: %v", p)
		}
	}()
	if _, err := c.reconcile("linux", 16, "fixture"); err == nil {
		t.Fatal("accepted count 16 for a 15-letter pool")
	}
}

// A separate process is required: applyCounts does not intercept SIGTERM.
func TestRound3InteractiveSignalHelper(t *testing.T) {
	if os.Getenv("FLEETY_ROUND3_HELPER") != "1" {
		return
	}
	c := defaultConfig()
	c.Org, c.token = "acme", "fixture"
	if err := applyCounts(c, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func TestRound3InteractiveSignalMustStopChildBeforeUnlock(t *testing.T) {
	useTempConfig(t)
	pidFile := filepath.Join(t.TempDir(), "docker.pid")
	t.Setenv("FLEETY_ROUND3_PID", pidFile)
	stubDocker(t, "echo $$ > \"$FLEETY_ROUND3_PID\"\nexec /bin/sleep 30\n")
	exe, exeErr := os.Executable()
	if exeErr != nil {
		t.Fatal(exeErr)
	}
	cmd := exec.Command(exe, "-test.run=^TestRound3InteractiveSignalHelper$")
	cmd.Env = append(os.Environ(), "FLEETY_ROUND3_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatal("interactive docker child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }() // Exact PID created by this test.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	unlock, exeErr := lockFile(fleetLockPath(), false)
	if exeErr != nil {
		t.Fatalf("lock not released: %v", exeErr)
	}
	defer unlock()
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("fleet.lock is free but interactive docker child PID %d is still alive", pid)
	}
}
