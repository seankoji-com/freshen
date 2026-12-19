//go:build darwin || linux

package fleet

import (
	_ "embed"
	"strings"
)

//go:embed runner-job-started.sh
var checkoutRepairHook string

// Compose interpolates dollar signs even inside YAML block scalars. Quote the
// embedded hook for Compose, then indent it inside the entrypoint's heredoc.
func composeCheckoutRepairHook() string {
	return "      " + strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(checkoutRepairHook), "$", "$$"), "\n", "\n      ")
}
