//go:build darwin || linux

package fleet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Letters is the fixed pool of runner names, shared by both modes. Same order
// as the original provision script; the first N of each mode's pool are the
// "wanted" set.
var Letters = []string{
	"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta",
	"theta", "iota", "kappa", "lambda", "mu", "nu", "xi", "omicron",
}

const (
	// DefaultMaxTotal is the combined linux + macos runner budget. The pools
	// share it, so the split between them is free (10+0, 9+1, 8+2, ...).
	DefaultMaxTotal = 10
	DefaultCPUS     = "1.5"
	DefaultMemLimit = "3g"
	// Noble (24.04) ships Python 3.12; org CI scripts run with the job's host
	// python3 and use 3.12-only syntax, which jammy's 3.10 cannot parse.
	DefaultImage = "myoung34/github-runner:2.337.0-ubuntu-noble"
)

// retiredDefaultImages are images fleet once shipped as DefaultImage. save()
// writes the image into fleety.conf, so an install that never chose an image
// still pins the old default; load() moves those onto DefaultImage. A custom
// image is never rewritten.
var retiredDefaultImages = map[string]bool{
	"myoung34/github-runner:2.337.0-ubuntu-jammy": true,
}

// Config holds every tunable saved to fleet.conf. Nothing is hardcoded to a
// specific org/machine — org, labels, and per-mode runner counts are stored
// here and back-filled interactively on first run. Auth is OAuth-only: the
// device-flow session lives in oauth.json (never in this file). The two pools
// (linux/docker and macos/native) are independent and reconciled in one pass.
type Config struct {
	Org               string
	LinuxCount        int
	MacCount          int
	ExtraLabels       string
	ClientID          string
	RunnerBase        string
	CPUS              string
	MemLimit          string
	MaxTotal          int
	Image             string
	ContainerContract string // empty preserves the complete legacy path

	token        string        // memoized access token for this process; never persisted
	force        bool          // invocation-only; never saved
	drainTimeout time.Duration // invocation-only; zero uses defaultDrainTimeout
	fleetLease   *fleetLease   // current reconcile's lock; drain releases it while waiting
	scaleManaged bool          // desired counts were persisted by applyCounts
}

func defaultConfig() *Config {
	return &Config{
		Org:         "",
		LinuxCount:  0,
		MacCount:    0,
		ExtraLabels: "",
		ClientID:    "",
		RunnerBase:  filepath.Join(os.Getenv("HOME"), "actions-runners"),
		CPUS:        DefaultCPUS,
		MemLimit:    DefaultMemLimit,
		MaxTotal:    DefaultMaxTotal,
		Image:       DefaultImage,
	}
}

// configDir returns the per-user config directory. $XDG_CONFIG_HOME when set,
// else ~/.config — plus our plugin subdir.
func configDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, "zsh-macos-docker-fleety")
}

func configPath() string {
	return filepath.Join(configDir(), "fleety.conf")
}

func composePath() string {
	return filepath.Join(configDir(), "docker-compose.yml")
}

func (c *Config) countFor(mode string) int {
	if mode == "macos" {
		return c.MacCount
	}
	return c.LinuxCount
}

// linuxLetters is the Docker pool LINUX_COUNT asks for, clamped to the configured maximum.
func (c *Config) linuxLetters() []string {
	return Letters[:min(max(c.LinuxCount, 0), c.maxCount())]
}

// maxCount is the combined runner budget for both pools, capped by the fixed
// pool of runner names. It bounds each pool individually: the split between
// them is free, so one pool may take the whole allowance.
func (c *Config) maxCount() int {
	return min(max(c.MaxTotal, 0), len(Letters))
}

// budgetRemaining is the part of the shared budget still free after used
// runners. It never goes negative: a hand-edited fleety.conf can hold counts
// above a lowered budget until the next apply repairs them, and a negative
// remainder would hand promptChoose an empty option list.
func budgetRemaining(budget, used int) int {
	return max(budget-used, 0)
}

// clampCount bounds a stored count to 0..limit so a hand-edited fleety.conf
// still yields a selectable prompt default.
func clampCount(n, limit int) int {
	return min(max(n, 0), limit)
}

func (c *Config) baseLabels(mode string) string {
	if mode == "macos" {
		// Native provisioning uses the final #3400/#3404 label set: routing for
		// this pool is by host-mbp, and mac/has-webgl are deliberately absent
		// because the migration contract fixes the registered set. Hardware-WebGL
		// jobs must therefore target host-mbp; a host that still has to advertise
		// has-webgl can put it in EXTRA_LABELS, which labels() does not strip for
		// macOS.
		//
		// This changes provisioning only. reconcile() provisions missing runners
		// and never relabels a running one, so existing live mac-alpha keeps mac
		// and has-webgl until the live union gate in #3404 passes.
		return "self-hosted,macOS,ARM64,host-mbp"
	}
	// composeService (compose.go) mounts /var/run/docker.sock into every
	// container unconditionally, so has-docker is always true here.
	//
	// No has-webgl: OrbStack Linux containers get no GPU passthrough, so
	// Chromium there falls back to software GL (SwiftShader). Advertising it
	// misrouted hardware-WebGL jobs onto this pool (zooma e2e failed every PR,
	// 2026-09-11). labels() also strips it defensively, so a stale
	// EXTRA_LABELS entry cannot bring it back.
	return "self-hosted,Linux,ARM64,host-mbp,has-docker"
}

func (c *Config) labels(mode string) string {
	labels := c.baseLabels(mode)
	if c.ExtraLabels != "" {
		labels += "," + c.ExtraLabels
	}
	// Retired host aliases must not return through saved EXTRA_LABELS.
	labels = stripLabel(stripLabel(labels, "carey-mac"), "carey-pc")
	if mode != "macos" {
		// The Linux pool has no hardware GL, so has-webgl is never valid here —
		// drop it even when it arrives via EXTRA_LABELS, which is how the
		// 2026-09-11 mislabel would survive in an existing fleet.conf.
		labels = stripLabel(labels, "has-webgl")
	}
	return labels
}

// stripLabel removes every exact occurrence of drop from a comma-separated
// label list, preserving order and trimming whitespace.
func stripLabel(list, drop string) string {
	var out []string
	for _, part := range strings.Split(list, ",") {
		p := strings.TrimSpace(part)
		if p == "" || strings.EqualFold(p, drop) {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

// dedupeLabels collapses a comma-separated label list to unique entries in
// order. Configs frequently accumulate the base labels into EXTRA_LABELS from
// past edits, which would duplicate them at apply time.
func (c *Config) dedupeLabels(s string) string {
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

// extractExtras stores only the delta over the linux base labels, so the
// interactive prompt edits the full effective set but the config keeps just
// the extras (which are appended to both pools' base labels at apply time).
func (c *Config) extractExtras(submitted string) string {
	s := strings.TrimSpace(submitted)
	base := c.baseLabels("linux")
	switch {
	case s == "" || s == base:
		return ""
	case strings.HasPrefix(s, base+","):
		return strings.TrimPrefix(s, base+",")
	default:
		return s
	}
}

func (c *Config) serverPrefix(mode string) string {
	if mode == "macos" {
		return "mac"
	}
	return "mbp"
}

// save writes fleety.conf back out. The file is replaced atomically: the
// supervisor and the scheduled refresh re-read it at any moment, and a
// half-written file would read as LINUX_COUNT=0 and drop the whole pool.
func (c *Config) save() error {
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# zsh-macos-docker-fleety config — edited by `fleety config`\n")
	fmt.Fprintf(&b, "ORG=%s\n", c.Org)
	fmt.Fprintf(&b, "LINUX_COUNT=%d\n", c.LinuxCount)
	fmt.Fprintf(&b, "MACOS_COUNT=%d\n", c.MacCount)
	fmt.Fprintf(&b, "EXTRA_LABELS=%s\n", c.ExtraLabels)
	fmt.Fprintf(&b, "GITHUB_CLIENT_ID=%s\n", c.ClientID)
	fmt.Fprintf(&b, "RUNNER_BASE=%s\n", c.RunnerBase)
	fmt.Fprintf(&b, "CPUS=%s\n", c.CPUS)
	fmt.Fprintf(&b, "MEM_LIMIT=%s\n", c.MemLimit)
	fmt.Fprintf(&b, "MAX_COUNT_TOTAL=%d\n", c.MaxTotal)
	fmt.Fprintf(&b, "IMAGE=%s\n", c.Image)
	if c.ContainerContract != "" {
		fmt.Fprintf(&b, "CONTAINER_CONTRACT=%s\n", c.ContainerContract)
	}
	return writeFileAtomic(configPath(), []byte(b.String()), 0o600)
}

// writeFileAtomic writes data to a temporary file beside path and renames it
// into place, so a reader sees either the old content or the new, never part.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// errConfigUnreadable marks a fleety.conf that exists but cannot be trusted.
var errConfigUnreadable = errors.New("fleety.conf is unreadable")

// load reads fleety.conf if present; returns a default config otherwise. A
// file with no settings in it, or with a count that is not a number, is an
// error rather than a default: either would read as LINUX_COUNT=0, and the
// supervisor and refresh would stop replacing the whole pool.
func load() (*Config, error) {
	c := defaultConfig()
	data, err := os.ReadFile(configPath())
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return nil, err
	}
	keys := 0
	var bad []string
	atoi := func(key, val string) int {
		n, err := strconv.Atoi(val)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s=%q is not a number", key, val))
		}
		return n
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		key = strings.ToUpper(strings.TrimSpace(key))
		switch key {
		case "ORG", "LINUX_COUNT", "MACOS_COUNT", "EXTRA_LABELS", "GITHUB_CLIENT_ID",
			"RUNNER_BASE", "CPUS", "MEM_LIMIT", "MAX_COUNT_TOTAL", "IMAGE",
			// Retired per-pool caps. They stay recognised so an older file still
			// counts as configured, but their values are ignored: the combined
			// MAX_COUNT_TOTAL is the only budget now.
			"MAX_COUNT_LINUX", "MAX_COUNT_MACOS":
			keys++
		}
		switch key {
		case "ORG":
			c.Org = val
		case "LINUX_COUNT":
			c.LinuxCount = atoi(key, val)
		case "MACOS_COUNT":
			c.MacCount = atoi(key, val)
		case "EXTRA_LABELS":
			c.ExtraLabels = val
		case "GITHUB_CLIENT_ID":
			c.ClientID = val
		case "RUNNER_BASE":
			c.RunnerBase = val
		case "CPUS":
			c.CPUS = val
		case "MEM_LIMIT":
			c.MemLimit = val
		case "MAX_COUNT_TOTAL":
			c.MaxTotal = atoi(key, val)
		case "MAX_COUNT_LINUX", "MAX_COUNT_MACOS":
			// Retired: the combined MAX_COUNT_TOTAL supersedes them. A saved
			// MAX_COUNT_LINUX=8 from an older install must not keep capping the
			// pool below the shared budget.
			_ = atoi(key, val) // still reject a non-numeric value
		case "IMAGE":
			c.Image = val
			if retiredDefaultImages[val] {
				c.Image = DefaultImage
			}
		case "CONTAINER_CONTRACT":
			c.ContainerContract = val
		}
	}
	if keys == 0 {
		return nil, fmt.Errorf("%w: %s has no settings (empty or truncated); fix or remove it, then run 'freshen fleet setup'", errConfigUnreadable, configPath())
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%w: %s: %s", errConfigUnreadable, configPath(), strings.Join(bad, "; "))
	}
	return c, nil
}

// ensureConfigured prompts interactively (gum) for anything the config is
// missing — chiefly the org, which is never assumed.
func (c *Config) ensureConfigured() error {
	checkGum()

	if c.Org == "" {
		org, err := promptText("GitHub org (owner) these runners belong to", "e.g. my-org", "", false)
		if err != nil {
			return err
		}
		if org == "" {
			return fmt.Errorf("org cannot be empty")
		}
		c.Org = org
	}

	return c.save()
}
