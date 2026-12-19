//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRefreshReportsBusyNameAndStartsOtherRunner(t *testing.T) {
	useTempConfig(t)
	state := t.TempDir()
	t.Setenv("UP_DIR", state)
	stubDocker(t, `case "$1" in
 info) echo 27;;
 inspect) letter=${4#github-runner-mbp-}; if [ -f "$UP_DIR/$letter" ]; then echo "running cid-$letter"; else echo "exited cid-$letter"; fi;;
 ps) letter=${3#name=^github-runner-mbp-}; letter=${letter%$}; if [ -f "$UP_DIR/$letter" ]; then echo "github-runner-mbp-$letter"; fi;;
 compose) for arg in "$@"; do case "$arg" in github-runner-mbp-*) : > "$UP_DIR/${arg#github-runner-mbp-}";; esac; done;;
esac
exit 0
`)
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Name == "mbp-alpha" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"message":"Already exists"}`)
			} else {
				fmt.Fprint(w, `{"encoded_jit_config":"fixture"}`)
			}
		case http.MethodGet:
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-alpha","status":"online","busy":true}]}`)
		case http.MethodDelete:
			deleted = true
		}
	}))
	defer srv.Close()
	setGitHubBase(t, srv)
	c := defaultConfig()
	c.Org, c.LinuxCount, c.token = "acme", 2, "fixture"
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("busy registration reported success")
	}
	s := readSnapshot(t)
	if deleted || s.OK || !s.Observed || s.Running != 1 || !reflect.DeepEqual(s.Blocked, []string{"alpha"}) || !reflect.DeepEqual(s.Replaced, []string{"beta"}) {
		t.Fatalf("deleted=%v snapshot=%+v", deleted, s)
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "reconcile blocked by busy registrations alpha") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

func TestRefreshRetainsBusyConflictAcrossProvisionFailures(t *testing.T) {
	for _, failure := range []string{"volume", "compose", "remove"} {
		t.Run(failure, func(t *testing.T) {
			useTempConfig(t)
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("FAIL_STAGE", failure)
			script := `#!/bin/sh
case "$1 $2" in
 "info --format") echo 27; exit 0;;
 "inspect --format") echo 'exited cid'; exit 0;;
 "ps --filter") exit 0;;
 "volume create") [ "$FAIL_STAGE" = volume ] && exit 21; for name in "$@"; do :; done; echo "$name"; exit 0;;
 "volume inspect") printf '[{"Name":"%s","Driver":"local","Mountpoint":"/var/lib/docker/volumes/%s/_data","Options":null}]\n' "$3" "$3"; exit 0;;
 "compose -f") if [ "$FAIL_STAGE" = remove ]; then echo conflict; fi; exit 22;;
 "rm -f") exit 23;;
esac
exit 0
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					var body struct {
						Name string `json:"name"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body.Name == "mbp-alpha" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"message":"Already exists"}`)
					} else {
						fmt.Fprint(w, `{"encoded_jit_config":"fixture"}`)
					}
				case http.MethodGet:
					fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-alpha","busy":true}]}`)
				case http.MethodDelete:
					t.Error("busy registration deleted")
				}
			}))
			defer srv.Close()
			setGitHubBase(t, srv)
			c := defaultConfig()
			c.Org, c.LinuxCount, c.token = "acme", 2, "fixture"
			err := cmdRefresh(c, nil)
			var busy *busyRunnerError
			if err == nil || !errors.As(err, &busy) || !strings.Contains(err.Error(), "exit status") {
				t.Fatalf("compound error lost: %v", err)
			}
			s := readSnapshot(t)
			if s.OK || !reflect.DeepEqual(s.Blocked, []string{"alpha"}) || len(s.Replaced) != 0 {
				t.Fatalf("snapshot=%+v", s)
			}
		})
	}
}

func readSnapshot(t *testing.T) refreshSnapshot {
	t.Helper()
	s, err := readRefreshSnapshot()
	if err != nil {
		t.Fatalf("read refresh inventory: %v", err)
	}
	return s
}

func storeSnapshot(t *testing.T, s refreshSnapshot) {
	t.Helper()
	unlock, err := lockFile(fleetLockPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := beginRefreshSnapshot(); err != nil {
		t.Fatal(err)
	}
	if err := writeRefreshSnapshot(s); err != nil {
		t.Fatal(err)
	}
}

// A pass that finds every runner up records a fresh, private inventory with
// the full pool running.
func TestRefreshRecordsInventoryWhenAllRunning(t *testing.T) {
	refreshStub(t, "alpha beta")
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	before := time.Now()
	if err := cmdRefresh(c, nil); err != nil {
		t.Fatal(err)
	}
	s := readSnapshot(t)
	if !s.OK || !s.Observed || s.Desired != 2 || s.Running != 2 || len(s.Replaced) != 0 || len(s.Failed) != 0 {
		t.Fatalf("snapshot=%+v", s)
	}
	if s.At.Before(before) {
		t.Fatalf("snapshot time %v predates the pass", s.At)
	}
	st, err := os.Stat(refreshSnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("inventory mode=%o, want 600", perm)
	}
	if desc, ok := refreshFreshness(time.Now()); !ok || !strings.Contains(desc, "2/2 running") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// Exited runners that come back up count as replaced and running.
func TestRefreshRecordsReplacedRunners(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "alpha"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UP_DIR", state)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	stubDocker(t, `case "$1" in
  info) echo 27.0.0;;
  inspect)
    letter=${4#github-runner-mbp-}
    case "$3" in
      *State*) if [ -f "$UP_DIR/$letter" ]; then echo "running cid-$letter"; else echo "exited cid-$letter"; fi;;
      *Image*) echo "$CONFIGURED_IMAGE";;
      *) echo PATH=/usr/bin;;
    esac;;
  ps)
    letter=${3#name=^github-runner-mbp-}
    letter=${letter%$}
    if [ -f "$UP_DIR/$letter" ]; then echo "github-runner-mbp-$letter"; fi;;
  compose)
    for arg in "$@"; do
      case "$arg" in github-runner-mbp-*) : > "$UP_DIR/${arg#github-runner-mbp-}";; esac
    done;;
esac
exit 0
`)
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	c.token = "tok"
	if err := cmdRefresh(c, nil); err != nil {
		t.Fatal(err)
	}
	s := readSnapshot(t)
	if !s.OK || s.Desired != 2 || s.Running != 2 || !reflect.DeepEqual(s.Replaced, []string{"beta"}) || len(s.Failed) != 0 {
		t.Fatalf("snapshot=%+v", s)
	}
}

// A runner that does not stay up fails the pass, and the inventory says how
// far short of desired the pool is: exit status is not capacity.
func TestRefreshRecordsInventoryOnPartialFailure(t *testing.T) {
	refreshStub(t, "alpha")
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	c.token = "tok"
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh with a failed start reported success")
	}
	s := readSnapshot(t)
	if s.OK || !s.Observed || s.Desired != 2 || s.Running != 1 || !reflect.DeepEqual(s.Failed, []string{"beta"}) {
		t.Fatalf("snapshot=%+v", s)
	}
	desc, ok := refreshFreshness(time.Now())
	if ok || !strings.Contains(desc, "FAILED") || !strings.Contains(desc, "1/2 running, BELOW DESIRED") || !strings.Contains(desc, "beta") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// A pass that could not reach the daemon records that it inspected nothing,
// rather than an empty or a full pool.
func TestRefreshRecordsUnobservedInventoryWhenDaemonDown(t *testing.T) {
	useTempConfig(t)
	stubDocker(t, "echo 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 3
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh with the daemon down reported success")
	}
	s := readSnapshot(t)
	if s.OK || s.Observed || s.Desired != 3 || s.Running != 0 {
		t.Fatalf("snapshot=%+v", s)
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "running unknown") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// A pass skipped for another run holding fleet.lock saw nothing, so it must
// leave the previous inventory's age alone.
func TestRefreshSkippedForLockKeepsInventoryAge(t *testing.T) {
	refreshStub(t, "alpha")
	old := refreshSnapshot{At: time.Now().Add(-time.Hour), OK: true, Desired: 1, Observed: true, Running: 1}
	storeSnapshot(t, old)
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 1
	if err := cmdRefresh(c, nil); err != nil {
		t.Fatal(err)
	}
	if s := readSnapshot(t); !s.At.Equal(old.At) {
		t.Fatalf("skipped pass rewrote the inventory: %+v", s)
	}
}

func TestRefreshFreshnessFlagsMissingStaleAndShortPools(t *testing.T) {
	useTempConfig(t)
	now := time.Now()
	if desc, ok := refreshFreshness(now); ok || !strings.HasPrefix(desc, "missing") {
		t.Fatalf("missing: %q ok=%v", desc, ok)
	}
	for _, tc := range []struct {
		name string
		snap refreshSnapshot
		ok   bool
		want string
	}{
		{"healthy", refreshSnapshot{At: now.Add(-20 * time.Second), OK: true, Observed: true, Desired: 8, Running: 8}, true, "20s ago: 8/8 running"},
		// The #26 failure: every pass exits 0, hourly, with the pool empty.
		{"stale and empty", refreshSnapshot{At: now.Add(-time.Hour), OK: true, Observed: true, Desired: 8, Running: 0}, false, "STALE"},
		{"stale but full", refreshSnapshot{At: now.Add(-refreshStaleAfter - time.Second), OK: true, Observed: true, Desired: 8, Running: 8}, false, "STALE"},
		{"short after exit 0", refreshSnapshot{At: now.Add(-time.Second), OK: true, Observed: true, Desired: 8, Running: 5}, false, "5/8 running, BELOW DESIRED"},
		{"failed but full", refreshSnapshot{At: now.Add(-time.Second), OK: false, Observed: true, Desired: 2, Running: 2}, false, "FAILED"},
		{"nothing configured", refreshSnapshot{At: now.Add(-time.Second), OK: true, Desired: 0}, true, "0 desired"},
		{"future clock", refreshSnapshot{At: now.Add(time.Minute), OK: true, Observed: true, Desired: 1, Running: 1}, true, "0s ago"},
	} {
		// Each case stands alone: an older case must not lose to a newer one.
		_ = os.Remove(refreshSnapshotPath())
		storeSnapshot(t, tc.snap)
		desc, ok := refreshFreshness(now)
		if ok != tc.ok || !strings.Contains(desc, tc.want) {
			t.Errorf("%s: %q ok=%v, want ok=%v containing %q", tc.name, desc, ok, tc.ok, tc.want)
		}
	}
	if err := os.WriteFile(refreshSnapshotPath(), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if desc, ok := refreshFreshness(now); ok || !strings.HasPrefix(desc, "unreadable") {
		t.Fatalf("corrupt: %q ok=%v", desc, ok)
	}
}

// The inventory holds counts and letters only, never the token the pass used.
func TestRefreshInventoryHoldsNoSecrets(t *testing.T) {
	refreshStub(t, "alpha")
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	c.token = "gho_secret_token"
	_ = cmdRefresh(c, nil)
	data, err := os.ReadFile(refreshSnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "gho_") || strings.Contains(string(data), "jit-") {
		t.Fatalf("inventory leaked a credential: %s", data)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for k := range fields {
		switch k {
		case "at", "ok", "desired", "observed", "running", "replaced", "failed":
		default:
			t.Errorf("unexpected inventory field %q", k)
		}
	}
}

// A running runner the live supervisor is backing off still counts toward the
// pool: backoff narrows what refresh may replace, not what it observes.
func TestRefreshCountsRunningRunnerInBackoff(t *testing.T) {
	calls := refreshStub(t, "alpha beta")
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
	if text := readCalls(calls); strings.Contains(text, "compose") {
		t.Fatalf("refresh mutated the pool:\n%s", text)
	}
	s := readSnapshot(t)
	if !s.OK || !s.Observed || s.Desired != 2 || s.Running != 2 {
		t.Fatalf("snapshot=%+v", s)
	}
	if desc, ok := refreshFreshness(time.Now()); !ok || !strings.Contains(desc, "2/2 running") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// A running runner picked for image replacement still counts as running when
// the pass cannot get a token and so changes nothing.
func TestRefreshCountsDriftedRunnerWhenAuthFails(t *testing.T) {
	calls := refreshStub(t, "alpha")
	t.Setenv("CONFIGURED_IMAGE", "ghcr.io/example/old-runner:1")
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 1
	c.ClientID = ""
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh without a token reported success")
	}
	if text := readCalls(calls); strings.Contains(text, "compose") {
		t.Fatalf("refresh mutated the pool without a token:\n%s", text)
	}
	s := readSnapshot(t)
	if s.OK || !s.Observed || s.Desired != 1 || s.Running != 1 {
		t.Fatalf("snapshot=%+v", s)
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "FAILED: 1/1 running") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// A compose up that fails after starting some runners leaves those counted.
func TestRefreshCountsPartialStartsWhenComposeFails(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv("UP_DIR", state)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	stubDocker(t, `case "$1" in
  info) echo 27.0.0;;
  inspect)
    letter=${4#github-runner-mbp-}
    case "$3" in
      *State*) if [ -f "$UP_DIR/$letter" ]; then echo "running cid-$letter"; else echo "exited cid-$letter"; fi;;
      *Image*) echo "$CONFIGURED_IMAGE";;
      *) echo PATH=/usr/bin;;
    esac;;
  compose) : > "$UP_DIR/alpha"; echo "beta: failed to start" >&2; exit 1;;
esac
exit 0
`)
	stubJITTransport(t)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	c.token = "tok"
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh with a failed compose up reported success")
	}
	s := readSnapshot(t)
	if s.OK || !s.Observed || s.Desired != 2 || s.Running != 1 {
		t.Fatalf("snapshot=%+v", s)
	}
}

// A runner docker will not answer for makes the count unknown, not short.
func TestRefreshRecordsUnknownWhenInspectFails(t *testing.T) {
	useTempConfig(t)
	stubDocker(t, `case "$1" in
  info) echo 27.0.0;;
  inspect)
    case "$4" in
      *-beta) echo "error during connect" >&2; exit 1;;
      *) case "$3" in *State*) echo "running cid-alpha";; *Image*) echo "$CONFIGURED_IMAGE";; *) echo PATH=/usr/bin;; esac;;
    esac;;
esac
exit 0
`)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	c := defaultConfig()
	c.Org = "acme"
	c.LinuxCount = 2
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh with an uninspectable runner reported success")
	}
	s := readSnapshot(t)
	if s.OK || s.Observed || s.Desired != 2 {
		t.Fatalf("snapshot=%+v", s)
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "running unknown") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}

// The fleet lock covers observation through publication, even if the old
// generation counter is lost or rewound during a pass.
func TestRefreshPublicationHoldsFleetLockDespiteCounterDamage(t *testing.T) {
	for _, damage := range []string{"missing", "rewound"} {
		t.Run(damage, func(t *testing.T) {
			refreshStub(t, "alpha")
			if damage == "rewound" {
				if err := os.WriteFile(filepath.Join(configDir(), "refresh.generation"), []byte("1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			unlock, err := lockFile(fleetLockPath(), true)
			if err != nil {
				t.Fatal(err)
			}
			if err := beginRefreshSnapshot(); err != nil {
				t.Fatal(err)
			}
			c := defaultConfig()
			c.Org, c.LinuxCount = "acme", 1
			if err := refreshPool(c, nil); err != nil {
				t.Fatal(err)
			}
			if _, ok := refreshFreshness(time.Now()); ok {
				t.Fatal("pending pass reported healthy")
			}
			if err := writeRefreshSnapshot(refreshSnapshot{At: time.Now().Add(time.Hour), OK: true, Desired: 1, Observed: true, Running: 1}); err != nil {
				t.Fatal(err)
			}
			unlock()
			t.Setenv("RUNNING", "")
			if err := refreshPool(c, nil); err == nil {
				t.Fatal("failed replacement reported success")
			}
			s := readSnapshot(t)
			if s.OK || !s.Observed || s.Running != 0 {
				t.Fatalf("newer shortfall lost: %+v", s)
			}
		})
	}
}

func TestRefreshConcurrentPassCannotOvertakeObservation(t *testing.T) {
	refreshStub(t, "alpha")
	dir := t.TempDir()
	t.Setenv("OBS_FIXTURE", dir)
	stubDocker(t, `case "$1" in
 info) echo 27.0.0;;
 inspect)
   case "$3" in
    *State*)
      if [ -f "$OBS_FIXTURE/exited" ]; then echo 'exited cid';
      else
        if [ -f "$OBS_FIXTURE/seen" ]; then
          : > "$OBS_FIXTURE/blocked"
          while [ ! -f "$OBS_FIXTURE/release" ]; do /bin/sleep 0.02; done
        fi
        : > "$OBS_FIXTURE/seen"
        echo 'running cid'
      fi;;
    *Image*) echo "$CONFIGURED_IMAGE";;
    *) echo PATH=/usr/bin;;
   esac;;
esac
exit 0
`)
	release := filepath.Join(dir, "release")
	defer func() {
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Errorf("release blocked observation: %v", err)
		}
	}()
	c := defaultConfig()
	c.Org, c.LinuxCount = "acme", 1
	done := make(chan error, 1)
	go func() { done <- refreshPool(c, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for !fileExists(filepath.Join(dir, "blocked")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !fileExists(filepath.Join(dir, "blocked")) {
		t.Fatal("first pass did not reach final observation")
	}
	if err := os.WriteFile(filepath.Join(configDir(), "refresh.generation"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(configDir(), "refresh.generation")); err != nil {
		t.Fatal(err)
	}
	if err := refreshPool(c, nil); err != nil {
		t.Fatal(err)
	}
	if s := readSnapshot(t); s.OK || s.Observed {
		t.Fatalf("overlapping pass published a healthy observation: %+v", s)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first pass did not finish")
	}
	if err := os.WriteFile(filepath.Join(dir, "exited"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := refreshPool(c, nil); err == nil {
		t.Fatal("shortfall reported success")
	}
	if s := readSnapshot(t); s.OK || !s.Observed || s.Running != 0 {
		t.Fatalf("newer shortfall lost: %+v", s)
	}
}

func TestRefreshMarkerLossAfterFailedPublicationDoesNotRestoreOldInventory(t *testing.T) {
	refreshStub(t, "alpha")
	storeSnapshot(t, refreshSnapshot{At: time.Now(), OK: true, Desired: 1, Observed: true, Running: 1})
	unlock, lockErr := lockFile(fleetLockPath(), true)
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	if err := beginRefreshSnapshot(); err != nil {
		t.Fatal(err)
	}
	invalidated, lockErr := os.ReadFile(refreshSnapshotPath())
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	if err := os.Remove(refreshSnapshotPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(refreshSnapshotPath(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeRefreshSnapshot(refreshSnapshot{At: time.Now(), Desired: 1, Observed: true}); err == nil {
		t.Fatal("publication unexpectedly succeeded")
	}
	if err := os.Remove(refreshSnapshotPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refreshSnapshotPath(), invalidated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(refreshPendingPath()); err != nil {
		t.Fatal(err)
	}
	unlock()
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "FAILED") {
		t.Fatalf("status=%q ok=%v", desc, ok)
	}
}

func TestRefreshInvalidationFailureStopsBeforeDocker(t *testing.T) {
	refreshStub(t, "alpha")
	if err := os.Mkdir(refreshSnapshotPath(), 0700); err != nil {
		t.Fatal(err)
	}
	stubDocker(t, `: > "$DOCKER_ARGS"
exit 0
`)
	c := defaultConfig()
	c.Org, c.LinuxCount = "acme", 1
	if err := cmdRefresh(c, nil); err == nil {
		t.Fatal("refresh succeeded without invalidating its inventory")
	}
	if fileExists(os.Getenv("DOCKER_ARGS")) {
		t.Fatal("refresh inspected Docker after invalidation failed")
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "publication incomplete") {
		t.Fatalf("status=%q ok=%v", desc, ok)
	}
}

func TestRefreshRejectsMalformedInventorySemantics(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"missing desired":         `{"at":"2026-01-01T00:00:00Z","ok":true,"observed":true,"running":0}`,
		"missing observed":        `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":0,"running":0}`,
		"missing running":         `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":0,"observed":true}`,
		"missing ok":              `{"at":"2026-01-01T00:00:00Z","desired":0,"observed":true,"running":0}`,
		"null boolean":            `{"at":"2026-01-01T00:00:00Z","ok":null,"desired":0,"observed":true,"running":0}`,
		"negative desired":        `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":-1,"observed":true,"running":0}`,
		"negative running":        `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":1,"observed":true,"running":-1}`,
		"running exceeds desired": `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":1,"observed":true,"running":99}`,
		"desired exceeds pool":    `{"at":"2026-01-01T00:00:00Z","ok":true,"desired":999,"observed":true,"running":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(refreshSnapshotPath(), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if desc, ok := refreshFreshness(time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)); ok || !strings.HasPrefix(desc, "unreadable") {
				t.Fatalf("status=%q ok=%v", desc, ok)
			}
		})
	}
}

func TestRefreshFailedPublicationRemainsUnknown(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(strconv.FormatBool(damaged), func(t *testing.T) {
			refreshStub(t, "alpha")
			storeSnapshot(t, refreshSnapshot{At: time.Now(), OK: true, Desired: 1, Observed: true, Running: 1})
			if damaged {
				if err := os.WriteFile(refreshSnapshotPath(), []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			unlock, err := lockFile(fleetLockPath(), true)
			if err != nil {
				t.Fatal(err)
			}
			if err := beginRefreshSnapshot(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(refreshSnapshotPath()); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(refreshSnapshotPath(), 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeRefreshSnapshot(refreshSnapshot{At: time.Now(), Desired: 1, Observed: true}); err == nil {
				t.Fatal("publication unexpectedly succeeded")
			}
			if err := os.Remove(refreshSnapshotPath()); err != nil {
				t.Fatal(err)
			}
			data := []byte(`{"at":"2099-01-01T00:00:00Z","ok":true,"desired":1,"observed":true,"running":1}`)
			if err := os.WriteFile(refreshSnapshotPath(), data, 0600); err != nil {
				t.Fatal(err)
			}
			unlock()
			if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "publication incomplete") {
				t.Fatalf("status=%q ok=%v", desc, ok)
			}
			storeSnapshot(t, refreshSnapshot{At: time.Now(), Desired: 1, Observed: true})
			if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "0/1 running") {
				t.Fatalf("recovery=%q ok=%v", desc, ok)
			}
		})
	}
}

func TestRefreshRechecksKeptRunnerAfterReplacement(t *testing.T) {
	useTempConfig(t)
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "alpha"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UP_DIR", state)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	stubDocker(t, `case "$1" in
  info) echo 27.0.0;;
  inspect)
    letter=${4#github-runner-mbp-}
    case "$3" in
      *State*) if [ -f "$UP_DIR/$letter" ]; then echo "running cid-$letter"; else echo "exited cid-$letter"; fi;;
      *Image*) echo "$CONFIGURED_IMAGE";;
      *) echo PATH=/usr/bin;;
    esac;;
  ps)
    letter=${3#name=^github-runner-mbp-}; letter=${letter%$}
    if [ -f "$UP_DIR/$letter" ]; then echo "github-runner-mbp-$letter"; fi;;
  compose)
    /bin/rm -f "$UP_DIR/alpha"
    for arg in "$@"; do
      case "$arg" in github-runner-mbp-*) : > "$UP_DIR/${arg#github-runner-mbp-}";; esac
    done;;
esac
exit 0
`)
	stubJITTransport(t)
	c := defaultConfig()
	c.Org, c.LinuxCount, c.token = "acme", 2, "tok"
	if err := cmdRefresh(c, nil); err != nil {
		t.Fatal(err)
	}
	s := readSnapshot(t)
	if !s.Observed || s.Running != 1 || !reflect.DeepEqual(s.Replaced, []string{"beta"}) {
		t.Fatalf("kept runner exit was missed: %+v", s)
	}
	if desc, ok := refreshFreshness(time.Now()); ok || !strings.Contains(desc, "1/2 running") {
		t.Fatalf("freshness=%q ok=%v", desc, ok)
	}
}
