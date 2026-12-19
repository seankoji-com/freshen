//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// hangServer accepts requests and never answers until the test ends.
func hangServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

// setOpCtx swaps the run-wide context for the duration of a test.
func setOpCtx(t *testing.T, d time.Duration) {
	t.Helper()
	old := opCtx
	ctx, cancel := context.WithTimeout(context.Background(), d)
	opCtx = ctx
	t.Cleanup(func() { cancel(); opCtx = old })
}

func within(t *testing.T, limit time.Duration, what string, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if d := time.Since(start); d > limit {
		t.Fatalf("%s took %s, want under %s", what, d, limit)
	}
}

func TestHTTPClientHasTimeout(t *testing.T) {
	if httpClient.Timeout != httpTimeout || httpTimeout <= 0 {
		t.Fatalf("httpClient.Timeout=%s", httpClient.Timeout)
	}
}

func TestGhReqHonoursClientTimeout(t *testing.T) {
	srv := hangServer(t)
	old := httpClient
	httpClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { httpClient = old })
	within(t, 3*time.Second, "ghReq", func() {
		if _, err := ghReq(http.MethodGet, srv.URL, "tok"); err == nil {
			t.Fatal("hung request reported success")
		}
	})
}

func TestOAuthPostHonoursClientTimeout(t *testing.T) {
	srv := hangServer(t)
	old := httpClient
	httpClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { httpClient = old })
	within(t, 3*time.Second, "oauthPost", func() {
		var out tokenResp
		if err := oauthPost(srv.URL, url.Values{"a": {"b"}}, &out); err == nil {
			t.Fatal("hung request reported success")
		}
	})
}

func TestRunDeadlineCancelsHTTP(t *testing.T) {
	srv := hangServer(t)
	setOpCtx(t, 150*time.Millisecond)
	within(t, 3*time.Second, "ghReq", func() {
		_, err := ghReq(http.MethodGet, srv.URL, "tok")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want deadline exceeded", err)
		}
	})
}

// A fake docker that sleeps (its child `sleep` keeps the output pipes open)
// must be killed at the per-call timeout, not waited out.
func TestRunTimedKillsSleepingDocker(t *testing.T) {
	stubDocker(t, "/bin/sleep 30\n")
	within(t, 5*time.Second, "runTimed", func() {
		_, err := runTimed(200*time.Millisecond, "", true, "docker", "ps")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after 200ms") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestRunTimedHonoursRunDeadline(t *testing.T) {
	stubDocker(t, "/bin/sleep 30\n")
	setOpCtx(t, 200*time.Millisecond)
	within(t, 5*time.Second, "runTimed", func() {
		_, err := runTimed(time.Minute, "", false, "docker", "info")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "run deadline exceeded") {
			t.Fatalf("err=%v", err)
		}
	})
}

// A docker that will not answer is "unknown", never "missing": treating it as
// missing would force-recreate a runner that may be mid-job.
func TestHungDockerIsNotTreatedAsMissingContainer(t *testing.T) {
	stubDocker(t, "/bin/sleep 30\n")
	setOpCtx(t, 200*time.Millisecond)
	c := defaultConfig()
	within(t, 5*time.Second, "linuxNeedsReplacement", func() {
		if got := c.linuxNeedsReplacement([]string{"alpha"}); len(got) != 0 {
			t.Fatalf("replace=%v, want none", got)
		}
	})
}

func TestLockWaitEndsAtRunDeadline(t *testing.T) {
	path := t.TempDir() + "/x.lock"
	unlock, err := lockFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if release, lockErr := lockFile(path, false); release != nil || !errors.Is(lockErr, errLocked) {
		t.Fatalf("contended lock returned release=%t err=%v", release != nil, lockErr)
	}
	setOpCtx(t, 150*time.Millisecond)
	within(t, 3*time.Second, "lockFile", func() {
		if _, err := lockFile(path, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want deadline exceeded", err)
		}
	})
}

func refreshFixture(t *testing.T) *Config {
	t.Helper()
	useTempConfig(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 1
	return c
}

// The scheduled refresh must return near its deadline when docker stalls after
// the lock is taken, and leave fleet.lock free for the next run.
func TestRefreshReturnsAtDeadlineWhenDockerStalls(t *testing.T) {
	c := refreshFixture(t)
	stubDocker(t, `case "$1" in info) exit 0;; esac
/bin/sleep 30
`)
	old := refreshDeadline
	refreshDeadline = 500 * time.Millisecond
	t.Cleanup(func() { refreshDeadline = old })
	within(t, 5*time.Second, "cmdRefresh", func() {
		err := cmdRefresh(c, nil)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "lock released") {
			t.Fatalf("err=%v", err)
		}
	})
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatalf("fleet.lock still held after timeout: %v", err)
	}
	unlock()
	if opCtx.Err() != nil {
		t.Fatal("run deadline leaked into later calls")
	}
}

func TestRefreshReturnsAtDeadlineWhenDockerInfoHangs(t *testing.T) {
	c := refreshFixture(t)
	stubDocker(t, "/bin/sleep 30\n")
	old := refreshDeadline
	refreshDeadline = 300 * time.Millisecond
	t.Cleanup(func() { refreshDeadline = old })
	within(t, 5*time.Second, "cmdRefresh", func() {
		if err := cmdRefresh(c, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v", err)
		}
	})
}

// A stalled GitHub API call during the mint must not hold the lock past the
// deadline either.
func TestRefreshReturnsAtDeadlineWhenGitHubStalls(t *testing.T) {
	c := refreshFixture(t)
	srv := hangServer(t)
	setGitHubBase(t, srv)
	c.token = "tok" // skip OAuth: the stall under test is the JIT mint
	stubDocker(t, `case "$1" in info) exit 0;; esac
case "$3" in *State*) echo exited;; esac
exit 0
`)
	old := refreshDeadline
	refreshDeadline = 500 * time.Millisecond
	t.Cleanup(func() { refreshDeadline = old })
	within(t, 5*time.Second, "cmdRefresh", func() {
		if err := cmdRefresh(c, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v", err)
		}
	})
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatalf("fleet.lock still held: %v", err)
	}
	unlock()
}

// A timed-out command's descendants must die with it: otherwise a compose
// plugin keeps mutating the pool after fleet.lock is released.
func TestRunTimedKillsDescendants(t *testing.T) {
	mark := t.TempDir() + "/mark"
	t.Setenv("MARK", mark)
	stubDocker(t, `(/bin/sleep 1; echo survived > "$MARK") &
wait
`)
	if _, err := runTimed(200*time.Millisecond, "", true, "docker", "compose"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if fileExists(mark) {
		t.Fatal("descendant of a timed-out command kept running")
	}
}

// A docker ps that stalls must abort reconcile, not read as "no runners" and
// re-provision a healthy pool.
func TestReconcileAbortsWhenRunnerListTimesOut(t *testing.T) {
	useTempConfig(t)
	capture := t.TempDir() + "/calls"
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"
/bin/sleep 30
`)
	setOpCtx(t, time.Second)
	c := defaultConfig()
	c.Org = "acme"
	within(t, 5*time.Second, "reconcile", func() {
		if _, err := c.reconcile("linux", 1, "tok"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want deadline exceeded", err)
		}
	})
	calls, _ := os.ReadFile(capture)
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if line != "" && !strings.HasPrefix(line, "ps ") {
			t.Fatalf("pool was changed after a failed status query: %s", calls)
		}
	}
}

// If the direct `docker rm` times out the container may still exist, so the
// teardown must report that and leave the org entry alone.
func TestTeardownReportsContainerRemovalTimeout(t *testing.T) {
	useTempConfig(t)
	round5HTTP(t, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet {
			t.Fatal("registration deleted before container removal was confirmed")
		}
		return 200, `{"total_count":0,"runners":[]}`
	})
	stubDocker(t, `case "$1" in compose|ps) exit 0;; esac
/bin/sleep 30
`)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// Allow the read-only mode check and Compose calls to finish before the
	// deliberately hung direct removal consumes the operation deadline.
	setOpCtx(t, 2*time.Second)
	c := defaultConfig()
	c.Org = "acme"
	err := c.teardownLinux([]string{"alpha"}, "tok")
	if err == nil || !strings.Contains(err.Error(), "could not confirm removal") {
		t.Fatalf("err=%v", err)
	}
}
