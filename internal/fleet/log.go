//go:build darwin || linux

package fleet

import (
	"os"

	"github.com/charmbracelet/log"
)

// initLog configures the charmbracelet/log logger. Logs go to stderr so they
// never pollute gum's stdout capture or the final summary.
func initLog(verbose bool) {
	level := log.InfoLevel
	if verbose {
		level = log.DebugLevel
	}
	log.SetLevel(level)
	log.SetReportTimestamp(true)
	log.SetPrefix("freshen fleet")
	log.SetOutput(os.Stderr)
}
