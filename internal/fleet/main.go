//go:build darwin || linux

package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/log"
)

const usage = `freshen fleet — manage the GitHub Actions runner pools on this Mac.

Usage:
  freshen fleet                 interactive: ask for both counts via gum, then reconcile
  freshen fleet <linux>         ensure <linux> Docker runners, 0 native macOS runners
  freshen fleet <linux> <macos> ensure <linux> Docker + <macos> native macOS runners
  freshen fleet setup           record org/counts/labels/client id, then sign in via OAuth
  freshen fleet login           sign in via GitHub device flow (auto on first use)
  freshen fleet status          show config and which runners are up in both pools
  freshen fleet refresh         replace Docker runners that finished their job or died
                                with fresh JIT runners (idempotent; the backstop)
  freshen fleet supervise       long-running: replace each Docker runner as soon as its
                                container exits (for a KeepAlive LaunchAgent)
  freshen fleet config          show current config
  freshen fleet config set k=v  update fleety.conf keys

Each count reconciles that pool to exactly the given number: excess runners are
torn down, missing ones provisioned. count 0 tears that pool all the way down.

Config lives in ~/.config/zsh-macos-docker-fleety/fleety.conf; docker-compose.yml
is generated there for the Docker pool.

Flags:
  --labels=x,y   extra labels (appended to each pool's base labels)
  --org=name     override org for this run
  --force        interrupt busy runners during scale-down/teardown
  --drain-timeout=30m  wait at most this long for jobs (maximum 24h)
  --verbose      debug-level charmbracelet/log output
`

func Main(args []string) {
	if err := run(args); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}

func run(raw []string) error {
	var labels, org string
	var verbose, force bool
	drainTimeout := defaultDrainTimeout

	rest := raw
	var pos []string
	for len(rest) > 0 {
		a := rest[0]
		switch {
		case a == "--help" || a == "-h" || a == "help":
			fmt.Print(usage)
			return nil
		case a == "--force":
			force = true
			rest = rest[1:]
		case a == "--drain-timeout" || strings.HasPrefix(a, "--drain-timeout="):
			value := strings.TrimPrefix(a, "--drain-timeout=")
			if a == "--drain-timeout" {
				if len(rest) < 2 {
					return fmt.Errorf("--drain-timeout requires a duration")
				}
				value, rest = rest[1], rest[1:]
			}
			var err error
			drainTimeout, err = time.ParseDuration(value)
			if err != nil || drainTimeout <= 0 || drainTimeout > maxDrainTimeout {
				return fmt.Errorf("--drain-timeout must be a positive duration at most 24h")
			}
			rest = rest[1:]
		case a == "--verbose":
			verbose = true
			rest = rest[1:]
		case strings.HasPrefix(a, "--labels="):
			labels = strings.TrimPrefix(a, "--labels=")
			rest = rest[1:]
		case a == "--labels":
			if len(rest) < 2 {
				return fmt.Errorf("--labels requires a value")
			}
			labels = rest[1]
			rest = rest[2:]
		case strings.HasPrefix(a, "--org="):
			org = strings.TrimPrefix(a, "--org=")
			rest = rest[1:]
		case a == "--org":
			if len(rest) < 2 {
				return fmt.Errorf("--org requires a value")
			}
			org = rest[1]
			rest = rest[2:]
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag: %s\n%s", a, usage)
		default:
			pos = append(pos, a)
			rest = rest[1:]
		}
	}

	initLog(verbose)

	// reload re-reads fleety.conf with this run's flag overrides; the
	// supervisor calls it before each replacement so config edits apply
	// without restarting it.
	reload := func() (*Config, error) {
		c, err := load()
		if err != nil {
			return nil, err
		}
		if labels != "" {
			c.ExtraLabels = labels
		}
		if org != "" {
			c.Org = org
		}
		c.force, c.drainTimeout = force, drainTimeout
		return c, nil
	}
	cfg, err := reload()
	if err != nil {
		return err
	}

	switch {
	case len(pos) == 0:
		return cmdInteractive(cfg)
	case pos[0] == "supervise":
		return cmdSupervise(reload)
	case isCommand(pos[0]):
		return dispatchCommand(cfg, reload, pos)
	default:
		// `fleety <linux> [macos]` — bare counts.
		return parseCountsAndApply(cfg, pos)
	}
}

func isCommand(s string) bool {
	switch s {
	case "setup", "status", "config", "login", "refresh", "supervise", "fleet-api", "fleet-protocol":
		return true
	}
	return false
}

func dispatchCommand(cfg *Config, reload func() (*Config, error), args []string) error {
	switch args[0] {
	case "setup":
		return cmdSetup(cfg)
	case "status":
		return cmdStatus(cfg)
	case "config":
		return cmdConfig(cfg, args[1:])
	case "login":
		return cmdLogin(cfg)
	case "refresh":
		return cmdRefresh(cfg, reload)
	case "fleet-api":
		return cmdFleetAPI(cfg, args[1:])
	case "fleet-protocol":
		return cmdFleetProtocol()
	default:
		return fmt.Errorf("unknown command: %s\n%s", args[0], usage)
	}
}

// cmdLogin runs the GitHub device flow explicitly, or explains what's missing
// to start it. This is the only auth path now — no PATs, no 1Password.
func cmdLogin(cfg *Config) error {
	if cfg.ClientID == "" {
		return fmt.Errorf("GITHUB_CLIENT_ID is not set — create an OAuth app at https://github.com/settings/developers, then: freshen fleet config set GITHUB_CLIENT_ID=<client-id>")
	}
	tok, err := runDeviceFlow(cfg.ClientID)
	if err != nil {
		return err
	}
	if err := saveOAuthLocked(tok); err != nil {
		return err
	}
	cfg.token = tok.AccessToken
	infoLine(glyphSave + " OAuth session saved: " + oauthPath())
	infoLine(glyphShield + " scopes: " + tok.Scope)
	return nil
}

// cmdRefresh keeps the Docker pool topped up. Each runner is a single-use JIT
// runner whose container exits after one job, so refresh replaces every
// configured runner that is not running (exited, missing, crash-looping) or
// that still carries a legacy OAuth token, minting a fresh JIT config for each.
// Nothing happens (and no GitHub call is made) when they are all running, so it
// is safe to run on a short schedule (see `make refresh-install`).
//
// reload re-reads fleety.conf once fleet.lock is held, so a count another run
// lowered meanwhile is honoured; nil acts on cfg as given.
func cmdRefresh(cfg *Config, reload func() (*Config, error)) error {
	// SIGTERM (launchd unloading the job) and SIGINT cancel opCtx instead of
	// killing the process outright. Cancelling opCtx kills each running docker
	// command's whole process group and waits for it, and only then does the
	// deferred unlock release fleet.lock, so no compose child keeps mutating
	// the pool after the lock is free.
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(sigCtx, refreshDeadline)
	defer cancel()
	prev := opCtx
	opCtx = ctx
	defer func() { opCtx = prev }()

	err := refreshPool(cfg, reload)
	if err != nil && sigCtx.Err() != nil {
		return fmt.Errorf("refresh interrupted by a signal (child processes stopped, lock released): %w", err)
	}
	if err != nil && ctx.Err() != nil {
		// refreshPool's deferred unlock has already released fleet.lock, so the
		// next scheduled run is not blocked by this one.
		return fmt.Errorf("refresh aborted after the %s deadline (lock released): %w", refreshDeadline, err)
	}
	return err
}

// refreshPool records each pass's inventory (see refreshSnapshot) unless it
// was skipped for another run holding fleet.lock: a skipped pass saw nothing,
// and must not make the last inventory look fresh.
func refreshPool(cfg *Config, reload func() (*Config, error)) (resultErr error) {
	unlock, resultErr := lockFile(fleetLockPath(), false)
	if errors.Is(resultErr, errLocked) {
		infoLine("another freshen fleet run is in progress — skipping this refresh")
		return nil
	}
	if resultErr != nil {
		return resultErr
	}
	defer unlock()
	if err := beginRefreshSnapshot(); err != nil {
		return fmt.Errorf("mark refresh inventory pending: %w", err)
	}
	snap := refreshSnapshot{Desired: len(cfg.linuxLetters())}
	defer func() {
		if snap.At.IsZero() {
			snap.At = time.Now()
		}
		snap.OK = resultErr == nil
		if writeErr := writeRefreshSnapshot(snap); writeErr != nil {
			log.Warn("could not record refresh inventory", "path", refreshSnapshotPath(), "error", writeErr)
			if resultErr == nil {
				resultErr = fmt.Errorf("record refresh inventory: %w", writeErr)
			}
		}
		if snap.Observed && snap.Running < snap.Desired {
			log.Warn("refresh left fewer runners running than desired",
				"running", snap.Running, "desired", snap.Desired)
		}
	}()
	if err := tightenConfigPerms(); err != nil {
		log.Warn("could not tighten config permissions", "error", err)
	}
	if cfg.Org == "" {
		return fmt.Errorf("ORG is not set — run 'freshen fleet setup' first")
	}
	if cfg.LinuxCount == 0 {
		infoLine("no Docker runners configured — nothing to refresh")
		return nil
	}
	// This run is the backstop for `freshen fleet supervise`; say when the event
	// stream is down so a quiet log does not read as a healthy pool.
	now := time.Now()
	supState, supLive := supervisorState(now)
	if !supLive {
		log.Warn("supervisor " + supState + " — scheduled refresh is the only replenishment")
	}
	letters := cfg.linuxLetters()
	if supLive {
		// A runner the live supervisor is backing off failed to start or
		// crash-looped; replacing it here would mint the registration the
		// backoff exists to hold back.
		if held := supervisorBackoff(now); len(held) > 0 {
			letters = slices.DeleteFunc(slices.Clone(letters), func(l string) bool { return containsStr(held, l) })
			infoLine("leaving runners the supervisor is backing off to it: " + strings.Join(held, ","))
		}
	}
	res, resultErr := cfg.replaceExited(letters, replaceOpts{drift: true, observe: true, reload: reload, lockHeld: true})
	snap.Desired, snap.Observed = res.desired, res.observed
	snap.Running = len(res.running)
	if !res.observedAt.IsZero() {
		snap.At = res.observedAt
	}
	snap.Replaced, snap.Failed = res.started, res.failed
	var partial *candidateProvisionError
	if errors.As(resultErr, &partial) {
		for _, letter := range Letters {
			var busy *busyRunnerError
			if errors.As(partial.failures[letter], &busy) {
				snap.Blocked = append(snap.Blocked, letter)
			}
		}
		if len(snap.Blocked) > 0 {
			log.Warn("reconcile blocked by busy runner registrations", "runners", strings.Join(snap.Blocked, ","))
		}
	}
	if resultErr != nil {
		return resultErr
	}
	if replaced := slices.Concat(res.started, res.failed); supLive && len(replaced) > 0 {
		log.Warn("refresh replaced runners while the supervisor was live — it may have missed their exit",
			"runners", strings.Join(replaced, ","))
	}
	if len(res.failed) > 0 {
		return fmt.Errorf("runners did not stay up after compose up: %s (check: docker logs github-runner-mbp-<letter>)",
			strings.Join(res.failed, ","))
	}
	return nil
}

// replaceResult reports which runners replaceExited recreated: started came up,
// failed did not. Runners that needed nothing appear in neither; dropped are
// letters no longer inside LINUX_COUNT once the config was re-read. With
// replaceOpts.track, ids maps each runner left running (started or already
// up) to its container ID, and upAt is when compose up returned. desired is
// the pool size the decision was made against. With replaceOpts.observe,
// observed says every runner of that pool was inspected once the pass was
// done, at observedAt, and running lists those found running.
type replaceResult struct {
	started, failed, dropped, attempted []string
	ids                                 map[string]string
	upAt                                time.Time
	desired                             int
	observed                            bool
	observedAt                          time.Time
	running                             []string
}

// replaceOpts selects how replaceExited runs for its two callers.
type replaceOpts struct {
	// lockHeld means the refresh caller holds fleet.lock through publication.
	lockHeld bool
	// block waits for fleet.lock instead of returning errLocked.
	block bool
	// drift also recreates running runners that carry a legacy ACCESS_TOKEN
	// or a drifted image. That costs two more inspects per running runner, so
	// only the scheduled reconcile does it.
	drift bool
	// reload re-reads the config once fleet.lock is held, and letters outside
	// the fresh LINUX_COUNT are dropped. A caller that waited for the lock
	// must not act on a count an interactive run has since lowered.
	reload func() (*Config, error)
	// track fills replaceResult.ids, at one more inspect per started runner.
	track bool
	// observe fills replaceResult.observed, observedAt and running from the
	// whole desired pool, held and replaced runners included, before
	// fleet.lock is released. All runners are re-inspected after the scan.
	observe bool
}

// replaceExited gives each of letters that is not running (see
// linuxNeedsReplacement) a fresh JIT runner. It is shared by `freshen fleet refresh`
// (every configured letter, skipping when another run holds fleet.lock, with
// drift checks) and `freshen fleet supervise` (the letters whose containers just
// exited: waits for the lock, re-reads the config under it, no drift checks).
// Both decide under fleet.lock, so neither mints a letter that an interactive
// run or the other path has just recreated.
func (c *Config) replaceExited(letters []string, o replaceOpts) (res replaceResult, resultErr error) {
	res = replaceResult{desired: len(c.linuxLetters())}
	// Without docker on PATH every container inspection silently yields nothing
	// and refresh would misreport the pool — exactly the failure a scheduled job
	// must surface, not swallow.
	if _, err := exec.LookPath("docker"); err != nil {
		return res, fmt.Errorf("docker not found on PATH: %w", err)
	}
	// A stopped daemon (OrbStack/Docker Desktop quit) makes every inspect fail,
	// which reads as "container missing". Without this check every run would
	// mint a JIT registration per runner that can never start.
	if out, err := runTimed(queryTimeout, "", true, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
		return res, fmt.Errorf("docker daemon not reachable: %s: %w", strings.TrimSpace(string(out)), err)
	}
	if !o.lockHeld {
		unlock, err := lockFile(fleetLockPath(), o.block)
		if err != nil {
			return res, err
		}
		defer unlock()
	}
	if err := checkImageUpdatePause(); err != nil {
		return res, err
	}

	if o.reload != nil {
		fresh, err := o.reload()
		if err != nil {
			return res, fmt.Errorf("load config: %w", err)
		}
		if fresh.Org == "" {
			return res, errors.New("ORG is not set — run 'freshen fleet setup' first")
		}
		c = fresh
		wanted := c.linuxLetters()
		res.desired = len(wanted)
		var keep []string
		for _, l := range letters {
			if containsStr(wanted, l) {
				keep = append(keep, l)
			} else {
				res.dropped = append(res.dropped, l)
			}
		}
		letters = keep
	}
	// The drift scan compares running containers against contract.Image, and
	// imageDrifted treats an unreadable contract as "no drift". Surface a broken
	// contract here so a scheduled refresh reports it instead of publishing a
	// healthy pool it never checked.
	if o.drift && c.ContainerContract != "" {
		if _, err := c.containerContract(); err != nil {
			return res, err
		}
	}
	if o.observe {
		// Deferred after unlock, so it runs before it: the pool is observed,
		// and dated, under fleet.lock whichever way the pass ends. Backoff
		// and the replacement candidates narrow only what is mutated.
		pool := c.linuxLetters()
		defer func() {
			res.running, res.observed = c.observeLinux(pool)
			res.observedAt = time.Now()
		}()
	}
	if len(letters) == 0 {
		return res, nil
	}
	// Under fleet.lock, if the supervisor is live, re-check supervisor backoff
	// so publication that occurred after the snapshot is respected.
	if o.drift {
		if _, supLive := supervisorState(time.Now()); supLive {
			if held := supervisorBackoff(time.Now()); len(held) > 0 {
				letters = slices.DeleteFunc(letters, func(l string) bool { return containsStr(held, l) })
				if len(letters) == 0 {
					return res, nil
				}
			}
		}
	}

	replace, ids, unknown := c.linuxScan(letters, o.drift)
	if o.track {
		res.ids = ids
	}
	// Calls that ran out of time read as "nothing to replace"; say so instead
	// of reporting a healthy pool.
	if err := opCtx.Err(); err != nil {
		return res, fmt.Errorf("could not check the runners in time: %w", err)
	}
	if len(unknown) > 0 {
		return res, fmt.Errorf("could not inspect runner containers: %s", strings.Join(unknown, ","))
	}
	if len(replace) == 0 {
		infoLine("Docker runners are all running — nothing to do")
		return res, nil
	}
	res.attempted = replace
	token, resultErr := c.resolveTokenForRefresh()
	if resultErr != nil {
		return res, resultErr
	}

	infoLine("starting fresh JIT runners: " + strings.Join(replace, ","))
	provisionErr := c.provisionLinux(replace, token)
	var partial *candidateProvisionError
	if provisionErr != nil && (!errors.As(provisionErr, &partial) || partial.cause != nil) {
		if _, live := supervisorState(time.Now()); live {
			addSupervisorBackoff(replace, time.Now().Add(5*time.Second))
		}
		return res, provisionErr
	}
	res.upAt = time.Now()
	for _, l := range replace {
		if !candidateLetterFailed(provisionErr, l) && c.isRegistered("linux", l) {
			res.started = append(res.started, l)
			infoLine("mbp-" + l + ": started")
			if o.track {
				if _, id := c.containerInfo(l); id != "" {
					res.ids[l] = id
				}
			}
		} else {
			res.failed = append(res.failed, l)
			infoLine("mbp-" + l + ": start may have failed (check: docker logs github-runner-mbp-" + l + ")")
		}
	}
	if len(res.failed) > 0 {
		if _, live := supervisorState(time.Now()); live {
			addSupervisorBackoff(res.failed, time.Now().Add(5*time.Second))
		}
	}
	// Housekeeping waits until the runners are up and checked, and stays off
	// the supervisor's path entirely (see ensureHousekeeping).
	if o.drift && (provisionErr == nil || len(res.started) > 0) {
		c.ensureHousekeeping()
	}
	return res, provisionErr
}

// parseCountsAndApply handles `fleety <linux> [macos]`.
func parseCountsAndApply(cfg *Config, pos []string) error {
	if len(pos) > 2 {
		return fmt.Errorf("expected 1-2 counts, got %d\n%s", len(pos), usage)
	}
	linuxC, err := strconv.Atoi(pos[0])
	if err != nil {
		return fmt.Errorf("linux count must be a number, got %q", pos[0])
	}
	macC := 0
	if len(pos) == 2 {
		macC, err = strconv.Atoi(pos[1])
		if err != nil {
			return fmt.Errorf("macos count must be a number, got %q", pos[1])
		}
	}
	cfg.LinuxCount = linuxC
	cfg.MacCount = macC
	return applyCounts(cfg, linuxC, macC)
}

// persistCounts records the counts in fleety.conf. applyCounts calls it
// holding fleet.lock and before any runner is removed: the supervisor and the
// scheduled refresh re-read LINUX_COUNT under that lock, so they never
// recreate a runner this run is tearing down. It re-reads the file rather than
// saving the in-memory config, so --org and --labels overrides for this run
// stay out of it.
func persistCounts(linux, macos int) error {
	disk, err := load()
	if err != nil {
		return err
	}
	disk.LinuxCount, disk.MacCount = linux, macos
	return disk.save()
}

// applyCounts records the counts, reconciles both pools and prints the
// summary. Token is resolved once and shared so we don't hit `op` repeatedly.
func applyCounts(cfg *Config, linux, macos int) (resultErr error) {
	cfg.LinuxCount, cfg.MacCount = linux, macos
	finish, resultErr := cfg.beginAudit("scale", nil)
	if resultErr != nil {
		return resultErr
	}
	defer finish(&resultErr)
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	prev := opCtx
	opCtx = sigCtx
	defer func() { opCtx = prev }()

	if err := cfg.validateCounts(linux, macos); err != nil {
		return err
	}

	if err := tightenConfigPerms(); err != nil {
		log.Warn("could not tighten config permissions", "error", err)
	}
	token, resultErr := cfg.resolveToken()
	if resultErr != nil {
		return resultErr
	}
	unlock, resultErr := lockFile(fleetLockPath(), true)
	if resultErr != nil {
		return resultErr
	}
	// Persist under the lock, then let each reconcile own its mutation lease.
	// Busy-job waits must not block replenishment of surviving slots.
	if fresh, err := load(); err == nil {
		cfg.MaxTotal = fresh.MaxTotal
	}
	if err := cfg.validateCounts(linux, macos); err != nil {
		unlock()
		return err
	}

	if err := persistCounts(linux, macos); err != nil {
		unlock()
		return fmt.Errorf("save counts: %w", err)
	}
	unlock()
	cfg.scaleManaged = true

	lres, lerr := cfg.reconcile("linux", linux, token)
	if cfg.token != "" {
		token = cfg.token
	}
	mres, merr := cfg.reconcile("macos", macos, token)
	if merr != nil {
		log.Error("macos reconcile had errors", "error", merr)
	}

	printSummary(cfg, linux, lres, mres)
	return errors.Join(lerr, merr)
}

// printSummary renders the reconcile outcome for both pools with colored
// per-runner state glyphs and section headers.
func printSummary(cfg *Config, linuxCount int, lres, mres *ReconcileResult) {
	sectionHeader(glyphDocker, "Docker (linux) runners")
	renderPool(Letters[:linuxCount], lres)
	sectionHeader(glyphMac, "macOS runners")
	renderPool(Letters[:cfg.MacCount], mres)
	fmt.Fprintln(os.Stderr)
	infoLine(fmt.Sprintf("verify at: https://github.com/organizations/%s/settings/actions/runners", cfg.Org))
}

// cmdInteractive drives the gum-based flow, asking for what it needs.
func cmdInteractive(cfg *Config) error {
	if err := checkGum(); err != nil {
		return err
	}

	titleHeader()
	if cfg.Org == "" {
		if err := cfg.ensureConfigured(); err != nil {
			return err
		}
	}
	// Auth first, before any prompts: on first run this starts the device
	// flow, so the user signs in up front instead of after answering counts.
	if _, err := cfg.resolveToken(); err != nil {
		return err
	}

	budget := cfg.maxCount()
	linuxDef := cfg.LinuxCount
	if linuxDef == 0 {
		linuxDef = 3
	}
	linuxDef = clampCount(linuxDef, budget)
	l, err := promptChoose(
		fmt.Sprintf("Number of Docker (linux) runners (0 tears the pool down; %d is the combined linux + macOS budget)", budget),
		countOptions(budget), linuxDef)
	if err != nil {
		return err
	}
	linuxC, err := strconv.Atoi(l)
	if err != nil {
		return fmt.Errorf("linux count must be a number, got %q", l)
	}
	echoCount(glyphLinux, "linux runners", linuxC)

	// macOS gets whichever part of the shared budget linux leaves.
	macMax := budgetRemaining(budget, linuxC)
	macDef := clampCount(cfg.MacCount, macMax)
	m, err := promptChoose(
		fmt.Sprintf("Number of native macOS runners (0 to tear them down, max %d)", macMax),
		countOptions(macMax), macDef)
	if err != nil {
		return err
	}
	macC, err := strconv.Atoi(m)
	if err != nil {
		return fmt.Errorf("macos count must be a number, got %q", m)
	}
	echoCount(glyphMac, "macos runners", macC)

	// Labels come from the config (EXTRA_LABELS, set via `freshen fleet config set`)
	// and are applied to both pools at reconcile time — no prompt here.
	cfg.LinuxCount = linuxC
	cfg.MacCount = macC
	return applyCounts(cfg, linuxC, macC)
}

func cmdSetup(cfg *Config) error {
	if err := checkGum(); err != nil {
		return err
	}
	titleHeader()
	sectionHeader(glyphGear, "Setup")

	org, promptErr := promptText("GitHub org these runners belong to", "e.g. seankoji-com", cfg.Org, false)
	if promptErr != nil {
		return promptErr
	}
	if org == "" {
		return fmt.Errorf("org cannot be empty")
	}
	cfg.Org = strings.TrimSpace(org)
	echoAnswer("org: " + cfg.Org)

	budget := cfg.maxCount()
	linuxDef := clampCount(cfg.LinuxCount, budget)
	l, promptErr := promptChoose(fmt.Sprintf("Default Docker (linux) count (0-%d shared with macOS)", budget),
		countOptions(budget), linuxDef)
	if promptErr != nil {
		return promptErr
	}
	if n, err := strconv.Atoi(l); err == nil {
		cfg.LinuxCount = n
	}
	echoAnswer(fmt.Sprintf("default linux runners: %d", cfg.LinuxCount))

	// clampCount keeps this non-negative even if the linux answer could not be
	// parsed and cfg.LinuxCount still holds an over-budget stored value.
	macMax := budgetRemaining(budget, cfg.LinuxCount)
	macDef := clampCount(cfg.MacCount, macMax)
	m, promptErr := promptChoose(fmt.Sprintf("Default native macOS count (0-%d)", macMax),
		countOptions(macMax), macDef)
	if promptErr != nil {
		return promptErr
	}
	if n, err := strconv.Atoi(m); err == nil {
		cfg.MacCount = n
	}
	echoAnswer(fmt.Sprintf("default macos runners: %d", cfg.MacCount))

	labelsDef := cfg.dedupeLabels(cfg.labels("linux"))
	labelsA, promptErr := promptText(
		"Runner labels — comma-separated, applied to both pools (edit or accept)",
		"e.g. self-hosted,Linux,gpu,canary", labelsDef, false)
	if promptErr != nil {
		return promptErr
	}
	cfg.ExtraLabels = cfg.extractExtras(labelsA)
	echoAnswer("labels: " + strings.TrimSpace(labelsA))

	cid, promptErr := promptText("GitHub OAuth app client id (register one at github.com/settings/developers)",
		"e.g. Iv1.xxxxxxxxxxxxxxxx", cfg.ClientID, false)
	if promptErr != nil {
		return promptErr
	}
	cfg.ClientID = strings.TrimSpace(cid)
	if cfg.ClientID == "" {
		return fmt.Errorf("GITHUB_CLIENT_ID cannot be empty — create an OAuth app at https://github.com/settings/developers, then run freshen fleet setup again")
	}
	echoAnswer("client id: " + cfg.ClientID)

	if err := cfg.save(); err != nil {
		return err
	}
	infoLine(glyphSave + " config saved: " + configPath())

	// Finish setup authenticated: starts the device flow on first setup, and
	// is a silent no-op when a valid session already exists.
	sectionHeader(glyphGitHub, "Authentication")
	if _, err := cfg.resolveToken(); err != nil {
		return err
	}
	infoLine(glyphCheck + " setup complete — freshen fleet is ready")
	return nil
}

func cmdStatus(cfg *Config) error {
	titleHeader()

	sectionHeader(glyphGear, "Configuration")
	statusKV(glyphOrg, "Org", cfg.Org)
	statusKV(glyphDocker, "Linux count", strconv.Itoa(cfg.LinuxCount))
	statusKV(glyphMac, "macOS count", strconv.Itoa(cfg.MacCount))
	statusKV(glyphServer, "Runner budget", strconv.Itoa(cfg.maxCount()))
	if total := cfg.LinuxCount + cfg.MacCount; total > cfg.maxCount() {
		log.Warn("configured counts exceed MAX_COUNT_TOTAL — lower a count or run 'freshen fleet setup'",
			"linux", cfg.LinuxCount, "macos", cfg.MacCount, "max_total", cfg.maxCount())
	}
	statusKV(glyphTag, "Labels", cfg.labels("linux"))
	statusKV(glyphKey, "Client ID", cfg.ClientID)

	sectionHeader(glyphServer, "Runner Pools")
	showPool := func(mode, label, icon string) {
		running, err := cfg.currentRunning(mode)
		if err != nil {
			statusKV(icon, label, "unknown")
			log.Warn("runner list incomplete", "error", err)
			return
		}
		statusPool(label, running, icon)
	}
	showPool("linux", "Docker (linux)", glyphDocker)
	showPool("macos", "macOS", glyphMac)
	supState, _ := supervisorState(time.Now())
	statusKV(glyphBolt, "Supervisor", supState)
	refState, refOK := refreshFreshness(time.Now())
	icon := glyphCheck
	if !refOK {
		icon = glyphWarn
	}
	statusKV(icon, "Last refresh", refState)
	return nil
}

func cmdConfig(cfg *Config, args []string) error {
	if len(args) > 0 && args[0] == "set" {
		args = args[1:]
	}
	if len(args) == 0 {
		printConfig(cfg)
		return nil
	}
	unlock, err := lockFile(fleetLockPath(), true)
	if err != nil {
		return err
	}
	defer unlock()

	fresh, err := load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			return fmt.Errorf("config set expects k=v, got %q", a)
		}
		if err := fresh.set(strings.ToUpper(strings.TrimSpace(k)), strings.TrimSpace(v)); err != nil {
			return err
		}
	}
	if err := fresh.save(); err != nil {
		return err
	}
	*cfg = *fresh
	infoLine("config updated: " + configPath())
	printConfig(cfg)
	return nil
}

// printConfig renders the config as a styled icon-aligned key/value display,
// falling back to plain k=v lines when stderr is not a terminal.
func printConfig(cfg *Config) {
	sectionHeader(glyphGear, "Configuration")
	printConfigStyled(cfg)
}

// Config.set mirrors the load() keys for `freshen fleet config set k=v`.
func (c *Config) set(key, val string) error {
	switch key {
	case "ORG":
		c.Org = val
	case "LINUX_COUNT":
		n, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("LINUX_COUNT must be an integer: %w", err)
		}
		if err := c.validateCounts(n, c.MacCount); err != nil {
			return fmt.Errorf("LINUX_COUNT: %w", err)
		}
		c.LinuxCount = n
	case "MACOS_COUNT":
		n, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("MACOS_COUNT must be an integer: %w", err)
		}
		if err := c.validateCounts(c.LinuxCount, n); err != nil {
			return fmt.Errorf("MACOS_COUNT: %w", err)
		}
		c.MacCount = n
	case "EXTRA_LABELS":
		c.ExtraLabels = val
	case "GITHUB_CLIENT_ID":
		c.ClientID = val
	case "RUNNER_BASE":
		c.RunnerBase = expandHome(val)
	case "CPUS":
		c.CPUS = val
	case "MEM_LIMIT":
		c.MemLimit = val
	case "MAX_COUNT_TOTAL":
		n, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("MAX_COUNT_TOTAL must be an integer: %w", err)
		}
		if n < 0 || n > len(Letters) {
			return fmt.Errorf("MAX_COUNT_TOTAL cannot exceed %d", len(Letters))
		}
		if used := c.LinuxCount + c.MacCount; used > n {
			return fmt.Errorf("MAX_COUNT_TOTAL=%d is below the configured %d runners (LINUX_COUNT=%d, MACOS_COUNT=%d); lower the counts first",
				n, used, c.LinuxCount, c.MacCount)
		}
		c.MaxTotal = n
	case "MAX_COUNT_LINUX", "MAX_COUNT_MACOS":
		return fmt.Errorf("%s was replaced by MAX_COUNT_TOTAL, the combined linux + macos budget", key)
	case "IMAGE":
		c.Image = val
	default:
		return fmt.Errorf("unknown config key %q (valid: ORG LINUX_COUNT MACOS_COUNT EXTRA_LABELS GITHUB_CLIENT_ID RUNNER_BASE CPUS MEM_LIMIT MAX_COUNT_TOTAL IMAGE)", key)
	}
	return nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return strings.Replace(p, "~", os.Getenv("HOME"), 1)
	}
	return p
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
