package fleet

import "strings"

// LegacyName returns the pre-convention registration name of the slot that a
// current name belongs to, or "" for any other name. A runner registered before
// <host>-<os>-<name> stays listed under it until it exits.
func LegacyName(name string) string {
	if letter, ok := strings.CutPrefix(name, "mbp-linux-"); ok {
		return "mbp-" + letter
	}
	if letter, ok := strings.CutPrefix(name, "mbp-macos-"); ok {
		return "mac-" + letter
	}
	return ""
}
