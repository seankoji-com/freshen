//go:build darwin || linux

package fleet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/log"
)

// `freshen fleet supervise` replaces each single-use Docker runner as soon as its
// container exits, instead of waiting for the next scheduled refresh. It holds
// one `docker events` subscription for container deaths and, for a configured
// letter, runs the same decide-and-provision step as `freshen fleet refresh`
// (replaceExited) under fleet.lock, without the drift checks. A quiet pool
// costs one `docker ps` per heartbeat and nothing else; that audit also catches
// a stream that has stopped delivering (see audit). The scheduled refresh stays
// as the backstop for whatever the supervisor cannot see, and for legacy-token
// and image drift.

const (
	runnerContainerPrefix = "github-runner-mbp-"

	// superviseHeartbeat is how often the supervisor audits the pool against
	// its event stream and touches its heartbeat file. Only a stream that has
	// stayed open for a whole heartbeat and passed the audit touches it, so a
	// subscription that fails as soon as it starts, or one that has silently
	// stopped delivering, never reads as live. A heartbeat older than
	// supervisorStaleAfter means the stream is down or the supervisor is stuck.
	superviseHeartbeat   = time.Minute
	supervisorStaleAfter = 3 * superviseHeartbeat
	// heartbeatLogEvery logs one liveness line per this many heartbeats, so
	// the log shows the supervisor is alive without growing by a line a minute.
	heartbeatLogEvery = 5
)

// dieEvent is one container death from `docker events`. id is the dying
// container's full ID; at is the daemon's timestamp, kept for logs only;
// received is when this process read the event. Lifetimes and backoff use
// received, so a daemon clock that is ahead or behind (the Docker VM drifts
// across sleep) cannot skew them.
type dieEvent struct {
	id, name, exitCode string
	at, received       time.Time
}

// eventStream is a live `docker events` subscription. C closes when the
// stream ends; err (valid after C closes) says why.
type eventStream struct {
	C   <-chan dieEvent
	err error
}

// dieEventFormat puts the daemon's timestamp and the container ID first: the
// name never contains spaces, and a missing exit code renders as
// "<no value>", which does. The ID is .Actor.ID: the legacy top-level .ID is
// gone from current Docker, and a template naming it fails the subscription.
const dieEventFormat = "{{.TimeNano}} {{.Actor.ID}} {{.Actor.Attributes.name}} {{.Actor.Attributes.exitCode}}"

// parseDieEvent reads one line of dieEventFormat output.
func parseDieEvent(line string, received time.Time) (dieEvent, bool) {
	f := strings.Fields(line)
	if len(f) < 3 {
		return dieEvent{}, false
	}
	ns, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return dieEvent{}, false
	}
	at := received
	if ns > 0 {
		at = time.Unix(0, ns)
	}
	return dieEvent{id: f[1], name: f[2], exitCode: strings.Join(f[3:], " "), at: at, received: received}, true
}

// runnerLetter maps a container name to its runner letter, if it is one of
// fleety's Docker runners.
func runnerLetter(name string) (string, bool) {
	l, ok := strings.CutPrefix(name, runnerContainerPrefix)
	if !ok || !containsStr(Letters, l) {
		return "", false
	}
	return l, true
}

// dockerDieEvents subscribes to container deaths from since onwards. Only
// names are filtered in Go: one subscription survives every container being
// recreated, and a death of some other container costs one ignored line.
//
// Start returning does not mean the CLI has reached the daemon yet. --since
// closes that gap: the daemon replays deaths from since, so one that lands
// between the connect check and the subscription taking effect still arrives.
func dockerDieEvents(ctx context.Context, since time.Time) (*eventStream, error) {
	cmd := exec.CommandContext(ctx, "docker", "events",
		"--since", strconv.FormatInt(since.Unix(), 10),
		"--filter", "type=container", "--filter", "event=die",
		"--format", dieEventFormat)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = cmdWaitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ch := make(chan dieEvent, 64)
	s := &eventStream{C: ch}
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if ev, ok := parseDieEvent(sc.Text(), time.Now()); ok {
				select {
				case ch <- ev:
				case <-ctx.Done():
				}
			}
		}
		err := cmd.Wait()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%s: %w", msg, err)
		}
		if err == nil {
			err = errors.New("docker events exited")
		}
		s.err = err
	}()
	return s, nil
}

// supervisor is the event loop behind `freshen fleet supervise`. Its side effects
// are fields so tests can drive it with a stubbed stream.
type supervisor struct {
	reload        func() (*Config, error)
	subscribe     func(ctx context.Context, since time.Time) (*eventStream, error)
	probe         func(ctx context.Context) error
	listPresent   func(ctx context.Context) ([]string, error)
	replace       func(ctx context.Context, letters []string) (replaceResult, error)
	heartbeatPath string
	backoffPath   string

	heartbeat time.Duration
	// coalesce gathers deaths that arrive together (a daemon stop kills every
	// runner) into one pass.
	coalesce time.Duration
	// replay is how far before each subscription the stream starts (--since),
	// covering the subscription's startup and some daemon clock skew.
	replay time.Duration
	// quickExit: a runner that fails (non-zero exit) sooner than this after
	// the supervisor started it did not serve a job, so its replacement backs
	// off. A clean exit is a finished job, however short, and is replaced at
	// once.
	quickExit time.Duration
	// auditGrace is how long the audit waits for the stream to deliver the
	// death of a runner it found gone, before deciding the stream missed it.
	auditGrace time.Duration
	// Replacement retries back off from retryBase, doubling to retryMax.
	retryBase, retryMax time.Duration
	// Stream reconnects back off from streamBase, doubling to streamMax; a
	// stream that stayed up for streamStable resets the delay.
	streamBase, streamMax, streamStable time.Duration

	pending  map[string]time.Time // letter → earliest time to (re)try it
	failures map[string]int       // letter → consecutive failed replacements
	started  map[string]time.Time // letter → when compose up started it
	// ids is the container ID of each runner a pass left running, so a death
	// can be matched to the container it belongs to.
	ids map[string]string
	// lastDeadID is the container ID of the most recent death processed for
	// each runner, so replayed duplicate events do not postpone retries.
	lastDeadID map[string]string
	// up is the letters the supervisor believes are running: a pass left them
	// up and no death has arrived since. The audit holds the stream to it.
	up      map[string]bool
	upSince time.Time
	beats   int
	// published is the backoff file's current content (see publishBackoff).
	published string
}

func newSupervisor(reload func() (*Config, error)) *supervisor {
	return &supervisor{
		reload:      reload,
		subscribe:   dockerDieEvents,
		probe:       probeDaemon,
		listPresent: presentRunners,
		replace: func(ctx context.Context, letters []string) (replaceResult, error) {
			return replaceUnderDeadline(ctx, reload, letters)
		},
		heartbeatPath: supervisorHeartbeatPath(),
		backoffPath:   supervisorBackoffPath(),
		heartbeat:     superviseHeartbeat,
		coalesce:      500 * time.Millisecond,
		replay:        10 * time.Second,
		quickExit:     15 * time.Second,
		auditGrace:    2 * time.Second,
		retryBase:     5 * time.Second,
		retryMax:      5 * time.Minute,
		streamBase:    time.Second,
		streamMax:     time.Minute,
		streamStable:  time.Minute,
		pending:       map[string]time.Time{},
		failures:      map[string]int{},
		started:       map[string]time.Time{},
		ids:           map[string]string{},
		lastDeadID:    map[string]string{},
		up:            map[string]bool{},
	}
}

// withOpCtx runs fn with opCtx bounded by parent and d, so SIGTERM and the
// per-pass deadline both stop docker, GitHub and lock waits.
func withOpCtx[T any](parent context.Context, d time.Duration, fn func() (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(parent, d)
	defer cancel()
	prev := opCtx
	opCtx = ctx
	defer func() { opCtx = prev }()
	return fn()
}

func probeDaemon(ctx context.Context) error {
	_, err := withOpCtx(ctx, queryTimeout, func() ([]byte, error) {
		out, err := runTimed(queryTimeout, "", true, "docker", "info", "--format", "{{.ServerVersion}}")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
		}
		return out, nil
	})
	return err
}

// presentRunners lists the letters whose runner container has not exited, in
// one `docker ps` rather than an inspect per runner. Paused, restarting and
// just-created containers count as present: the replacement step leaves them
// alone too, so the audit must not read them as missed deaths.
func presentRunners(ctx context.Context) ([]string, error) {
	return withOpCtx(ctx, queryTimeout, func() ([]string, error) {
		out, err := runTimed(queryTimeout, "", true, "docker", "ps", "-a",
			"--filter", "name=^"+runnerContainerPrefix, "--format", "{{.Names}} {{.State}}")
		if err != nil {
			return nil, fmt.Errorf("docker ps: %s: %w", strings.TrimSpace(string(out)), err)
		}
		var letters []string
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || f[1] == "exited" || f[1] == "dead" {
				continue
			}
			if l, ok := runnerLetter(f[0]); ok {
				letters = append(letters, l)
			}
		}
		return letters, nil
	})
}

// replaceUnderDeadline is one supervisor pass, bounded like a whole
// `freshen fleet refresh`. It waits for fleet.lock rather than skipping: the exit
// already happened, and the interactive run holding the lock may not cover it.
// The config is re-read once the lock is held, so a count lowered while it
// waited is honoured. Drift is left to the scheduled reconcile.
func replaceUnderDeadline(ctx context.Context, reload func() (*Config, error), letters []string) (replaceResult, error) {
	return withOpCtx(ctx, refreshDeadline, func() (replaceResult, error) {
		cfg, err := reload()
		if err != nil {
			return replaceResult{}, fmt.Errorf("load config: %w", err)
		}
		return cfg.replaceExited(letters, replaceOpts{block: true, reload: reload, track: true})
	})
}

// backoff is the wait before retry n (n ≥ 1) of a failed replacement.
func (s *supervisor) backoff(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := s.retryBase
	for i := 1; i < n && d < s.retryMax; i++ {
		d *= 2
	}
	return min(d, s.retryMax)
}

// schedule queues letter to be checked at now plus its backoff. A clean exit
// (failures == 0) resets pending to coalesce delay. For failures, it never
// pushes back a retry deadline that is already waiting out its backoff.
func (s *supervisor) schedule(letter string, now time.Time) {
	at := now.Add(s.backoff(s.failures[letter]))
	if s.failures[letter] == 0 {
		s.pending[letter] = at
		return
	}
	if cur, ok := s.pending[letter]; !ok || at.Before(cur) {
		s.pending[letter] = at
	}
}

// check queues letter to be checked at now, unless it is already queued. A
// reconnect or an audit asks "is it still up?"; that must neither delay a
// retry already due nor push back one waiting out its backoff.
func (s *supervisor) check(letter string, now time.Time) {
	if _, ok := s.pending[letter]; !ok {
		s.pending[letter] = now
	}
}

// onDie turns a container death into a pending replacement. A runner that
// fails right after the supervisor started it counts as a failure, so a
// crash-looping image or a rejected JIT config backs off instead of minting
// a registration every few seconds. Exit code 0 is a job that finished:
// single-use runners are meant to exit, and a queue of short jobs must not
// slow replenishment down.
func (s *supervisor) onDie(ev dieEvent) {
	l, ok := runnerLetter(ev.name)
	if !ok {
		return
	}
	now := ev.received
	if now.IsZero() {
		now = time.Now()
	}
	if ev.id != "" && s.lastDeadID[l] == ev.id {
		// Replayed duplicate death event we already handled.
		return
	}
	if cur := s.ids[l]; cur != "" && ev.id != "" && ev.id != cur {
		// Not the container a pass left running: the one it replaced,
		// replayed by --since or delivered late. It says nothing about the
		// current runner, so it changes no failure count or tracking. The
		// record may be stale, though (another fleety run recreated the
		// runner), so the letter is re-checked; a running runner costs one
		// inspect and is left alone.
		log.Debug("death of a container that is not the tracked runner; re-checking",
			"runner", ev.name, "container", shortID(ev.id), "tracked", shortID(cur))
		s.check(l, now)
		return
	}
	if ev.id != "" {
		s.lastDeadID[l] = ev.id
	}
	if ev.exitCode == "0" {
		s.failures[l] = 0
		delete(s.started, l)
	} else if st, ok := s.started[l]; ok {
		if lived := now.Sub(st); lived < s.quickExit {
			s.failures[l]++
			log.Warn("runner exited right after start; backing off",
				"runner", ev.name, "exit_code", ev.exitCode, "lived", lived.Round(time.Second),
				"retry_in", s.backoff(s.failures[l]))
		} else {
			s.failures[l] = 0
		}
		delete(s.started, l)
	}
	delete(s.ids, l)
	delete(s.up, l)
	log.Debug("runner exited", "runner", ev.name, "exit_code", ev.exitCode, "died_at", ev.at.Format(time.RFC3339))
	s.schedule(l, now)
	s.publishBackoff(now)
}

func shortID(id string) string { return id[:min(len(id), 12)] }

// fail backs off letters after a failed pass. One line per pass keeps the log
// bounded by the backoff, however long GitHub stays unreachable.
func (s *supervisor) fail(letters []string, err error) {
	now := time.Now()
	n := 0
	for _, l := range letters {
		s.failures[l]++
		n = max(n, s.failures[l])
		s.pending[l] = now.Add(s.backoff(s.failures[l]))
	}
	log.Error("could not replace runners; backing off",
		"runners", strings.Join(letters, ","), "attempt", n, "retry_in", s.backoff(n), "error", err)
}

// due returns the pending letters whose time has come, in pool order.
func (s *supervisor) due(now time.Time) []string {
	var out []string
	for _, l := range Letters {
		if at, ok := s.pending[l]; ok && !at.After(now) {
			out = append(out, l)
		}
	}
	return out
}

// nextDue is how long until the earliest pending letter is due.
func (s *supervisor) nextDue(now time.Time) (time.Duration, bool) {
	var next time.Time
	for _, at := range s.pending {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if next.IsZero() {
		return 0, false
	}
	return max(next.Sub(now), 0), true
}

// runDue replaces the due letters that are still inside LINUX_COUNT. The
// config is re-read here to skip letters that are plainly gone, and again
// under fleet.lock (replaceExited) for the decision itself.
func (s *supervisor) runDue(ctx context.Context) {
	due := s.due(time.Now())
	if len(due) == 0 {
		return
	}
	cfg, err := s.reload()
	if err != nil {
		s.fail(due, fmt.Errorf("load config: %w", err))
		return
	}
	if cfg.Org == "" {
		s.fail(due, errors.New("ORG is not set — run 'freshen fleet setup' first"))
		return
	}
	wanted := cfg.linuxLetters()
	var act []string
	for _, l := range due {
		if containsStr(wanted, l) {
			act = append(act, l)
		} else {
			delete(s.pending, l)
			delete(s.failures, l)
			delete(s.lastDeadID, l)
		}
	}
	if len(act) == 0 {
		return
	}
	res, err := s.replace(ctx, act)
	// A letter dropped under the lock is out of LINUX_COUNT whatever else
	// happened to the pass.
	for _, l := range res.dropped {
		delete(s.pending, l)
		delete(s.failures, l)
		delete(s.up, l)
		delete(s.ids, l)
		delete(s.lastDeadID, l)
	}
	if ctx.Err() != nil {
		return // shutting down or reconnecting: keep them pending
	}
	if err != nil {
		failed := act
		if len(res.attempted) > 0 {
			failed = res.attempted
			if len(res.started) > 0 {
				failed = nil
				for _, l := range res.attempted {
					if !containsStr(res.started, l) {
						failed = append(failed, l)
					}
				}
			}
			for _, l := range act {
				if !containsStr(failed, l) && !containsStr(res.dropped, l) {
					delete(s.pending, l)
					s.failures[l] = 0
					s.up[l] = true
					if id := res.ids[l]; id != "" {
						s.ids[l] = id
						delete(s.lastDeadID, l)
					}
				}
			}
		}
		for _, l := range res.started {
			upAt := res.upAt
			if upAt.IsZero() {
				upAt = time.Now()
			}
			s.started[l] = upAt
		}
		s.fail(failed, err)
		return
	}
	for _, l := range act {
		delete(s.pending, l)
		if !containsStr(res.failed, l) && !containsStr(res.started, l) {
			s.failures[l] = 0 // already running, or no longer wanted
		}
		if containsStr(res.failed, l) || containsStr(res.dropped, l) {
			delete(s.up, l)
			delete(s.ids, l)
		} else {
			s.up[l] = true
			if id := res.ids[l]; id != "" {
				s.ids[l] = id
				delete(s.lastDeadID, l)
			} else {
				delete(s.ids, l) // unknown: match any death
			}
		}
	}
	// A runner's lifetime starts when compose up returned, not when the pass
	// began: lock waits and GitHub calls before it are not time it was up.
	upAt := res.upAt
	if upAt.IsZero() {
		upAt = time.Now()
	}
	for _, l := range res.started {
		s.started[l] = upAt
	}
	if len(res.failed) > 0 {
		s.fail(res.failed, errors.New("container did not stay up after compose up"))
	}
}

// errStreamMissed ends a session whose stream failed the audit.
var errStreamMissed = errors.New("event stream missed runner exits")

// audit checks the stream against the daemon. Every runner the supervisor
// believes up must still be present, or its death must have arrived on the
// stream. One that is gone without a death means the subscription stopped
// delivering while the daemon still answers (a hung connection, or a daemon
// restart the stream never saw): those runners are queued and the session
// ends, so the next one resubscribes and re-checks the whole pool. A quiet,
// healthy pool costs this one `docker ps` per heartbeat.
func (s *supervisor) audit(ctx context.Context, stream *eventStream) error {
	present, err := s.listPresent(ctx)
	if err != nil {
		return fmt.Errorf("docker daemon not reachable: %w", err)
	}
	// Only runners inside LINUX_COUNT are held to the stream: one that an
	// interactive `fleety <n>` tore down is meant to be gone. An unreadable
	// config ends the session with tracking intact, rather than reading as an
	// empty pool and forgetting every runner the audit should watch.
	cfg, err := s.reload()
	if err != nil {
		return fmt.Errorf("reading config: %w", err)
	}
	wanted := cfg.linuxLetters()
	for l := range s.up {
		if !containsStr(wanted, l) {
			delete(s.up, l)
		}
	}
	gone := func() []string {
		var out []string
		for _, l := range wanted {
			if _, waiting := s.pending[l]; s.up[l] && !waiting && !containsStr(present, l) {
				out = append(out, l)
			}
		}
		return out
	}
	if len(gone()) > 0 {
		// A death that happened just before the listing may still be in
		// flight on the stream; give it a moment before blaming the stream.
		t := time.NewTimer(s.auditGrace)
		defer t.Stop()
	drain:
		for len(gone()) > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				break drain
			case ev, ok := <-stream.C:
				if !ok {
					return stream.err
				}
				s.onDie(ev)
			}
		}
	}
	if missing := gone(); len(missing) > 0 {
		now := time.Now()
		for _, l := range missing {
			delete(s.up, l)
			s.check(l, now)
		}
		log.Warn("runners exited without a death on the event stream; resubscribing",
			"runners", strings.Join(missing, ","))
		return errStreamMissed
	}
	// Runners another fleety run started are held to the stream from now on.
	for _, l := range wanted {
		if _, waiting := s.pending[l]; containsStr(present, l) && !waiting {
			s.up[l] = true
		}
	}
	return nil
}

// beat records liveness: the heartbeat file for `freshen fleet refresh` and
// `freshen fleet status`, plus a periodic log line.
func (s *supervisor) beat(force bool) {
	now := time.Now()
	if err := os.WriteFile(s.heartbeatPath, []byte(now.Format(time.RFC3339)+"\n"), 0o600); err != nil {
		log.Warn("could not write supervisor heartbeat", "path", s.heartbeatPath, "error", err)
	}
	s.beats++
	if force || s.beats%heartbeatLogEvery == 0 {
		log.Info("supervisor alive", "stream_up_since", s.upSince.Format(time.RFC3339), "pending", len(s.pending))
	}
}

// session runs one `docker events` subscription until it ends. It subscribes
// from s.replay before now and then checks every configured runner, so a
// runner that exited while no stream was open is caught by the check, and one
// that exits afterwards arrives as an event, even if the subscription only
// takes effect after the check.
func (s *supervisor) session(ctx context.Context) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.probe(sctx); err != nil {
		return fmt.Errorf("docker daemon not reachable: %w", err)
	}
	began := time.Now()
	stream, err := s.subscribe(sctx, began.Add(-s.replay))
	if err != nil {
		return fmt.Errorf("docker events: %w", err)
	}
	s.upSince = began
	cfg, err := s.reload()
	if err != nil {
		return fmt.Errorf("reading config: %w", err)
	}
	for _, l := range cfg.linuxLetters() {
		s.check(l, began)
	}
	log.Info("event stream connected", "since", began.Add(-s.replay).Format(time.RFC3339))
	confirmed := false

	ticker := time.NewTicker(s.heartbeat)
	defer ticker.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		s.runDue(sctx)
		s.publishBackoff(time.Now())
		if sctx.Err() != nil {
			return sctx.Err()
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		var dueC <-chan time.Time
		if wait, ok := s.nextDue(time.Now()); ok {
			timer.Reset(wait)
			dueC = timer.C
		}
		select {
		case <-sctx.Done():
			return sctx.Err()
		case ev, ok := <-stream.C:
			if !ok {
				return stream.err
			}
			s.onDie(ev)
			if !s.gather(sctx, stream) {
				return stream.err
			}
		case <-ticker.C:
			if err := s.audit(sctx, stream); err != nil {
				return err
			}
			// The stream is still open a heartbeat after it started, and has
			// delivered every death the audit could see.
			s.beat(!confirmed)
			confirmed = true
		case <-dueC:
		}
	}
}

// gather collects further deaths for s.coalesce after the first one. It
// returns false when the stream ended meanwhile: the daemon is probably going
// away, so the batch waits (still pending) for the next session, which checks
// the daemon before replacing anything.
func (s *supervisor) gather(ctx context.Context, stream *eventStream) bool {
	t := time.NewTimer(s.coalesce)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-t.C:
			return true
		case ev, ok := <-stream.C:
			if !ok {
				return false
			}
			s.onDie(ev)
		}
	}
}

// run keeps a session open until ctx ends, reconnecting with backoff. A
// daemon restart ends `docker events`; the next session re-checks the pool.
func (s *supervisor) run(ctx context.Context) error {
	log.Info("supervisor starting", "heartbeat", s.heartbeatPath)
	delay := s.streamBase
	for {
		began := time.Now()
		err := s.session(ctx)
		if ctx.Err() != nil {
			log.Info("supervisor stopping")
			return nil
		}
		if time.Since(began) >= s.streamStable {
			delay = s.streamBase
		}
		log.Warn("event stream down; reconnecting", "retry_in", delay, "error", err)
		select {
		case <-ctx.Done():
			log.Info("supervisor stopping")
			return nil
		case <-time.After(delay):
		}
		delay = min(delay*2, s.streamMax)
	}
}

func supervisorHeartbeatPath() string {
	return filepath.Join(configDir(), "supervisor.heartbeat")
}

func supervisorBackoffPath() string {
	return filepath.Join(configDir(), "supervisor.backoff")
}

// publishBackoff writes the letters whose replacement is waiting out a
// failure backoff, one "<letter> <unix retry time>" per line, for
// `freshen fleet refresh` to leave alone while the supervisor is live (see
// supervisorBackoff). The file is rewritten only when its content changes, and
// removed when nothing is backing off.
func (s *supervisor) publishBackoff(now time.Time) {
	existing := map[string]int64{}
	if data, err := os.ReadFile(s.backoffPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && containsStr(Letters, f[0]) {
				if u, err := strconv.ParseInt(f[1], 10, 64); err == nil && u > now.Unix() {
					existing[f[0]] = u
				}
			}
		}
	}
	for _, l := range Letters {
		at, ok := s.pending[l]
		if ok && s.failures[l] > 0 && at.After(now) {
			existing[l] = at.Unix()
		} else if s.failures[l] > 0 {
			delete(existing, l)
		}
	}
	var b strings.Builder
	for _, l := range Letters {
		if exp, ok := existing[l]; ok && exp > now.Unix() {
			fmt.Fprintf(&b, "%s %d\n", l, exp)
		}
	}
	if b.String() == s.published {
		return
	}
	var err error
	if b.Len() == 0 {
		err = os.Remove(s.backoffPath)
		if os.IsNotExist(err) {
			err = nil
		}
	} else {
		err = writeFileAtomic(s.backoffPath, []byte(b.String()), 0o600)
	}
	if err != nil {
		log.Warn("could not publish supervisor backoff", "path", s.backoffPath, "error", err)
		return
	}
	s.published = b.String()
}

// supervisorBackoff returns the letters the supervisor is backing off as of
// now, from the file publishBackoff writes. Callers must first check that the
// supervisor is live: a dead one's file says nothing.
func supervisorBackoff(now time.Time) []string {
	data, err := os.ReadFile(supervisorBackoffPath())
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !containsStr(Letters, f[0]) {
			continue
		}
		if until, err := strconv.ParseInt(f[1], 10, 64); err == nil && time.Unix(until, 0).After(now) {
			out = append(out, f[0])
		}
	}
	return out
}

// addSupervisorBackoff publishes immediate backoff for letters that failed
// during replacement under fleet.lock, so a concurrent refresh cannot race
// before runDue processes its result.
func addSupervisorBackoff(letters []string, until time.Time) {
	if len(letters) == 0 {
		return
	}
	data, _ := os.ReadFile(supervisorBackoffPath())
	existing := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			if u, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				existing[f[0]] = u
			}
		}
	}
	u := until.Unix()
	for _, l := range letters {
		if cur, ok := existing[l]; !ok || u > cur {
			existing[l] = u
		}
	}
	var b strings.Builder
	for _, l := range Letters {
		if exp, ok := existing[l]; ok && exp > time.Now().Unix() {
			fmt.Fprintf(&b, "%s %d\n", l, exp)
		}
	}
	_ = writeFileAtomic(supervisorBackoffPath(), []byte(b.String()), 0o600)
}

func supervisorLockPath() string {
	return filepath.Join(configDir(), "supervise.lock")
}

// supervisorState describes the supervisor from its heartbeat file; live is
// false when it is not running or its event stream has gone quiet.
func supervisorState(now time.Time) (desc string, live bool) {
	st, err := os.Stat(supervisorHeartbeatPath())
	if err != nil {
		return "not running (no heartbeat)", false
	}
	age := now.Sub(st.ModTime()).Round(time.Second)
	if age > supervisorStaleAfter {
		return fmt.Sprintf("stale (last heartbeat %s ago: event stream down or supervisor stuck)", age), false
	}
	return fmt.Sprintf("live (heartbeat %s ago)", age), true
}

// cmdSupervise runs the supervisor until SIGTERM/SIGINT. One instance runs at
// a time: a second one waits for supervise.lock instead of duplicating work.
func cmdSupervise(reload func() (*Config, error)) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker not found on PATH: %w", err)
	}
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(supervisorLockPath(), false)
	if errors.Is(err, errLocked) {
		log.Warn("another supervisor is running; waiting for it to exit")
		prev := opCtx
		opCtx = ctx // lockFile waits until opCtx ends
		unlock, err = lockFile(supervisorLockPath(), true)
		opCtx = prev
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer unlock()
	if err := publishImageProtocol(); err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(imageProtocolPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("could not remove supervisor image protocol receipt", "path", imageProtocolPath(), "error", err)
		}
	}()
	s := newSupervisor(reload)
	// A backoff file left by a supervisor that crashed is not this one's.
	_ = os.Remove(s.backoffPath)
	defer func() {
		_ = os.Remove(s.heartbeatPath)
		_ = os.Remove(s.backoffPath)
	}()
	return s.run(ctx)
}
