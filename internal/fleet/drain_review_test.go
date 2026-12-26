//go:build darwin || linux

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Model actual absence separately from exited containers. Every executable and
// HTTP call stays on closed fixture boundaries, including replenishment.
func drainReviewFixture(t *testing.T) (*Config, string, string) {
	t.Helper()
	useTempConfig(t)
	shortDrainPoll(t)
	state := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DRAIN_STATE", state)
	t.Setenv("DOCKER_ARGS", calls)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$1" in
 info) echo 27;;
 inspect)
  letter=${4#github-runner-mbp-}
  [ -f "$DRAIN_STATE/$letter" ] || { echo 'No such container' >&2; exit 1; }
  case "$3" in
   *State*) state=$(/bin/cat "$DRAIN_STATE/$letter"); echo "$state cid-$letter";;
   *Image*) echo "$CONFIGURED_IMAGE";;
  esac;;
 ps)
  [ "$2" = -a ] && exit 0
  letter=${3#name=^github-runner-mbp-}; letter=${letter%$}
  [ -f "$DRAIN_STATE/$letter" ] || exit 0
  [ "$(/bin/cat "$DRAIN_STATE/$letter")" = running ] && echo "github-runner-mbp-$letter";;
 compose)
  case "$*" in
   *" up "*) for arg in "$@"; do
    case "$arg" in github-runner-mbp-*) printf running > "$DRAIN_STATE/${arg#github-runner-mbp-}";; esac
   done;;
  esac;;
 rm) /bin/rm -f "$DRAIN_STATE/${3#github-runner-mbp-}";;
esac
exit 0
`)
	c := defaultConfig()
	c.Org, c.ClientID, c.token, c.RunnerBase = "acme", "fixture-client", "fixture-token", t.TempDir()
	c.LinuxCount, c.drainTimeout = 2, 2*time.Second
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	return c, state, calls
}

func setDrainState(t *testing.T, state, letter, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, letter), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

// F-01: run the actual refresh and supervisor replacement paths inside the
// busy lookup, while the scale operation is live. Neither may see errLocked,
// recreate beta, or leave alpha down. The scale pass must replan afterwards.
func TestReviewDrainAllowsRefreshAndSuperviseForSurvivingSlots(t *testing.T) {
	for _, supervisor := range []bool{false, true} {
		t.Run(fmt.Sprintf("supervisor=%v", supervisor), func(t *testing.T) {
			c, state, calls := drainReviewFixture(t)
			setDrainState(t, state, "alpha", "exited")
			setDrainState(t, state, "beta", "running")
			var minted []string
			ranBackground := false
			round5HTTP(t, func(r *http.Request) (int, string) {
				if r.Method == http.MethodPost {
					var body struct {
						Name string `json:"name"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					minted = append(minted, body.Name)
					return 201, `{"encoded_jit_config":"fixture-jit"}`
				}
				if r.Method == http.MethodDelete {
					return 204, ""
				}
				if !ranBackground {
					unlock, lockErr := lockFile(fleetLockPath(), false)
					if lockErr == nil {
						unlock()
						ranBackground = true
						saved, err := load()
						if err != nil || saved.LinuxCount != 1 {
							t.Fatalf("drain started before counts persisted: %+v %v", saved, err)
						}
						reload := func() (*Config, error) {
							cfg, err := load()
							if err == nil {
								cfg.token = "fixture-token"
							}
							return cfg, err
						}
						if supervisor {
							res, err := replaceUnderDeadline(context.Background(), reload, []string{"alpha", "beta"})
							if err != nil || !reflect.DeepEqual(res.started, []string{"alpha"}) || !reflect.DeepEqual(res.dropped, []string{"beta"}) {
								t.Fatalf("supervisor blocked or recreated draining slot: %+v %v", res, err)
							}
						} else {
							// Simulate a scheduled pass loaded before scale-down.
							saved.LinuxCount = 2
							if err := refreshPool(saved, reload); err != nil {
								t.Fatalf("refresh during drain: %v", err)
							}
						}
						return 200, `{"total_count":1,"runners":[{"id":2,"name":"mbp-beta","busy":true}]}`
					} else if !errors.Is(lockErr, errLocked) {
						t.Fatal(lockErr)
					}
				}
				busy := !ranBackground
				return 200, fmt.Sprintf(`{"total_count":1,"runners":[{"id":2,"name":"mbp-beta","busy":%t}]}`, busy)
			})
			if err := applyCounts(c, 1, 0); err != nil {
				t.Fatal(err)
			}
			if !ranBackground || !reflect.DeepEqual(minted, []string{"mbp-linux-alpha"}) {
				t.Fatalf("replenishment failed or scale used stale inventory: %v %v", ranBackground, minted)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count("\n"+string(data), "\nrm -f github-runner-mbp-beta\n") != 1 {
				t.Fatalf("drain removal: %s", data)
			}
		})
	}
}

func TestReviewDrainHonoursNewerCountsBeforeStopping(t *testing.T) {
	c, state, _ := drainReviewFixture(t)
	setDrainState(t, state, "alpha", "running")
	setDrainState(t, state, "beta", "running")
	changed := false
	round5HTTP(t, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet {
			t.Fatal("superseded drain deleted a registration")
		}
		if !changed {
			unlock, err := lockFile(fleetLockPath(), false)
			if err == nil {
				fresh, err := load()
				if err != nil {
					t.Fatal(err)
				}
				fresh.LinuxCount = 2
				if err := fresh.save(); err != nil {
					t.Fatal(err)
				}
				unlock()
				changed = true
			}
		}
		return 200, `{"total_count":1,"runners":[{"id":2,"name":"mbp-beta","busy":false}]}`
	})
	applyErr := applyCounts(c, 1, 0)
	if applyErr == nil || !strings.Contains(applyErr.Error(), "saved counts changed") || !changed {
		t.Fatalf("superseded target accepted: %v %v", changed, applyErr)
	}
	if _, err := os.Stat(filepath.Join(state, "beta")); err != nil {
		t.Fatalf("newly wanted beta was removed: %v", err)
	}
	fresh, applyErr := load()
	if applyErr != nil || fresh.LinuxCount != 2 {
		t.Fatalf("newer counts overwritten: %+v %v", fresh, applyErr)
	}
}

// F-02a: a Linux deadline must not skip native teardown; both failures survive
// aggregation when native teardown also fails.
func TestReviewLinuxDrainFailureStillReconcilesMacOS(t *testing.T) {
	for _, macFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("macFails=%v", macFails), func(t *testing.T) {
			c, state, _ := drainReviewFixture(t)
			c.drainTimeout = time.Second
			setDrainState(t, state, "alpha", "running")
			dir := filepath.Join(c.RunnerBase, "mac-alpha")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "mac-stopped")
			for name, body := range map[string]string{"svc.sh": fmt.Sprintf("#!/bin/sh\necho stopped > %q\n", marker), "config.sh": "#!/bin/sh\nexit 0\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			macAttempted := false
			round5HTTP(t, func(r *http.Request) (int, string) {
				if strings.HasSuffix(r.URL.Path, "/remove-token") {
					macAttempted = true
					if macFails {
						return 503, `{"message":"native removal unavailable"}`
					}
					return 201, `{"token":"fixture-remove"}`
				}
				return 200, `{"total_count":1,"runners":[{"id":1,"name":"mbp-alpha","busy":true}]}`
			})
			err := applyCounts(c, 0, 0)
			if !errors.Is(err, context.DeadlineExceeded) || !macAttempted {
				t.Fatalf("Linux failure skipped macOS: %v, native attempted=%v", err, macAttempted)
			}
			if macFails {
				if !strings.Contains(err.Error(), "native removal unavailable") {
					t.Fatalf("lost native error: %v", err)
				}
			} else if _, err := os.Stat(marker); err != nil {
				t.Fatalf("native runner was not stopped: %v", err)
			}
		})
	}
}

// F-02b/F-05: the already-lowered saved count cannot hide an exited container
// or a registration with no container. Nonexistent pool letters stay unaudited.
func TestReviewRetryRemovesExitedAndRegistrationOnlyExcess(t *testing.T) {
	c, state, _ := drainReviewFixture(t)
	c.LinuxCount = 1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	setDrainState(t, state, "alpha", "running")
	setDrainState(t, state, "beta", "exited")
	entries := map[string]int{"mbp-beta": 2, "mbp-gamma": 3}
	var deleted []string
	round5HTTP(t, func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			for name, id := range entries {
				if strings.HasSuffix(r.URL.Path, fmt.Sprintf("/%d", id)) {
					deleted = append(deleted, name)
					delete(entries, name)
				}
			}
			return 204, ""
		}
		runners := []ghRunner{}
		for name, id := range entries {
			runners = append(runners, ghRunner{ID: int64(id), Name: name, Status: "offline"})
		}
		data, err := json.Marshal(struct {
			Runners []ghRunner `json:"runners"`
			Total   int        `json:"total_count"`
		}{runners, len(runners)})
		if err != nil {
			t.Fatal(err)
		}
		return 200, string(data)
	})
	old := auditDirectory
	auditDirectory = t.TempDir()
	t.Cleanup(func() { auditDirectory = old })
	if _, err := c.reconcile("linux", 1, c.token); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 || len(entries) != 0 {
		t.Fatalf("retry left registrations: %v %v", deleted, entries)
	}
	if _, err := os.Stat(filepath.Join(state, "beta")); !os.IsNotExist(err) {
		t.Fatalf("retry left exited container: %v", err)
	}
	audit, err := os.ReadFile(auditPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(audit), "mbp-delta") {
		t.Fatalf("audited nonexistent slot: %s", audit)
	}
}

// F-03: access expires during a long drain. Reuse the locked OAuth refresh path,
// retry the failed lookup once, and pass the replacement token to stop/remove.
func TestReviewDrainRefreshesExpiredTokenOn401(t *testing.T) {
	c, _, _ := drainReviewFixture(t)
	if err := saveOAuth(oauthPath(), freshSession(time.Now())); err != nil {
		t.Fatal(err)
	}
	old := httpClient
	refreshes, failedLookups := 0, 0
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"total_count":0,"runners":[]}`
		if strings.HasSuffix(r.URL.Path, "/login/oauth/access_token") {
			refreshes++
			body = `{"access_token":"renewed-fixture","refresh_token":"rotated-fixture","expires_in":28800,"refresh_token_expires_in":999999}`
		} else if r.Header.Get("Authorization") != "Bearer renewed-fixture" {
			failedLookups++
			status, body = 401, `{"message":"expired"}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	err := c.drain("linux", []string{"beta"}, c.token, func(_ []string, token string) error {
		if token != "renewed-fixture" {
			t.Fatalf("stop got expired token")
		}
		return nil
	})
	if err != nil || refreshes != 1 || failedLookups != 1 {
		t.Fatalf("OAuth retry: %v, refresh=%d lookup401=%d", err, refreshes, failedLookups)
	}
}

// F-04: repeated identical five-second polls cause no repeated audit writes,
// and console summaries are limited to one per minute unless the set changes.
func TestReviewDrainNoticeChangesAndMinuteSummariesOnly(t *testing.T) {
	oldAudit := auditDirectory
	auditDirectory = t.TempDir()
	t.Cleanup(func() { auditDirectory = oldAudit })
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	oldStderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = oldStderr; _ = r.Close(); _ = w.Close() })
	c := defaultConfig()
	now := time.Now()
	deadline := now.Add(30 * time.Minute)
	var notice drainNotice
	for seconds := 0; seconds <= 60; seconds += 5 {
		if err := notice.update(c, []string{"mbp-alpha"}, deadline, now.Add(time.Duration(seconds)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for _, at := range []int{75, 105} {
		if err := notice.update(c, []string{"mbp-beta"}, deadline, now.Add(time.Duration(at)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if err := notice.update(c, nil, deadline, now.Add(110*time.Second)); err != nil {
		t.Fatal(err)
	}
	os.Stderr = oldStderr
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	output, pipeErr := io.ReadAll(r)
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	if strings.Count(string(output), "waiting for busy runners:") != 3 || !strings.Contains(string(output), "30m0s remaining") || !strings.Contains(string(output), "--force") {
		t.Fatalf("waiting output flooded or omitted guidance: %s", output)
	}
	data, pipeErr := os.ReadFile(auditPath())
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	if lines := strings.Count(string(data), "\n"); lines != 3 {
		t.Fatalf("unchanged polls or summaries wrote audit records: %d\n%s", lines, data)
	}
}

func TestReviewDrainAuditsOnlyTransitionsAndEnd(t *testing.T) {
	shortDrainPoll(t)
	old := auditDirectory
	auditDirectory = t.TempDir()
	t.Cleanup(func() { auditDirectory = old })
	c := defaultConfig()
	c.drainTimeout = 5 * time.Second
	parent := opCtx
	ctx, cancel := context.WithCancel(parent)
	opCtx = ctx
	t.Cleanup(func() { cancel(); opCtx = parent })
	polls := 0
	round5HTTP(t, func(*http.Request) (int, string) {
		polls++
		if polls == 2 {
			cancel()
		}
		return 200, `{"total_count":1,"runners":[{"id":2,"name":"mbp-beta","busy":true}]}`
	})
	err := c.drain("linux", []string{"beta"}, "fixture", func([]string, string) error { t.Fatal("busy runner stopped"); return nil })
	if !errors.Is(err, context.Canceled) || polls < 2 {
		t.Fatalf("fixture did not exercise repeated waiting: %v %d", err, polls)
	}
	data, err := os.ReadFile(auditPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"action":"drain-wait"`) != 1 || strings.Count(string(data), `"action":"drain-end"`) != 1 || !strings.Contains(string(data), `"outcome":"failed"`) {
		t.Fatalf("drain did not audit exactly state and terminal outcome: %s", data)
	}
}

// F-05: callers must not mistake the bounded pagination guard for a complete
// inventory and classify a busy registration beyond it as absent/idle.
func TestReviewOrgRunnerPageLimitFailsClosed(t *testing.T) {
	pages := 0
	round5HTTP(t, func(*http.Request) (int, string) {
		var page []ghRunner
		for i := range runnersPerPage {
			id := pages*runnersPerPage + i + 1
			page = append(page, ghRunner{ID: int64(id), Name: fmt.Sprintf("fixture-%d", id)})
		}
		pages++
		data, err := json.Marshal(struct {
			Total   int        `json:"total_count"`
			Runners []ghRunner `json:"runners"`
		}{maxRunnerPages*runnersPerPage + 1, page})
		if err != nil {
			t.Fatal(err)
		}
		return 200, string(data)
	})
	runners, err := defaultConfig().orgRunners("fixture")
	if err == nil || !strings.Contains(err.Error(), "page limit") || runners != nil || pages != maxRunnerPages {
		t.Fatalf("truncated inventory accepted: %d runners, %d pages, %v", len(runners), pages, err)
	}
}

// F-06: with a contended audit lock, the cancelled operation context cannot
// prevent the deferred outcome from waiting briefly and reaching disk.
func TestReviewAuditFinishOutlivesCancelledOperation(t *testing.T) {
	old := auditDirectory
	auditDirectory = t.TempDir()
	t.Cleanup(func() { auditDirectory = old })
	c := defaultConfig()
	finish, err := c.beginAudit("fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(auditPath()+".lock", true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	previous := opCtx
	opCtx = ctx
	t.Cleanup(func() { opCtx = previous })
	released := make(chan struct{})
	go func() { time.Sleep(20 * time.Millisecond); unlock(); close(released) }()
	result := error(context.Canceled)
	finish(&result)
	<-released
	if result != context.Canceled {
		t.Fatalf("audit finish used cancelled operation context: %v", result)
	}
	data, err := os.ReadFile(auditPath())
	if err != nil || strings.Count(string(data), "\n") != 2 || !strings.Contains(string(data), `"outcome":"failed"`) {
		t.Fatalf("missing cancellation outcome: %s %v", data, err)
	}
}
