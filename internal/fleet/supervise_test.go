//go:build darwin || linux

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSupervisor drives the supervisor loop with a stubbed event stream and a
// recording replace step. Every stub runs on the supervisor's goroutine.
type fakeSupervisor struct {
	*supervisor
	mu      sync.Mutex
	calls   [][]string
	streams chan chan dieEvent
	callCh  chan []string
	sinces  chan time.Time
}

func newFakeSupervisor(t *testing.T, linuxCount int, replace func([]string) (replaceResult, error)) *fakeSupervisor {
	t.Helper()
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fakeSupervisor{streams: make(chan chan dieEvent, 4), callCh: make(chan []string, 64), sinces: make(chan time.Time, 16)}
	s := newSupervisor(func() (*Config, error) {
		c := defaultConfig()
		c.Org = "acme"
		c.LinuxCount = linuxCount
		return c, nil
	})
	s.probe = func(context.Context) error { return nil }
	s.listPresent = func(context.Context) ([]string, error) { return Letters[:linuxCount], nil }
	s.subscribe = func(ctx context.Context, since time.Time) (*eventStream, error) {
		select {
		case f.sinces <- since:
		default:
		}
		select {
		case ch := <-f.streams:
			return &eventStream{C: ch, err: errors.New("stub stream ended")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.replace = func(_ context.Context, letters []string) (replaceResult, error) {
		f.mu.Lock()
		f.calls = append(f.calls, letters)
		f.mu.Unlock()
		f.callCh <- letters
		return replace(letters)
	}
	s.coalesce = 20 * time.Millisecond
	s.retryBase = 50 * time.Millisecond
	s.retryMax = 200 * time.Millisecond
	s.streamBase = 10 * time.Millisecond
	f.supervisor = s
	return f
}

// start runs the supervisor until the test ends.
func (f *fakeSupervisor) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func (f *fakeSupervisor) nextCall(t *testing.T) []string {
	t.Helper()
	select {
	case c := <-f.callCh:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no replacement pass")
		return nil
	}
}

func (f *fakeSupervisor) noCall(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case c := <-f.callCh:
		t.Fatalf("unexpected replacement pass for %v", c)
	case <-time.After(d):
	}
}

func allRunning([]string) (replaceResult, error) { return replaceResult{}, nil }

func TestParseDieEvent(t *testing.T) {
	ev, ok := parseDieEvent("5000000123 c0ffee github-runner-mbp-beta 0", time.Unix(99, 0))
	if !ok || ev.id != "c0ffee" || ev.name != "github-runner-mbp-beta" || ev.exitCode != "0" ||
		!ev.at.Equal(time.Unix(5, 123)) || !ev.received.Equal(time.Unix(99, 0)) {
		t.Fatalf("ev=%+v ok=%v", ev, ok)
	}
	// The daemon's time is kept apart from the arrival time; a missing exit
	// code is kept as text rather than splitting into a bogus name.
	ev, ok = parseDieEvent("7000000000 c0ffee github-runner-mbp-alpha <no value>", time.Unix(99, 0))
	if !ok || ev.name != "github-runner-mbp-alpha" || ev.exitCode != "<no value>" || !ev.at.Equal(time.Unix(7, 0)) {
		t.Fatalf("ev=%+v ok=%v", ev, ok)
	}
	for _, line := range []string{"  ", "github-runner-mbp-beta 0", "123", "123 c0ffee"} {
		if _, ok := parseDieEvent(line, time.Now()); ok {
			t.Fatalf("%q parsed as an event", line)
		}
	}
	for name, want := range map[string]string{
		"github-runner-mbp-alpha": "alpha",
		"github-runner-mbp-nope":  "",
		"docker-prune-carey-mac":  "",
		"some-other-container":    "",
	} {
		if got, _ := runnerLetter(name); got != want {
			t.Errorf("runnerLetter(%q)=%q want %q", name, got, want)
		}
	}
}

// A new stream first checks every configured runner (catching exits missed
// while it was down), then replaces only configured runners that die.
func TestSupervisorReplacesConfiguredRunnerOnDieEvent(t *testing.T) {
	f := newFakeSupervisor(t, 2, allRunning)
	events := make(chan dieEvent, 8)
	f.streams <- events
	f.start(t)

	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Fatalf("connect check=%v want [alpha beta]", got)
	}
	now := time.Now()
	events <- dieEvent{name: "github-runner-mbp-gamma", exitCode: "0", at: now} // outside LINUX_COUNT
	events <- dieEvent{name: "some-job-container", exitCode: "1", at: now}
	f.noCall(t, 200*time.Millisecond)

	events <- dieEvent{name: "github-runner-mbp-beta", exitCode: "0", at: time.Now()}
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"beta"}) {
		t.Fatalf("event pass=%v want [beta]", got)
	}
}

// Deaths that arrive together are replaced in one pass, not one per event.
func TestSupervisorCoalescesSimultaneousDeaths(t *testing.T) {
	f := newFakeSupervisor(t, 3, allRunning)
	f.coalesce = 200 * time.Millisecond
	events := make(chan dieEvent, 8)
	f.streams <- events
	f.start(t)
	f.nextCall(t)
	now := time.Now()
	events <- dieEvent{name: "github-runner-mbp-gamma", at: now}
	events <- dieEvent{name: "github-runner-mbp-alpha", at: now}
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha", "gamma"}) {
		t.Fatalf("pass=%v want [alpha gamma]", got)
	}
}

// GitHub (or docker) failures back off exponentially instead of retrying
// every loop iteration.
func TestSupervisorBacksOffOnReplaceFailure(t *testing.T) {
	f := newFakeSupervisor(t, 1, func([]string) (replaceResult, error) {
		return replaceResult{}, errors.New("no usable GitHub session")
	})
	f.streams <- make(chan dieEvent)
	f.start(t)

	var at []time.Time
	for range 4 {
		f.nextCall(t)
		at = append(at, time.Now())
	}
	// retryBase 50ms doubling, capped at 200ms: gaps of ≥50, ≥100, ≥200ms.
	for i, min := range []time.Duration{50, 100, 200} {
		if gap := at[i+1].Sub(at[i]); gap < min*time.Millisecond-5*time.Millisecond {
			t.Errorf("retry %d came after %s, want ≥%dms", i+1, gap, min)
		}
	}
	f.noCall(t, 150*time.Millisecond) // capped at 200ms: no retry sooner
}

func TestSupervisorBackoffCaps(t *testing.T) {
	s := newSupervisor(nil)
	for n, want := range map[int]time.Duration{
		0: 0, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		7: 5 * time.Minute, 1000: 5 * time.Minute,
	} {
		if got := s.backoff(n); got != want {
			t.Errorf("backoff(%d)=%s want %s", n, got, want)
		}
	}
}

// A runner that dies right after the supervisor started it is crash-looping
// (bad image, rejected JIT config): its next replacement waits.
func TestSupervisorQuickExitBacksOff(t *testing.T) {
	useTempConfig(t)
	s := newSupervisor(nil)
	start := time.Now()
	s.started["alpha"] = start
	s.onDie(dieEvent{name: "github-runner-mbp-alpha", exitCode: "1", received: start.Add(2 * time.Second)})
	if got := s.pending["alpha"].Sub(start.Add(2 * time.Second)); got != s.retryBase {
		t.Fatalf("quick exit retry in %s, want %s", got, s.retryBase)
	}
	// A runner that served a job resets the count and is replaced at once.
	s.started["alpha"] = start
	delete(s.pending, "alpha")
	at := start.Add(time.Minute)
	s.onDie(dieEvent{name: "github-runner-mbp-alpha", exitCode: "0", received: at})
	if s.failures["alpha"] != 0 || !s.pending["alpha"].Equal(at) {
		t.Fatalf("failures=%d pending=%v", s.failures["alpha"], s.pending["alpha"])
	}
}

// Lifetime and backoff come from when the event was received, not the
// daemon's timestamp: a Docker VM clock minutes ahead must not make a crash
// loop look like a finished job, nor one minutes behind push the retry back.
func TestSupervisorUsesReceiptTimeNotDaemonClock(t *testing.T) {
	useTempConfig(t)
	s := newSupervisor(nil)
	start := time.Now()
	s.started["alpha"] = start
	got := start.Add(time.Second)
	s.onDie(dieEvent{id: "c1", name: "github-runner-mbp-alpha", exitCode: "1",
		at: start.Add(10 * time.Minute), received: got})
	if s.failures["alpha"] != 1 {
		t.Fatalf("failures=%d: a 1s crash read as a long-lived runner from the daemon's skewed clock", s.failures["alpha"])
	}
	if want := got.Add(s.retryBase); !s.pending["alpha"].Equal(want) {
		t.Fatalf("retry at %v, want %v (receipt time plus backoff)", s.pending["alpha"], want)
	}
}

// A death whose container ID is not the tracked runner's belongs to a
// container a pass already replaced (replayed by --since, or delivered late).
// It must not count as a crash of the new one or drop it from tracking, even
// when the daemon's timestamp says it happened after the replacement started.
// The letter is only re-checked, with no backoff, in case the tracked ID is
// stale.
func TestSupervisorIgnoresDeathOfAlreadyReplacedContainer(t *testing.T) {
	useTempConfig(t)
	s := newSupervisor(nil)
	start := time.Now()
	s.started["alpha"] = start
	s.ids["alpha"] = "new"
	s.up["alpha"] = true
	now := start.Add(time.Second)
	s.onDie(dieEvent{id: "old", name: "github-runner-mbp-alpha", exitCode: "137",
		at: start.Add(time.Hour), received: now})
	if s.failures["alpha"] != 0 || !s.up["alpha"] || s.ids["alpha"] != "new" {
		t.Fatalf("stale death acted on: failures=%d up=%v ids=%v", s.failures["alpha"], s.up, s.ids)
	}
	if _, ok := s.started["alpha"]; !ok {
		t.Fatal("stale death forgot the replacement's start time")
	}
	if at, ok := s.pending["alpha"]; !ok || !at.Equal(now) {
		t.Fatalf("pending=%v: want a plain re-check at %v", s.pending, now)
	}
	// The tracked container's own death is acted on.
	s.onDie(dieEvent{id: "new", name: "github-runner-mbp-alpha", exitCode: "1", received: now})
	if s.failures["alpha"] != 1 || s.up["alpha"] {
		t.Fatalf("tracked death ignored: failures=%d up=%v", s.failures["alpha"], s.up)
	}
}

// The subscription starts before the connect check (--since), so a runner
// that dies after it was checked but before `docker events` reached the
// daemon is still replaced: the daemon replays the death once connected.
func TestSupervisorSubscriptionCoversItsOwnStartup(t *testing.T) {
	f := newFakeSupervisor(t, 1, allRunning)
	events := make(chan dieEvent, 8)
	f.streams <- events
	before := time.Now()
	f.start(t)
	var since time.Time
	select {
	case since = <-f.sinces:
	case <-time.After(5 * time.Second):
		t.Fatal("no subscription")
	}
	if !since.Before(before) || before.Sub(since) > f.replay+time.Second {
		t.Fatalf("subscribed from %s, want about %s before %s", since, f.replay, before)
	}
	f.nextCall(t) // connect check: alpha is running
	// The subscription only now takes effect and replays a death that
	// happened between the check and the connection.
	events <- dieEvent{name: "github-runner-mbp-alpha", exitCode: "0", at: since.Add(f.replay)}
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Fatalf("replayed death pass=%v want [alpha]", got)
	}
}

// A subscription that fails as soon as it starts never touches the heartbeat,
// however often it reconnects, so status and refresh do not report a dead
// stream as live. One that stays open for a heartbeat does.
func TestSupervisorHeartbeatNeedsAStreamThatStaysUp(t *testing.T) {
	f := newFakeSupervisor(t, 1, allRunning)
	f.heartbeat = 40 * time.Millisecond
	f.streamMax = 10 * time.Millisecond
	var subs atomic.Int32
	f.subscribe = func(context.Context, time.Time) (*eventStream, error) {
		subs.Add(1)
		ch := make(chan dieEvent)
		close(ch)
		return &eventStream{C: ch, err: errors.New("docker events: daemon refused")}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = f.run(ctx) }()
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done
	if subs.Load() < 3 {
		t.Fatalf("only %d subscriptions: reconnect loop not exercised", subs.Load())
	}
	if _, err := os.Stat(supervisorHeartbeatPath()); !os.IsNotExist(err) {
		t.Fatalf("heartbeat written by a stream that never stayed up (stat err=%v)", err)
	}

	f2 := newFakeSupervisor(t, 1, allRunning)
	f2.heartbeat = 40 * time.Millisecond
	f2.streams <- make(chan dieEvent)
	f2.start(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(supervisorHeartbeatPath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a stream that stayed open never wrote the heartbeat")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// When the stream ends the supervisor reconnects and re-checks the pool,
// catching anything that exited while it was not listening.
func TestSupervisorReconnectsAndRechecksAfterStreamEnds(t *testing.T) {
	f := newFakeSupervisor(t, 1, allRunning)
	first := make(chan dieEvent)
	f.streams <- first
	f.start(t)
	f.nextCall(t)
	close(first)
	f.streams <- make(chan dieEvent)
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Fatalf("reconnect check=%v want [alpha]", got)
	}
}

// An unreachable daemon keeps the supervisor from replacing anything: it
// retries the connection with backoff instead.
func TestSupervisorWaitsForDaemon(t *testing.T) {
	f := newFakeSupervisor(t, 1, allRunning)
	var probes atomic.Int32
	f.probe = func(context.Context) error {
		probes.Add(1)
		return errors.New("Cannot connect to the Docker daemon")
	}
	f.streamMax = 40 * time.Millisecond
	f.start(t)
	f.noCall(t, 300*time.Millisecond)
	if n := probes.Load(); n > 12 {
		t.Fatalf("%d daemon probes in 300ms: reconnect is not backing off", n)
	}
}

func TestSupervisorStateFromHeartbeat(t *testing.T) {
	useTempConfig(t)
	now := time.Now()
	if desc, live := supervisorState(now); live || !strings.Contains(desc, "not running") {
		t.Fatalf("no heartbeat: %q live=%v", desc, live)
	}
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(supervisorHeartbeatPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, live := supervisorState(now); !live {
		t.Fatal("fresh heartbeat reads as not live")
	}
	old := now.Add(-supervisorStaleAfter - time.Second)
	if err := os.Chtimes(supervisorHeartbeatPath(), old, old); err != nil {
		t.Fatal(err)
	}
	if desc, live := supervisorState(now); live || !strings.Contains(desc, "stale") {
		t.Fatalf("old heartbeat: %q live=%v", desc, live)
	}
}

// A daemon that stops between `docker info` and the inspects must leave the
// runner alone, not read as "missing" and mint a JIT config.
func TestContainerStateDaemonUnreachableIsUnknown(t *testing.T) {
	stubDocker(t, "echo 'Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?' >&2\nexit 1\n")
	c := defaultConfig()
	if got := c.containerState("alpha"); got != stateUnknown {
		t.Fatalf("state=%q want %q", got, stateUnknown)
	}
	if got := c.linuxNeedsReplacement([]string{"alpha"}); len(got) != 0 {
		t.Fatalf("replaced %v while the daemon was unreachable", got)
	}
}

// supervisorDockerStub is a docker CLI whose `events` subscription reports
// beta's container dying once the connect check is done, and which records
// every invocation in $DOCKER_ARGS. Runner state lives in $RUNNER_STATE:
// a "<letter>-exited" file means that container has exited. $STUB_POOL lists
// the letters whose containers exist, for a prefix-wide `docker ps`.
const supervisorDockerStub = `printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$1" in
  info) echo 27.0.0; exit 0;;
  events)
    if [ -n "$KILL_AFTER" ]; then
      /bin/sleep "$KILL_AFTER"
      : > "$RUNNER_STATE/beta-exited"
      echo EVENT-EMITTED >> "$DOCKER_ARGS"
      echo "$(/bin/date +%s)000000000 cid-beta github-runner-mbp-beta 0"
    fi
    exec /bin/sleep 60
    ;;
  inspect)
    letter=${4#github-runner-mbp-}
    case "$3" in
      *State*) if [ -f "$RUNNER_STATE/$letter-exited" ]; then echo "exited cid-$letter"; else echo "running cid-$letter"; fi;;
      *Image*) echo "$CONFIGURED_IMAGE";;
      *) echo PATH=/usr/bin;;
    esac
    ;;
  ps)
    if [ "$2" = -a ]; then
      for l in $STUB_POOL; do
        if [ -f "$RUNNER_STATE/$l-exited" ]; then st=exited; else st=running; fi
        echo "github-runner-mbp-$l $st"
      done
      exit 0
    fi
    letter=${3#name=^github-runner-mbp-}
    letter=${letter%$}
    for l in ${letter:-$STUB_POOL}; do
      [ -f "$RUNNER_STATE/$l-exited" ] || printf 'github-runner-mbp-%s\n' "$l"
    done
    ;;
  compose)
    for arg in "$@"; do
      case "$arg" in github-runner-mbp-*) /bin/rm -f "$RUNNER_STATE/${arg#github-runner-mbp-}-exited";; esac
    done
    ;;
esac
exit 0
`

func dockerStubSupervisor(t *testing.T, linuxCount int, killAfter string) (s *supervisor, calls string, minted *[]string) {
	s, calls, minted, _ = dockerStubSupervisorCount(t, linuxCount, killAfter)
	return s, calls, minted
}

// dockerStubSupervisorCount is dockerStubSupervisor with LINUX_COUNT
// adjustable while the supervisor runs, as `fleety <n>` would change it.
func dockerStubSupervisorCount(t *testing.T, linuxCount int, killAfter string) (s *supervisor, calls string, minted *[]string, count *atomic.Int32) {
	t.Helper()
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	calls = filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", calls)
	t.Setenv("RUNNER_STATE", t.TempDir())
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	t.Setenv("KILL_AFTER", killAfter)
	t.Setenv("STUB_POOL", strings.Join(Letters[:linuxCount], " "))
	stubDocker(t, supervisorDockerStub)
	minted = stubJITTransport(t)
	count = new(atomic.Int32)
	count.Store(int32(linuxCount))
	s = newSupervisor(func() (*Config, error) {
		c := defaultConfig()
		c.Org = "acme"
		c.LinuxCount = int(count.Load())
		c.token = "tok" // skip OAuth: the event path is under test
		return c, nil
	})
	return s, calls, minted, count
}

// stubJITTransport answers generate-jitconfig in-process, like stubJIT but
// without a listening socket, and returns the runner names it minted.
func stubJITTransport(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	var minted []string
	old := httpClient
	httpClient = &http.Client{Timeout: httpTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runners") {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"total_count":0,"runners":[]}`)), Request: r}, nil
		}
		var body struct {
			Name string `json:"name"`
		}
		if !strings.HasSuffix(r.URL.Path, "/generate-jitconfig") || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
		}
		mu.Lock()
		minted = append(minted, body.Name)
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"encoded_jit_config":"jit-` + body.Name + `"}`)),
			Request:    r,
		}, nil
	})}
	t.Cleanup(func() { httpClient = old })
	return &minted
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func runFor(t *testing.T, s *supervisor, until func() bool, limit time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.run(ctx)
	}()
	deadline := time.Now().Add(limit)
	for !until() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop on cancel")
	}
}

func readCalls(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// End to end against a stubbed `docker events`: killing an idle runner
// recreates exactly that runner with one fresh JIT config, with no scheduled
// refresh involved.
func TestSupervisorReplacesRunnerFromDockerEventStream(t *testing.T) {
	s, calls, minted := dockerStubSupervisor(t, 3, "1")
	const up = "up -d --force-recreate github-runner-mbp-beta"
	runFor(t, s, func() bool { return strings.Contains(readCalls(calls), up) }, 15*time.Second)

	text := readCalls(calls)
	ev := strings.Index(text, "EVENT-EMITTED")
	at := strings.Index(text, up)
	if ev < 0 || at < ev {
		t.Fatalf("beta was not recreated after its die event:\n%s", text)
	}
	if want := []string{"mbp-linux-beta"}; !reflect.DeepEqual(*minted, want) {
		t.Fatalf("minted=%v want %v", *minted, want)
	}
	if strings.Count(text, "--force-recreate") != 1 {
		t.Fatalf("expected one recreate:\n%s", text)
	}
	if strings.Contains(text, "docker-prune") {
		t.Fatalf("housekeeping on the supervisor's replacement path:\n%s", text)
	}
}

// A quiet pool costs no `docker inspect` after the connect check: only the
// event subscription and one `docker ps` audit per heartbeat. The connect
// check is one state inspect per runner; drift is left to the scheduled
// reconcile.
func TestSupervisorIdlePoolMakesNoInspectCalls(t *testing.T) {
	s, calls, minted := dockerStubSupervisor(t, 8, "")
	s.heartbeat = 50 * time.Millisecond
	start := time.Now()
	runFor(t, s, func() bool { return time.Since(start) > time.Second }, 2*time.Second)

	lines := strings.Split(strings.TrimSpace(readCalls(calls)), "\n")
	counts := map[string]int{}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) > 0 {
			counts[f[0]]++
		}
	}
	// Connect check: one state inspect for each of 8.
	if counts["inspect"] != 8 {
		t.Errorf("inspect calls=%d want 8 (connect check only): %v", counts["inspect"], counts)
	}
	if text := readCalls(calls); strings.Contains(text, "{{.Config.Image}}") || strings.Contains(text, "{{.Config.Env}}") {
		t.Errorf("drift inspects on the event path:\n%s", text)
	}
	// info: the session's daemon check and the connect pass's own check.
	if counts["events"] != 1 || counts["compose"] != 0 || counts["info"] != 2 {
		t.Errorf("unexpected docker traffic while idle: %v", counts)
	}
	if counts["ps"] < 3 {
		t.Errorf("ps calls=%d: heartbeat audit is not running", counts["ps"])
	}
	if len(*minted) != 0 {
		t.Errorf("minted %v on a healthy pool", *minted)
	}
	if _, err := os.Stat(supervisorHeartbeatPath()); err != nil {
		t.Errorf("no heartbeat written: %v", err)
	}
}

// The supervisor and an interactive run must never mint the same letter at
// once: while another process holds fleet.lock, the supervisor waits and then
// re-checks, so a runner the other run already replaced is left alone.
func TestSupervisorWaitsForFleetLockAndRechecks(t *testing.T) {
	s, calls, minted := dockerStubSupervisor(t, 1, "")
	if err := os.WriteFile(filepath.Join(os.Getenv("RUNNER_STATE"), "alpha-exited"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		// The "interactive run": replace alpha itself, then release the lock.
		time.Sleep(500 * time.Millisecond)
		_ = os.Remove(filepath.Join(os.Getenv("RUNNER_STATE"), "alpha-exited"))
		unlock()
		close(released)
	}()
	runFor(t, s, func() bool {
		select {
		case <-released:
			return strings.Count(readCalls(calls), "inspect") >= 1
		default:
			return false
		}
	}, 10*time.Second)
	if len(*minted) != 0 {
		t.Fatalf("supervisor minted %v for a runner the lock holder already replaced", *minted)
	}
	if !strings.Contains(readCalls(calls), "inspect --format {{.State.Status}} {{.Id}} github-runner-mbp-alpha") {
		t.Fatalf("alpha was not re-checked after the lock was released:\n%s", readCalls(calls))
	}
}

// A runner whose image drifted is still running and serving: the event path
// leaves it for the scheduled reconcile instead of recreating it.
func TestSupervisorLeavesDriftToTheReconcile(t *testing.T) {
	s, calls, minted := dockerStubSupervisor(t, 2, "")
	t.Setenv("CONFIGURED_IMAGE", "ghcr.io/example/other:1")
	start := time.Now()
	runFor(t, s, func() bool { return time.Since(start) > 500*time.Millisecond }, 2*time.Second)
	if text := readCalls(calls); strings.Contains(text, "compose") || len(*minted) != 0 {
		t.Fatalf("event path recreated a drifted runner (minted %v):\n%s", *minted, text)
	}
}

// LINUX_COUNT lowered while the supervisor waits for fleet.lock: the runner
// that is no longer wanted must not be recreated from the count read before
// the wait.
func TestSupervisorRereadsCountUnderFleetLock(t *testing.T) {
	s, calls, minted, count := dockerStubSupervisorCount(t, 2, "")
	if err := os.WriteFile(filepath.Join(os.Getenv("RUNNER_STATE"), "beta-exited"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(fleetLockPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		// The "interactive run": `fleety 1` tears beta down and lowers the
		// count while the supervisor waits for the lock.
		time.Sleep(500 * time.Millisecond)
		count.Store(1)
		unlock()
		close(released)
	}()
	runFor(t, s, func() bool {
		select {
		case <-released:
			return strings.Contains(readCalls(calls), "github-runner-mbp-alpha")
		default:
			return false
		}
	}, 10*time.Second)
	text := readCalls(calls)
	if len(*minted) != 0 || strings.Contains(text, "compose") {
		t.Fatalf("supervisor recreated a runner after the count dropped (minted %v):\n%s", *minted, text)
	}
	if strings.Contains(text, "inspect --format {{.State.Status}} {{.Id}} github-runner-mbp-beta") {
		t.Fatalf("beta was still inspected after the count dropped:\n%s", text)
	}
	if _, ok := s.pending["beta"]; ok {
		t.Fatal("beta still pending after it left LINUX_COUNT")
	}
}

// Single-use runners exit 0 after every job. Back-to-back short jobs must each
// be replaced at once: only a failing exit soon after start backs off.
func TestSupervisorShortSuccessfulJobsDoNotBackOff(t *testing.T) {
	f := newFakeSupervisor(t, 1, func(letters []string) (replaceResult, error) {
		return replaceResult{started: letters}, nil
	})
	f.retryBase = 2 * time.Second
	f.retryMax = 2 * time.Second
	events := make(chan dieEvent, 8)
	f.streams <- events
	f.start(t)
	f.nextCall(t) // connect check starts alpha
	for i := range 5 {
		died := time.Now()
		events <- dieEvent{name: "github-runner-mbp-alpha", exitCode: "0", at: died}
		if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha"}) {
			t.Fatalf("job %d: pass=%v want [alpha]", i, got)
		}
		if wait := time.Since(died); wait > time.Second {
			t.Fatalf("job %d: replaced after %s: a finished job was treated as a failure", i, wait)
		}
	}
	// A failing exit just as soon still backs off.
	events <- dieEvent{name: "github-runner-mbp-alpha", exitCode: "1", at: time.Now()}
	f.noCall(t, time.Second)
}

// A stream that has stopped delivering while the daemon still answers (hung
// connection, or a daemon restart it never saw) is caught by the heartbeat
// audit: the runner that vanished without a death is replaced on a fresh
// subscription, and the stale stream never renews the heartbeat.
func TestSupervisorAuditCatchesHungStream(t *testing.T) {
	f := newFakeSupervisor(t, 2, allRunning)
	f.heartbeat = 40 * time.Millisecond
	f.auditGrace = 20 * time.Millisecond
	var gone atomic.Bool
	f.listPresent = func(context.Context) ([]string, error) {
		if gone.Load() {
			return []string{"alpha"}, nil // beta died; the stream said nothing
		}
		return []string{"alpha", "beta"}, nil
	}
	f.streams <- make(chan dieEvent) // never delivers anything
	f.start(t)
	f.nextCall(t) // connect check: both running
	gone.Store(true)
	f.streams <- make(chan dieEvent)
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Fatalf("resubscribe check=%v want [alpha beta]", got)
	}
	if _, err := os.Stat(supervisorHeartbeatPath()); !os.IsNotExist(err) {
		t.Fatalf("heartbeat renewed by a stream that missed a death (stat err=%v)", err)
	}
}

// A death that lands just before the audit lists the pool, and is still in
// flight on the stream, is not mistaken for a hung stream.
func TestSupervisorAuditWaitsForInFlightDeath(t *testing.T) {
	f := newFakeSupervisor(t, 1, allRunning)
	f.heartbeat = 40 * time.Millisecond
	events := make(chan dieEvent, 8)
	var subs atomic.Int32
	sub := f.subscribe
	f.subscribe = func(ctx context.Context, since time.Time) (*eventStream, error) {
		subs.Add(1)
		return sub(ctx, since)
	}
	var once sync.Once
	f.listPresent = func(context.Context) ([]string, error) {
		once.Do(func() {
			go func() {
				time.Sleep(50 * time.Millisecond)
				events <- dieEvent{name: "github-runner-mbp-alpha", exitCode: "0", at: time.Now()}
			}()
		})
		return nil, nil
	}
	f.streams <- events
	f.start(t)
	f.nextCall(t)
	if got := f.nextCall(t); !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Fatalf("pass=%v want [alpha]", got)
	}
	if n := subs.Load(); n != 1 {
		t.Fatalf("%d subscriptions: an in-flight death was blamed on the stream", n)
	}
}

// A runner that an interactive `fleety <n>` tore down is meant to be gone: the
// audit must not read it as a death the stream missed.
func TestSupervisorAuditIgnoresRunnersOutsideCount(t *testing.T) {
	f := newFakeSupervisor(t, 2, allRunning)
	f.heartbeat = 40 * time.Millisecond
	f.auditGrace = 20 * time.Millisecond
	var count atomic.Int32
	count.Store(2)
	f.reload = func() (*Config, error) {
		c := defaultConfig()
		c.Org = "acme"
		c.LinuxCount = int(count.Load())
		return c, nil
	}
	var subs atomic.Int32
	sub := f.subscribe
	f.subscribe = func(ctx context.Context, since time.Time) (*eventStream, error) {
		subs.Add(1)
		return sub(ctx, since)
	}
	var lowered atomic.Bool
	f.listPresent = func(context.Context) ([]string, error) {
		if lowered.Load() {
			return []string{"alpha"}, nil
		}
		return []string{"alpha", "beta"}, nil
	}
	f.streams <- make(chan dieEvent)
	f.start(t)
	f.nextCall(t) // connect check: alpha and beta up
	count.Store(1)
	lowered.Store(true)
	time.Sleep(300 * time.Millisecond) // several audits
	if n := subs.Load(); n != 1 {
		t.Fatalf("%d subscriptions: a torn-down runner was blamed on the stream", n)
	}
	f.noCall(t, 50*time.Millisecond)
}

// A config read that fails during an audit must not read as an empty pool:
// the runners the audit watches stay tracked, so one that vanishes without a
// death on a hung stream is still replaced once the config reads again.
func TestSupervisorAuditKeepsTrackingWhenConfigUnreadable(t *testing.T) {
	f := newFakeSupervisor(t, 2, allRunning)
	f.heartbeat = 40 * time.Millisecond
	f.auditGrace = 20 * time.Millisecond
	var broken atomic.Bool
	f.reload = func() (*Config, error) {
		if broken.Load() {
			return nil, errors.New("fleety.conf: transient read error")
		}
		c := defaultConfig()
		c.Org = "acme"
		c.LinuxCount = 2
		return c, nil
	}
	var gone atomic.Bool
	f.listPresent = func(context.Context) ([]string, error) {
		if gone.Load() {
			return []string{"alpha"}, nil // beta died; the stream said nothing
		}
		return []string{"alpha", "beta"}, nil
	}
	f.streams <- make(chan dieEvent) // never delivers anything
	f.start(t)
	f.nextCall(t) // connect check: both running
	broken.Store(true)
	time.Sleep(150 * time.Millisecond) // audits and reconnects fail to read config
	gone.Store(true)
	time.Sleep(100 * time.Millisecond)
	f.noCall(t, 10*time.Millisecond)
	broken.Store(false)
	f.streams <- make(chan dieEvent)
	if got := f.nextCall(t); !containsStr(got, "beta") {
		t.Fatalf("pass=%v: beta, gone without a death, was not replaced", got)
	}
}

// When a pass is scheduled for multiple runners (e.g. startup or multi-exit),
// but only a subset needs replacement and that replacement fails, only the
// attempted runners must back off. The runners that were already running must
// remain up and tracked, not delayed by the failure.
func TestSupervisorFailureOnlyBacksOffAttemptedRunners(t *testing.T) {
	f := newFakeSupervisor(t, 2, func(letters []string) (replaceResult, error) {
		return replaceResult{
			attempted: []string{"alpha"},
		}, errors.New("cannot mint JIT config for alpha")
	})
	f.retryBase = 20 * time.Millisecond
	f.retryMax = 20 * time.Millisecond
	f.listPresent = func(context.Context) ([]string, error) {
		return []string{"beta"}, nil
	}
	ch := make(chan dieEvent, 2)
	f.streams <- ch
	f.start(t)

	got := f.nextCall(t)
	if !containsStr(got, "alpha") || !containsStr(got, "beta") {
		t.Fatalf("startup pass got %v; want both alpha and beta", got)
	}

	// Retry pass should only be for alpha, not beta.
	retry := f.nextCall(t)
	if len(retry) != 1 || retry[0] != "alpha" {
		t.Fatalf("retry pass got %v; want only [alpha]", retry)
	}
}

func TestSupervisorPartialAdmissionRetriesOnlyFailedListener(t *testing.T) {
	f := newFakeSupervisor(t, 2, func(letters []string) (replaceResult, error) {
		return replaceResult{attempted: []string{"alpha", "beta"}, started: []string{"alpha"},
				failed: []string{"beta"}, ids: map[string]string{"alpha": "alpha-exact-id"}, upAt: time.Now()},
			errors.New("beta admission failed")
	})
	f.retryBase, f.retryMax = 20*time.Millisecond, 20*time.Millisecond
	f.listPresent = func(context.Context) ([]string, error) { return []string{"alpha"}, nil }
	f.streams <- make(chan dieEvent, 2)
	f.start(t)
	first := f.nextCall(t)
	if len(first) != 2 {
		t.Fatalf("startup pass=%v, want both", first)
	}
	retry := f.nextCall(t)
	if len(retry) != 1 || retry[0] != "beta" {
		t.Fatalf("partial admission retried successful listener: %v", retry)
	}
}

// Only "no such container" means missing. Any other inspect failure (a broken
// CLI context, a socket error, a daemon that went away) leaves the runner
// alone rather than minting a JIT config for it.
func TestContainerStateTransportErrorIsUnknown(t *testing.T) {
	stubDocker(t, "echo 'error during connect: Get \"http://docker.sock/v1.47/containers/x/json\": EOF' >&2\nexit 1\n")
	c := defaultConfig()
	if got := c.containerState("alpha"); got != stateUnknown {
		t.Fatalf("state=%q want %q", got, stateUnknown)
	}
	if got := c.linuxNeedsReplacement([]string{"alpha"}); len(got) != 0 {
		t.Fatalf("replaced %v on a transport error", got)
	}
	stubDocker(t, "echo 'Error response from daemon: No such container: github-runner-mbp-alpha' >&2\nexit 1\n")
	if got := c.containerState("alpha"); got != "" {
		t.Fatalf("state=%q want missing", got)
	}
	stubDocker(t, "echo 'running 4f2a'\n")
	if st, id := c.containerInfo("alpha"); st != "running" || id != "4f2a" {
		t.Fatalf("info=%q %q", st, id)
	}
}

// A runner's lifetime starts when compose up returned, not when the pass
// began: a pass that waited 20s for fleet.lock and GitHub must not make a
// runner that crashed 2s after starting look like it served a job.
func TestSupervisorLifetimeStartsAfterComposeUp(t *testing.T) {
	upAt := time.Now().Add(20 * time.Second)
	f := newFakeSupervisor(t, 1, func(letters []string) (replaceResult, error) {
		return replaceResult{started: letters, upAt: upAt, ids: map[string]string{"alpha": "c1"}}, nil
	})
	f.pending["alpha"] = time.Now()
	f.runDue(context.Background())
	if !f.started["alpha"].Equal(upAt) || f.ids["alpha"] != "c1" || !f.up["alpha"] {
		t.Fatalf("started=%v ids=%v up=%v", f.started, f.ids, f.up)
	}
	f.onDie(dieEvent{id: "c1", name: "github-runner-mbp-alpha", exitCode: "1", received: upAt.Add(2 * time.Second)})
	if f.failures["alpha"] != 1 {
		t.Fatalf("failures=%d: a 2s crash was measured from the pass start", f.failures["alpha"])
	}
}

// A reconnect re-checks the pool, but must not push back a retry that is
// already waiting out its backoff.
func TestSupervisorReconnectKeepsRetryDeadline(t *testing.T) {
	f := newFakeSupervisor(t, 1, func([]string) (replaceResult, error) {
		return replaceResult{attempted: []string{"alpha"}}, errors.New("GitHub unreachable")
	})
	f.retryBase = 600 * time.Millisecond
	f.retryMax = 600 * time.Millisecond
	first := make(chan dieEvent)
	f.streams <- first
	f.start(t)
	f.nextCall(t)
	failedAt := time.Now()
	time.Sleep(400 * time.Millisecond)
	close(first) // the stream drops mid-backoff and reconnects at once
	f.streams <- make(chan dieEvent)
	f.nextCall(t)
	// Due 600ms after the failure. Rescheduling from the reconnect would
	// put it about 1000ms after.
	if gap := time.Since(failedAt); gap > 850*time.Millisecond {
		t.Fatalf("retry came %s after the failure: the reconnect postponed it", gap)
	}
}

// The supervisor publishes the letters it is backing off for the scheduled
// refresh, and removes the file once nothing is.
func TestSupervisorPublishesBackoff(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newSupervisor(nil)
	now := time.Now()
	s.failures["beta"] = 2
	s.pending["beta"] = now.Add(time.Minute)
	s.pending["alpha"] = now.Add(time.Minute) // a plain check, not a backoff
	s.failures["gamma"] = 1
	s.pending["gamma"] = now.Add(-time.Second) // backoff over: due now
	s.publishBackoff(now)
	if got := supervisorBackoff(now); !reflect.DeepEqual(got, []string{"beta"}) {
		t.Fatalf("published %v, want [beta]", got)
	}
	delete(s.pending, "beta")
	s.publishBackoff(now)
	if _, err := os.Stat(s.backoffPath); !os.IsNotExist(err) {
		t.Fatalf("backoff file kept with nothing backing off (stat err=%v)", err)
	}
}
