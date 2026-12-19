//go:build darwin || linux

package fleet

import "strings"

// Targets exposes only expected registration names. Never prompt, authenticate,
// or query Docker during a dashboard refresh.
func Targets(org string) (docker, mac []string) {
	c, err := load()
	if err != nil || org == "" || !strings.EqualFold(c.Org, org) || c.LinuxCount < 0 || c.MacCount < 0 || c.LinuxCount > c.maxCount() || c.MacCount > c.maxCount()-c.LinuxCount {
		return nil, nil
	}
	for _, l := range c.linuxLetters() {
		docker = append(docker, c.runnerName("linux", l))
	}
	for _, l := range Letters[:c.MacCount] {
		mac = append(mac, c.runnerName("macos", l))
	}
	return docker, mac
}
