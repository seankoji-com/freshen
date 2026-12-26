//go:build darwin || linux

package fleet

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A slot has two names.
//
// The slot name (mbp-alpha, mac-alpha) is its identity on this host: the
// container, volume, runner directory, launchd label, receipt and candidate
// policy are all keyed on it, as are the host tooling and monitoring. It never
// changes.
//
// The registered name (mbp-linux-alpha, mbp-macos-alpha) is what GitHub lists,
// following <host>-<os>-<name>. Runners registered before that convention are
// listed under their slot name until they exit, so anything that reads GitHub's
// inventory must treat both names as the slot's registration.

func (c *Config) slotName(mode, letter string) string {
	return c.serverPrefix(mode) + "-" + letter
}

func (c *Config) registeredPrefix(mode string) string {
	if mode == "macos" {
		return "mbp-macos"
	}
	return "mbp-linux"
}

// runnerName is the name a new registration for the slot gets.
func (c *Config) runnerName(mode, letter string) string {
	return c.registeredPrefix(mode) + "-" + letter
}

// registeredNames lists every name GitHub may hold the slot's registration
// under: the current one, then the pre-convention slot name.
func (c *Config) registeredNames(mode, letter string) []string {
	return []string{c.runnerName(mode, letter), c.slotName(mode, letter)}
}

// pinMacOSServiceName keeps the slot's launchd label. config.sh derives it from
// the runner name and writes it into svc.sh, so it is rewritten there before
// `svc.sh install` creates the plist.
func (c *Config) pinMacOSServiceName(dir, letter string) error {
	path := filepath.Join(dir, "svc.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, `SVC_NAME="`) {
			lines[i] = fmt.Sprintf(`SVC_NAME="%s"`, c.macOSServiceName(letter))
			return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o755)
		}
	}
	return fmt.Errorf("%s has no SVC_NAME assignment", path)
}

func (c *Config) macOSServiceName(letter string) string {
	return "actions.runner." + c.Org + "." + c.slotName("macos", letter)
}
