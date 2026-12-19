//go:build !darwin && !linux

package fleet

import (
	"fmt"
	"os"
)

func Main([]string) {
	fmt.Fprintln(os.Stderr, "Local fleet management needs macOS or Linux. Use the Runners screen for GitHub visibility.")
	os.Exit(1)
}
func Targets(string) ([]string, []string) { return nil, nil }
