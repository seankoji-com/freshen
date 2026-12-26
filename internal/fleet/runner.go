//go:build darwin || linux

package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/charmbracelet/log"
)

func (c *Config) composeServices(letters []string) []string {
	out := make([]string, 0, len(letters))
	for _, l := range letters {
		out = append(out, "github-runner-mbp-"+l)
	}
	return out
}

// --- registry state ---------------------------------------------------------

// A loaded service without a PID may be restarting. Never provision a
// duplicate on the strength of an incomplete or ambiguous launchctl result.
func launchAgentRunning(list, name string) (bool, error) {
	lines := strings.Split(strings.TrimSpace(list), "\n")
	if strings.Join(strings.Fields(lines[0]), " ") != "PID Status Label" {
		return false, fmt.Errorf("unexpected launchctl list header")
	}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return false, fmt.Errorf("incomplete launchctl list row")
		}
		if strings.Join(fields[2:], " ") != name {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return false, fmt.Errorf("%s is loaded without a running PID", name)
		}
		return true, nil
	}
	return false, nil
}

// probeRegistered returns an error when the state is unknown. Callers
// that act on absence must abort in that case.
func (c *Config) probeRegistered(mode, letter string) (bool, error) {
	if mode == "macos" {
		name := c.macOSServiceName(letter)
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", name+".plist")); err != nil {
			if !os.IsNotExist(err) {
				return false, err
			}
			return false, nil
		}
		out, err := runTimed(queryTimeout, "", false, "launchctl", "list")
		if err != nil {
			return false, err
		}
		return launchAgentRunning(string(out), name)
	}
	name := "github-runner-mbp-" + letter
	if c.ContainerContract != "" {
		state, id := c.containerInfo(letter)
		if state == "" {
			return false, nil
		}
		if state == "created" || state == "exited" {
			return false, nil
		}
		if state != "running" {
			return false, fmt.Errorf("candidate listener %s is not proven healthy (%s)", name, state)
		}
		return c.candidateHealthy(letter, id)
	}
	out, err := runTimed(queryTimeout, "", false, "docker", "ps",
		"--filter", "name=^"+name+"$", "--filter", "status=running",
		"--format", "{{.Names}}")
	if err != nil {
		log.Warn("docker ps failed", "runner", name, "error", err)
		return false, err
	}
	return strings.Contains(string(out), name), nil
}

// isRegistered is probeRegistered for informational callers that treat an
// unknown answer as not running.
func (c *Config) isRegistered(mode, letter string) bool {
	up, _ := c.probeRegistered(mode, letter)
	return up
}

// currentRunning lists the letters that are up. A timed-out query aborts with
// an error: reporting the pool as empty would make reconcile re-provision (and
// force-recreate) runners that are fine.
func (c *Config) currentRunning(mode string) ([]string, error) {
	var running []string
	for _, l := range Letters {
		up, err := c.probeRegistered(mode, l)
		if err != nil {
			return nil, fmt.Errorf("could not list %s runners: %w", mode, err)
		}
		if up {
			running = append(running, l)
		}
	}
	return running, nil
}

// --- docker helpers ---------------------------------------------------------

func (c *Config) dockerCompose(args ...string) (string, error) {
	a := append([]string{"compose", "-f", composePath()}, args...)
	log.Debug("docker compose", "args", a)
	out, err := runTimed(composeTimeout, configDir(), true, "docker", a...)
	if err != nil {
		return strings.TrimSpace(string(out)), err
	}
	return strings.TrimSpace(string(out)), nil
}

// parseAccessToken pulls ACCESS_TOKEN out of `docker inspect`'s
// {{range .Config.Env}}{{println .}}{{end}} output. ok is false when the
// variable is absent.
func parseAccessToken(envOutput string) (token string, ok bool) {
	for _, line := range strings.Split(envOutput, "\n") {
		line = strings.TrimSpace(line)
		if rest, found := strings.CutPrefix(line, "ACCESS_TOKEN="); found {
			return rest, true
		}
	}
	return "", false
}

// hasLegacyToken reports whether a runner container still carries an OAuth
// ACCESS_TOKEN in its environment — a container created before fleety moved
// to JIT registration. Those must be recreated so the org-admin token leaves
// the container.
func (c *Config) hasLegacyToken(letter string) bool {
	out, err := runTimed(queryTimeout, "", false, "docker", "inspect", "--format",
		"{{range .Config.Env}}{{println .}}{{end}}",
		"github-runner-mbp-"+letter)
	if err != nil {
		log.Debug("env inspect failed", "letter", letter, "error", err)
		return false
	}
	tok, ok := parseAccessToken(string(out))
	return ok && tok != ""
}

// staleLinux returns letters that must be recreated: the container still holds
// an OAuth ACCESS_TOKEN, or its image drifted from Config.Image. Callers pass
// only letters that should remain in the pool.
func (c *Config) staleLinux(letters []string) []string {
	var out []string
	for _, l := range letters {
		if c.hasLegacyToken(l) || c.imageDrifted(l) {
			out = append(out, l)
		}
	}
	return out
}

// imageDrifted reports whether a runner container's image differs from
// Config.Image. An empty Config.Image is not drift: otherwise every
// inspectable container would look drifted and refresh would recreate the
// pool on every pass. A container whose inspect fails is reported as not
// drifted, so a transient docker error leaves it on the old image until the
// next refresh retries.
func (c *Config) imageDrifted(letter string) bool {
	wanted := c.Image
	contract, contractErr := c.containerContract()
	if contractErr != nil {
		return false
	}
	if contract != nil {
		wanted = contract.Image
	}
	if wanted == "" {
		return false
	}
	out, err := runTimed(queryTimeout, "", false, "docker", "inspect", "--format", "{{.Config.Image}}",
		"github-runner-mbp-"+letter)
	if err != nil {
		log.Debug("image inspect failed", "letter", letter, "error", err)
		return false
	}
	img := strings.TrimSpace(string(out))
	if img == "" || img == wanted {
		return false
	}
	log.Info("runner image drifted", "letter", letter, "observed", img, "configured", wanted)
	return true
}

// stateUnknown is containerState's answer when docker did not say what state
// the container is in.
const stateUnknown = "unknown"

// containerState returns a runner container's Docker state ("running",
// "restarting", "exited", …), "" when docker says it does not exist, or
// stateUnknown for any other failure (a timeout, a daemon that went away, a
// broken CLI context). Only an explicit "no such container" says the
// container is missing; callers must not treat an unknown state as missing.
func (c *Config) containerState(letter string) string {
	st, _ := c.containerInfo(letter)
	return st
}

// containerInfo is containerState plus the container's full ID ("" when the
// state is unknown or docker printed none). The supervisor uses the ID to tell
// the death of the current container from that of one it replaced.
func (c *Config) containerInfo(letter string) (state, id string) {
	out, err := runTimed(queryTimeout, "", false, "docker", "inspect", "--format", "{{.State.Status}} {{.Id}}",
		"github-runner-mbp-"+letter)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && noSuchContainer(string(ee.Stderr)) {
			return "", ""
		}
		log.Warn("container state unknown", "letter", letter, "error", err)
		return stateUnknown, ""
	}
	f := strings.Fields(string(out))
	switch len(f) {
	case 0:
		return "", ""
	case 1:
		return f[0], ""
	default:
		return f[0], f[1]
	}
}

// noSuchContainer reports whether docker's stderr says the container does not
// exist, the one inspect failure that means "missing". Anything else (the
// daemon stopped between the `docker info` check and the inspects, a socket
// error, a timeout) says nothing about the container, and must not read as
// "every container missing" and mint a JIT config for each.
func noSuchContainer(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object")
}

// linuxNeedsReplacement returns the configured letters that need a fresh JIT
// runner: a JIT runner serves exactly one job and then its container exits, so
// exited, never-started, missing and crash-looping containers are all
// replaced. Running containers are kept unless they still carry a legacy
// ACCESS_TOKEN or their image drifted from IMAGE. Paused containers and ones
// docker would not answer for are left alone. To stop the pool, lower the count (`fleety 0`) rather than
// `docker stop`, which the next refresh undoes.
func (c *Config) linuxNeedsReplacement(wanted []string) []string {
	replace, _, _ := c.linuxScan(wanted, true)
	return replace
}

// linuxScan is linuxNeedsReplacement with the running-container drift checks
// optional: the supervisor's event path only asks whether a runner is still up
// (one inspect each) and leaves drift to the scheduled reconcile. It also
// returns the container ID of each runner it leaves running and any unknown states.
func (c *Config) linuxScan(wanted []string, drift bool) (replace []string, ids map[string]string, unknown []string) {
	ids = map[string]string{}
	for _, l := range wanted {
		st, id := c.containerInfo(l)
		switch st {
		case "running":
			if c.ContainerContract != "" {
				healthy, err := c.candidateHealthy(l, id)
				if err != nil || !healthy {
					// A retained exact attempt may need its interrupted admission
					// or projection retried. The broker decides its durable phase;
					// this never mints a replacement or stops active work.
					receipts, readErr := loadListenerReceipts()
					if readErr == nil && receipts.Attempts[l].ContainerID == id && id != "" {
						replace = append(replace, l)
						continue
					}
					unknown = append(unknown, l)
					continue
				}
			}
			if drift && (c.hasLegacyToken(l) || c.imageDrifted(l) || c.sharedPathsDrifted(l)) {
				replace = append(replace, l)
			} else if id != "" {
				ids[l] = id
			}
		case stateUnknown:
			unknown = append(unknown, l)
		case "paused":
		default:
			replace = append(replace, l)
		}
	}
	return replace, ids, unknown
}

// observeLinux lists the letters of pool that are running. complete is false
// when docker would not say what state a runner is
// in: the count is then unknown, not short.
func (c *Config) observeLinux(pool []string) (running []string, complete bool) {
	complete = true
	for _, l := range pool {
		if c.ContainerContract != "" {
			state, id := c.containerInfo(l)
			if state == "" {
				continue
			}
			healthy, err := c.candidateHealthy(l, id)
			if state == "running" && err == nil && healthy {
				running = append(running, l)
			} else {
				complete = false
			}
			continue
		}
		switch c.containerState(l) {
		case "running":
			running = append(running, l)
		case stateUnknown:
			complete = false
		}
	}
	return running, complete
}

// jitEnvVar is the per-service variable the generated compose file reads the
// runner's JIT config from (see compose.go).
func jitEnvVar(letter string) string {
	return "FLEETY_JITCONFIG_" + strings.ToUpper(letter)
}

// jitLabels is the Linux pool's label set as the JIT API expects it.
func (c *Config) jitLabels() []string {
	return strings.Split(c.dedupeLabels(c.labels("linux")), ",")
}

// --- teardown ---------------------------------------------------------------

// teardownLinux stops/removes containers then cleans up any lingering
// org-runner entries via the GitHub API.
func (c *Config) teardownLinux(letters []string, token string) (err error) {
	if len(letters) == 0 {
		return nil
	}
	finish, err := c.beginAudit("teardown-linux", c.runnerNames("linux", letters))
	if err != nil {
		return err
	}
	defer finish(&err)
	contract, err := c.containerContract()
	if err != nil {
		return err
	}
	if err := c.guardContainerMode(contract != nil); err != nil {
		return err
	}
	return c.drain("linux", letters, token, c.teardownLinuxIdle)
}

func (c *Config) teardownLinuxIdle(letters []string, token string) (resultErr error) {
	finish, resultErr := c.beginAudit("stop-remove-linux", c.runnerNames("linux", letters))
	if resultErr != nil {
		return resultErr
	}
	defer finish(&resultErr)
	if len(letters) == 0 {
		return nil
	}
	contract, resultErr := c.containerContract()
	if resultErr != nil {
		return resultErr
	}
	if err := c.guardContainerMode(contract != nil); err != nil {
		return err
	}
	if contract != nil {
		return c.teardownCandidateLinux(contract, letters, token)
	}
	svcs := c.composeServices(letters)
	infoLine("tearing down Linux runners: " + strings.Join(letters, ","))

	if out, err := c.dockerCompose(append([]string{"stop"}, svcs...)...); err != nil {
		log.Warn("compose stop", "output", out, "error", err)
	}
	if out, err := c.dockerCompose(append([]string{"rm", "-f"}, svcs...)...); err != nil {
		log.Warn("compose rm", "output", out, "error", err)
	}
	var unconfirmed []string
	for _, letter := range letters {
		if err := c.removeContainer("github-runner-mbp-" + letter); err != nil {
			unconfirmed = append(unconfirmed, letter)
		}
	}
	// A container that may still exist must keep its org entry: report the
	// teardown as incomplete instead of deleting the entry and claiming success.
	if len(unconfirmed) > 0 {
		return fmt.Errorf("could not confirm removal of Linux runners %s", strings.Join(unconfirmed, ","))
	}

	resultErr = c.removeOrgEntries("linux", letters, token)
	if resultErr != nil {
		return resultErr
	}
	infoLine("Linux teardown done: " + strings.Join(letters, ","))
	return nil
}

// teardownMacOS runs svc.sh stop/uninstall + config.sh remove per runner dir.
func (c *Config) teardownMacOS(letters []string, token string) (err error) {
	if len(letters) == 0 {
		return nil
	}
	finish, err := c.beginAudit("teardown-macos", c.runnerNames("macos", letters))
	if err != nil {
		return err
	}
	defer finish(&err)
	return c.drain("macos", letters, token, c.teardownMacOSIdle)
}

func (c *Config) teardownMacOSIdle(letters []string, token string) (err error) {
	finish, err := c.beginAudit("stop-remove-macos", c.runnerNames("macos", letters))
	if err != nil {
		return err
	}
	defer finish(&err)
	var existing []string
	for _, letter := range letters {
		if d := filepath.Join(c.RunnerBase, "mac-"+letter); fileExists(d) {
			existing = append(existing, letter)
		}
	}
	if len(existing) == 0 {
		return c.removeOrgEntries("macos", letters, token)
	}
	infoLine("tearing down macOS runners: " + strings.Join(existing, ","))

	rmToken, err := c.mintRemoveToken(token)
	if err != nil {
		return hintOrgAccess(c.Org, err)
	}

	var confirmed []string
	var failed []string
	for _, letter := range existing {
		dir := filepath.Join(c.RunnerBase, "mac-"+letter)
		infoLine("=== mac-" + letter + " ===")
		svcStopped := false
		for _, args := range [][]string{
			{"./svc.sh", "stop"},
			{"./svc.sh", "uninstall"},
		} {
			if err := runDir(dir, args[0], args[1:]...); err != nil {
				log.Warn("teardown step reported an error", "dir", dir,
					"step", args[0]+" "+args[1], "error", err)
			} else {
				svcStopped = true
			}
		}
		if !svcStopped {
			failed = append(failed, letter)
			continue
		}
		if err := runDir(dir, "./config.sh", "remove", "--token", rmToken); err != nil {
			log.Warn("teardown step reported an error", "dir", dir,
				"step", "./config.sh remove", "error", err)
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Error("could not remove runner dir", "dir", dir, "error", err)
		}
		confirmed = append(confirmed, letter)
	}
	if len(confirmed) > 0 {
		if err := c.removeOrgEntries("macos", confirmed, token); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not shut down macOS runners: %s", strings.Join(failed, ","))
	}
	infoLine("macOS teardown done: " + strings.Join(existing, ","))
	return nil
}

// --- provision --------------------------------------------------------------

// provisionLinux regenerates the compose file, mints a single-use JIT config
// for each letter on the host, and (re)creates those services under a spinner
// ("Creating runners..."). Only the JIT config reaches the container; the OAuth
// token stays on the host. A letter whose JIT config cannot be minted is
// skipped (and reported by the caller as not running). Housekeeping
// (docker-prune) is not started here: see ensureHousekeeping.
func (c *Config) provisionLinux(missing []string, token string) (resultErr error) {
	finish, resultErr := c.beginAudit("provision-linux", c.runnerNames("linux", missing))
	if resultErr != nil {
		return resultErr
	}
	defer finish(&resultErr)
	if len(missing) == 0 {
		return nil
	}
	contract, resultErr := c.containerContract()
	if resultErr != nil {
		return resultErr
	}
	if err := c.guardContainerMode(contract != nil); err != nil {
		return err
	}
	if contract != nil {
		return c.provisionCandidateLinux(contract, missing, token)
	}
	if _, err := c.generateCompose(); err != nil {
		return fmt.Errorf("write compose file: %w", err)
	}
	var ready []string
	failures := map[string]error{}
	for _, l := range missing {
		cfg, err := c.generateJITConfig(token, l, c.jitLabels())
		if err != nil {
			failures[l] = hintOrgAccess(c.Org, err)
			log.Error("could not mint JIT config", "runner", c.runnerName("linux", l), "error", failures[l])
			continue
		}
		if err := os.Setenv(jitEnvVar(l), cfg); err != nil {
			failures[l] = err
			log.Error("could not pass JIT config to docker", "runner", c.runnerName("linux", l), "error", err)
			continue
		}
		defer func() { _ = os.Unsetenv(jitEnvVar(l)) }()
		ready = append(ready, l)
	}
	if len(ready) == 0 {
		return &candidateProvisionError{failures: failures}
	}
	withFailures := func(cause error) error {
		if len(failures) == 0 {
			return cause
		}
		return &candidateProvisionError{failures: failures, cause: cause}
	}
	if err := prepareSharedVolumes(ready); err != nil {
		return withFailures(err)
	}
	upArgs := append([]string{"docker", "compose", "-f", composePath(), "up", "-d", "--force-recreate"}, c.composeServices(ready)...)
	out, resultErr := runWithSpinner("Creating runners...", configDir(), upArgs...)
	if resultErr != nil && (strings.Contains(strings.ToLower(out), "conflict") || strings.Contains(strings.ToLower(out), "already in use")) {
		for _, l := range ready {
			if removeErr := c.removeContainer("github-runner-mbp-" + l); removeErr != nil {
				return withFailures(errors.Join(fmt.Errorf("compose up failed: %w", resultErr), removeErr))
			}
		}
		out, resultErr = runWithSpinner("Creating runners...", configDir(), upArgs...)
	}
	if resultErr != nil {
		log.Error("compose up failed", "output", out, "error", resultErr)
	}
	if resultErr != nil {
		return withFailures(resultErr)
	}
	if len(failures) > 0 {
		return &candidateProvisionError{failures: failures}
	}
	return nil
}

// ensureHousekeeping starts the docker-prune service. It is kept off the
// replacement path: callers run it only after their runners are up and
// checked, and the supervisor never runs it (the container restarts itself,
// unless-stopped, so the interactive reconcile and the scheduled refresh are
// enough). It must never fail the fleet: a stale container from a pre-compose
// run holds the docker-prune-carey-mac name and makes compose refuse the
// service, so on failure that container is dropped and the start retried
// once, then only warned about.
func (c *Config) ensureHousekeeping() {
	// Broad legacy prune is incompatible with durable candidate journals.
	if c.ContainerContract != "" {
		log.Info("docker-prune is disabled while the container contract is selected")
		return
	}
	if out, err := c.dockerCompose("up", "-d", "docker-prune"); err != nil {
		log.Warn("docker-prune up failed", "output", out, "error", err)
		// The name is fleety's to manage: clear any container squatting on it
		// (compose rm only removes containers it created, so use docker rm).
		if c.removeContainer("docker-prune-carey-mac") == nil {
			if out, err := c.dockerCompose("up", "-d", "docker-prune"); err != nil {
				log.Warn("docker-prune still failed after removing the stale container",
					"output", out, "error", err)
			}
		}
	}
}

// provisionMacOS downloads (cached) the runner agent and configures + installs
// each runner as a launchd service.
func (c *Config) provisionMacOS(missing []string, token string) (resultErr error) {
	finish, resultErr := c.beginAudit("provision-macos", c.runnerNames("macos", missing))
	if resultErr != nil {
		return resultErr
	}
	defer finish(&resultErr)
	arch, resultErr := osArch()
	if resultErr != nil {
		return resultErr
	}

	cache := filepath.Join(c.RunnerBase, "_cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	rel, resultErr := latestRunnerRelease()
	if resultErr != nil {
		return resultErr
	}
	version := rel.Version
	wantSHA, resultErr := rel.sha256For(arch)
	if resultErr != nil {
		return resultErr
	}
	tarball := filepath.Join(cache, fmt.Sprintf("actions-runner-%s-%s.tar.gz", arch, version))
	if fileExists(tarball) {
		if err := verifySHA256(tarball, wantSHA); err != nil {
			log.Warn("cached runner tarball failed verification; re-downloading", "tarball", tarball, "error", err)
			if err := os.Remove(tarball); err != nil {
				return err
			}
		} else {
			log.Debug("runner tarball already cached", "tarball", tarball)
		}
	}
	if !fileExists(tarball) {
		infoLine(fmt.Sprintf("downloading runner agent %s (%s)", version, arch))
		url := fmt.Sprintf("https://github.com/actions/runner/releases/download/v%s/actions-runner-%s-%s.tar.gz",
			version, arch, version)
		if err := download(url, tarball, wantSHA); err != nil {
			return err
		}
	}

	regToken, resultErr := c.mintRegistrationToken(token)
	if resultErr != nil {
		return hintOrgAccess(c.Org, resultErr)
	}

	runners, err := c.orgRunners(token)
	if err != nil {
		return hintOrgAccess(c.Org, err)
	}
	_, busy := c.splitBusy("macos", missing, runners)

	var succeeded int
	var lastErr error
	for _, letter := range missing {
		dir := filepath.Join(c.RunnerBase, "mac-"+letter)
		infoLine("=== mac-" + letter + " ===")
		if containsStr(busy, letter) {
			lastErr = &busyRunnerError{name: "mac-" + letter}
			log.Warn("slot still has a busy registration; leaving it alone", "letter", letter, "error", lastErr)
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Error("mkdir", "dir", dir, "error", err)
			lastErr = err
			continue
		}
		if err := runDir(dir, "tar", "-xzf", tarball, "-C", dir); err != nil {
			log.Error("extract failed", "letter", letter, "error", err)
			lastErr = err
			continue
		}
		regCmd := []string{"./config.sh",
			"--url", "https://github.com/" + c.Org,
			"--token", regToken,
			"--name", c.runnerName("macos", letter),
			"--labels", c.labels("macos"),
			"--work", "_work", "--unattended", "--replace"}
		// config.sh records PATH for the service, including when Fleety was
		// launched with a minimal launchd environment.
		if err := runDirEnv(dir, []string{"PATH=" + macOSConfigPath()}, regCmd[0], regCmd[1:]...); err != nil {
			log.Error("config.sh failed", "letter", letter, "error", err)
			lastErr = err
			continue
		}
		if err := c.pinMacOSServiceName(dir, letter); err != nil {
			log.Error("could not keep the launchd label", "letter", letter, "error", err)
			lastErr = err
			continue
		}
		if err := runDir(dir, "./svc.sh", "install"); err != nil {
			log.Error("svc.sh install failed", "letter", letter, "error", err)
			lastErr = err
			continue
		}
		if err := runDir(dir, "./svc.sh", "start"); err != nil {
			log.Error("svc.sh start failed", "letter", letter, "error", err)
			lastErr = err
			continue
		}
		// Only now that the new name is serving: drop an idle old-name entry.
		if err := c.deleteIdleRunnerNamed(token, c.slotName("macos", letter), nil); err != nil {
			log.Warn("old-name entry left registered", "letter", letter, "error", err)
		}
		succeeded++
	}
	if succeeded == 0 && len(missing) > 0 && lastErr != nil {
		return lastErr
	}
	return nil
}

// ReconcileResult captures per-letter outcomes for the summary.
type ReconcileResult struct {
	Outcomes map[string]string
}

func (c *Config) validateCount(mode string, count int) error {
	maxAllowed := c.maxCount()
	if count < 0 || count > maxAllowed {
		return fmt.Errorf("count %d out of range (0-%d) for the %s pool",
			count, maxAllowed, mode)
	}
	return nil
}

// validateCounts also enforces the shared budget: both pools split
// MAX_COUNT_TOTAL, so their sum may not exceed it.
func (c *Config) validateCounts(linux, macos int) error {
	if err := c.validateCount("linux", linux); err != nil {
		return err
	}
	if err := c.validateCount("macos", macos); err != nil {
		return err
	}
	if total := linux + macos; total > c.maxCount() {
		return fmt.Errorf("linux %d + macos %d = %d runners exceeds MAX_COUNT_TOTAL=%d",
			linux, macos, total, c.maxCount())
	}
	return nil
}

// teardownAll tears down every runner for a mode.
func (c *Config) teardownAll(mode string, token string) error {
	letters := Letters
	if mode == "linux" && c.ContainerContract != "" {
		return c.teardownLinux(c.linuxLetters(), token)
	}
	existing, err := c.existingPoolLetters(mode, letters, token)
	if err != nil {
		return err
	}
	if mode == "macos" {
		return c.teardownMacOS(existing, token)
	}
	return c.teardownLinux(existing, token)
}

// Include stopped containers and registration-only leftovers independently of
// saved counts: those counts were already lowered before a previous timeout.
func (c *Config) existingPoolLetters(mode string, candidates []string, token string) ([]string, error) {
	runners, err := c.orgRunners(token)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, r := range runners {
		names[r.Name] = true
	}
	var existing []string
	for _, l := range candidates {
		present := slices.ContainsFunc(c.registeredNames(mode, l), func(n string) bool { return names[n] })
		if mode == "linux" {
			state := c.containerState(l)
			if state == stateUnknown {
				return nil, fmt.Errorf("cannot inventory excess runner %s", c.runnerName(mode, l))
			}
			present = present || state != ""
		} else {
			present = present || fileExists(filepath.Join(c.RunnerBase, "mac-"+l))
		}
		if present {
			existing = append(existing, l)
		}
	}
	return existing, nil
}

func (c *Config) checkScaleRequest() error {
	if !c.scaleManaged {
		return nil
	}
	fresh, err := load()
	if err != nil {
		return err
	}
	if fresh.LinuxCount != c.LinuxCount || fresh.MacCount != c.MacCount {
		return errors.New("saved counts changed during drain; leaving runners for the newer request")
	}
	return nil
}

// reconcile brings one mode's pool to exactly `count`, diffing against what is
// running: excess is torn down, missing is provisioned. count 0 = teardown all.
func (c *Config) reconcile(mode string, count int, token string) (*ReconcileResult, error) {
	lease := &fleetLease{}
	if err := lease.acquire(); err != nil {
		return nil, err
	}
	defer lease.release()
	previous := c.fleetLease
	c.fleetLease = lease
	defer func() { c.fleetLease = previous }()
	if err := c.checkScaleRequest(); err != nil {
		return nil, err
	}
	return c.reconcileLocked(mode, count, token)
}

func (c *Config) reconcileLocked(mode string, count int, token string) (*ReconcileResult, error) {
	if mode == "linux" {
		if err := checkImageUpdatePause(); err != nil {
			return nil, err
		}
		contract, err := c.containerContract()
		if err != nil {
			return nil, err
		}
		if err := c.guardContainerMode(contract != nil); err != nil {
			return nil, err
		}
	}
	if err := c.validateCount(mode, count); err != nil {
		return nil, err
	}

	if count == 0 {
		if err := c.teardownAll(mode, token); err != nil {
			return nil, err
		}
		infoLine("all " + mode + " runners torn down")
		return &ReconcileResult{Outcomes: map[string]string{}}, nil
	}

	wanted := Letters[:count]
	running, err := c.currentRunning(mode)
	if err != nil {
		return nil, err
	}

	missing, excess, outcomes := poolDiff(wanted, running)
	leftovers, err := c.existingPoolLetters(mode, Letters[count:], token)
	if err != nil {
		return nil, err
	}
	for _, l := range leftovers {
		if !containsStr(excess, l) {
			excess = append(excess, l)
		}
	}

	// Recreate wanted containers that still carry an OAuth token or whose
	// image drifted. `docker ps` shows them up, so poolDiff calls them
	// "already running". Excess is torn down below and must not be recreated:
	// image drift repeats on every IMAGE change, and bringing torn-down
	// letters back would leave the pool over count.
	var stale []string
	if mode == "linux" {
		wantSet := map[string]bool{}
		for _, w := range wanted {
			wantSet[w] = true
		}
		keep := make([]string, 0, len(wanted))
		for _, r := range running {
			if wantSet[r] {
				keep = append(keep, r)
			}
		}
		stale = c.staleLinux(keep)
	}

	if len(missing) == 0 && len(excess) == 0 && len(stale) == 0 {
		infoLine(fmt.Sprintf("%s runners: nothing to do", mode))
		return &ReconcileResult{Outcomes: outcomes}, nil
	}

	var lastErr error
	// Tear down excess (downscale) first.
	if len(excess) > 0 {
		var stopErr error
		if mode == "macos" {
			stopErr = c.teardownMacOS(excess, token)
		} else {
			stopErr = c.teardownLinux(excess, token)
		}
		if stopErr != nil {
			lastErr = stopErr
			log.Warn("teardown completed with errors", "mode", mode, "error", stopErr)
		}
		// Drain can release the lock for a long time. Never act on an old
		// inventory afterwards: another process may have replaced wanted slots.
		if c.fleetLease.unlock == nil {
			return nil, lastErr
		}
		if err := c.checkScaleRequest(); err != nil {
			return nil, errors.Join(lastErr, err)
		}
		if c.token != "" {
			token = c.token
		}
		running, stopErr = c.currentRunning(mode)
		if stopErr != nil {
			return nil, errors.Join(lastErr, stopErr)
		}
		missing, _, _ = poolDiff(wanted, running)
		for _, l := range running {
			if containsStr(wanted, l) && outcomes[l] == "" {
				outcomes[l] = "already running"
			}
		}
		if mode == "linux" {
			var keep []string
			for _, l := range running {
				if containsStr(wanted, l) {
					keep = append(keep, l)
				}
			}
			stale = c.staleLinux(keep)
		}
		for _, e := range excess {
			if c.isRegistered(mode, e) {
				outcomes[e] = "still running — teardown may have failed, check above"
			} else {
				outcomes[e] = "torn down"
			}
		}
	}
	// Provision what's missing (upscale). provisioned records whether any
	// Linux compose up succeeded, so housekeeping starts only after one did.
	provisioned := false
	if len(missing) > 0 {
		var err error
		if mode == "macos" {
			err = c.provisionMacOS(missing, token)
		} else {
			err = c.provisionLinux(missing, token)
		}
		if err != nil {
			lastErr = errors.Join(lastErr, err)
			log.Error("provision step had errors", "mode", mode, "error", err)
			for _, m := range missing {
				if !candidateLetterFailed(err, m) && c.isRegistered(mode, m) {
					outcomes[m] = "created"
					provisioned = mode == "linux"
				} else {
					outcomes[m] = "failed (see output above)"
				}
			}
		} else {
			provisioned = mode == "linux"
			for _, m := range missing {
				if c.isRegistered(mode, m) {
					outcomes[m] = "created"
				} else {
					outcomes[m] = "failed to start (check: docker logs github-runner-mbp-" + m + ")"
					if lastErr == nil {
						lastErr = fmt.Errorf("one or more %s runners failed to start: %s", mode, m)
					}
				}
			}
		}
	}

	// Recreate legacy or drifted containers as JIT runners.
	if len(stale) > 0 {
		infoLine("recreating runners that still hold an OAuth token or drifted image: " + strings.Join(stale, ","))
		if err := c.provisionLinux(stale, token); err != nil {
			lastErr = errors.Join(lastErr, err)
			log.Error("JIT recreate failed", "error", err)
			for _, l := range stale {
				if !candidateLetterFailed(err, l) && c.isRegistered("linux", l) {
					outcomes[l] = "recreated (JIT registration)"
					provisioned = true
				} else {
					outcomes[l] = "failed to recreate (see output above)"
				}
			}
		} else {
			provisioned = true
			for _, l := range stale {
				if c.isRegistered("linux", l) && !c.hasLegacyToken(l) && !c.imageDrifted(l) {
					outcomes[l] = "recreated (JIT registration)"
				} else {
					outcomes[l] = "recreated but not up yet (check: docker logs github-runner-mbp-" + l + ")"
				}
			}
		}
	}

	if provisioned {
		c.ensureHousekeeping()
	}
	if lastErr != nil {
		return &ReconcileResult{Outcomes: outcomes}, lastErr
	}
	return &ReconcileResult{Outcomes: outcomes}, nil
}

// poolDiff splits a pool's wanted letters (the first N of the letter pool)
// against what is currently running. It returns the letters that need
// provisioning, the letters running but no longer wanted (excess, to tear
// down), and per-letter outcomes for the summary ("already running" for the
// letters present in both sets).
func poolDiff(wanted, running []string) (missing, excess []string, outcomes map[string]string) {
	wantSet := map[string]bool{}
	for _, w := range wanted {
		wantSet[w] = true
	}
	runSet := map[string]bool{}
	for _, r := range running {
		runSet[r] = true
	}

	outcomes = map[string]string{}
	for _, w := range wanted {
		if runSet[w] {
			outcomes[w] = "already running"
		} else {
			missing = append(missing, w)
		}
	}
	for _, r := range running {
		if !wantSet[r] {
			excess = append(excess, r)
		}
	}
	return missing, excess, outcomes
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func macOSConfigPath() string {
	var paths []string
	// OrbStack installs its docker shim under the invoking account's home
	// directory. Only prepend it when HOME is absolute: an empty HOME joins to
	// the relative ".orbstack/bin", and a relative HOME to "foo/.orbstack/bin",
	// either of which would land a nonexistent relative directory ahead of every
	// real entry in the PATH config.sh records for the service. A configured
	// HOME stays authoritative, including one containing spaces.
	if home := os.Getenv("HOME"); home != "" && filepath.IsAbs(home) {
		paths = append(paths, filepath.Join(home, ".orbstack", "bin"))
	}
	paths = append(paths, "/opt/homebrew/bin", "/usr/local/bin")
	if inherited := os.Getenv("PATH"); inherited != "" {
		paths = append(paths, inherited)
	}
	return strings.Join(paths, string(os.PathListSeparator))
}

func runDir(dir, name string, args ...string) error {
	return runDirEnv(dir, nil, name, args...)
}

func runDirEnv(dir string, env []string, name string, args ...string) error {
	ctx := opCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = cmdWaitDelay
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %s: %w", name, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func osArch() (string, error) {
	u, err := exec.Command("uname", "-m").Output()
	if err != nil {
		return "", err
	}
	switch strings.TrimSpace(string(u)) {
	case "arm64", "aarch64":
		return "osx-arm64", nil
	case "x86_64", "amd64":
		return "osx-x64", nil
	default:
		return "", fmt.Errorf("unsupported architecture: %s", strings.TrimSpace(string(u)))
	}
}

// runnerRelease is the subset of an actions/runner GitHub release fleety needs.
type runnerRelease struct {
	Version string
	Body    string
	Assets  []struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}
}

// latestRunnerRelease fetches the latest actions/runner release.
func latestRunnerRelease() (*runnerRelease, error) {
	body, err := ghReq("GET", githubAPIBase+"/repos/actions/runner/releases/latest", "")
	if err != nil {
		return nil, err
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Assets  []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, err
	}
	return &runnerRelease{Version: strings.TrimPrefix(rel.TagName, "v"), Body: rel.Body, Assets: rel.Assets}, nil
}

// sha256For returns the published SHA-256 of the runner tarball for arch. The
// actions/runner release notes carry it between
// "<!-- BEGIN SHA <arch> -->" and "<!-- END SHA <arch> -->" markers; the
// asset's "sha256:" digest is the fallback. A download without a published
// checksum is refused rather than trusted.
func (r *runnerRelease) sha256For(arch string) (string, error) {
	begin := "<!-- BEGIN SHA " + arch + " -->"
	end := "<!-- END SHA " + arch + " -->"
	if _, rest, ok := strings.Cut(r.Body, begin); ok {
		if sum, _, ok := strings.Cut(rest, end); ok && isSHA256Hex(strings.TrimSpace(sum)) {
			return strings.ToLower(strings.TrimSpace(sum)), nil
		}
	}
	asset := fmt.Sprintf("actions-runner-%s-%s.tar.gz", arch, r.Version)
	for _, a := range r.Assets {
		if a.Name != asset {
			continue
		}
		if sum, ok := strings.CutPrefix(a.Digest, "sha256:"); ok && isSHA256Hex(sum) {
			return strings.ToLower(sum), nil
		}
	}
	return "", fmt.Errorf("no published SHA-256 for %s in actions/runner v%s", asset, r.Version)
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// verifySHA256 checks a file against an expected hex SHA-256.
func verifySHA256(path, want string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return checkSHA256(data, want)
}

func checkSHA256(data []byte, want string) error {
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", got, want)
	}
	return nil
}

// download fetches url and writes it to dest only if its SHA-256 matches
// wantSHA. The file is written to a temp name and renamed, so a failed or
// tampered download never leaves a file that a later run would trust.
func download(url, dest, wantSHA string) error {
	body, err := ghReq("GET", url, "")
	if err != nil {
		return err
	}
	if err := checkSHA256(body, wantSHA); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	tmp := dest + ".partial"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// removeContainer force-removes a container. A failure that is not a timeout
// (typically "No such container") is fine for a best-effort cleanup and
// returns nil; a timeout is logged and returned, because the container may
// still exist.
func removeContainer(name string) error {
	out, err := runTimed(queryTimeout, "", true, "docker", "rm", "-f", name)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		log.Warn("docker rm timed out; container may still exist", "container", name, "error", err)
		return err
	}
	msg := strings.ToLower(string(out))
	if strings.Contains(msg, "no such container") {
		return nil
	}
	log.Warn("docker rm failed", "container", name, "output", strings.TrimSpace(string(out)), "error", err)
	return err
}

func (c *Config) removeContainer(name string) (err error) {
	finish, err := c.beginAudit("remove-container", []string{name})
	if err != nil {
		return err
	}
	defer finish(&err)
	return removeContainer(name)
}
