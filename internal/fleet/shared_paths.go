//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"fmt"
	"strings"
)

// These are the existing Compose volume names. Use the daemon's actual paths
// in both listeners and job containers; listener-only /root/work binds cannot
// be resolved by a sibling container created through the host Docker socket.
const sharedVolumePrefix = "zsh-macos-docker-fleety_"

func sharedVolumeRoot(name string) string {
	return "/var/lib/docker/volumes/" + name + "/_data"
}

func sharedWorkVolume(letter string) string { return sharedVolumePrefix + "runner_workdir_" + letter }
func sharedWorkRoot(letter string) string   { return sharedVolumeRoot(sharedWorkVolume(letter)) }
func sharedToolcacheRoot() string           { return sharedVolumeRoot(sharedVolumePrefix + "runner_toolcache") }

// Validate before starting a listener. A Docker host using a different data
// root, a volume plugin, or bind-volume options must refuse rather than launch
// a listener whose generated job bind paths point at unrelated directories.
func prepareSharedVolumes(letters []string) error {
	names := []string{sharedVolumePrefix + "runner_toolcache"}
	for _, letter := range letters {
		if !containsStr(Letters, letter) {
			return fmt.Errorf("unknown shared-volume runner slot")
		}
		names = append(names, sharedWorkVolume(letter))
	}
	for _, name := range names {
		if _, err := runTimed(queryTimeout, "", false, "docker", "volume", "create", "--driver", "local", name); err != nil {
			return fmt.Errorf("prepare shared runner volume %s: %w", name, err)
		}
		out, err := runTimed(queryTimeout, "", false, "docker", "volume", "inspect", name)
		if err != nil {
			return fmt.Errorf("inspect shared runner volume %s: %w", name, err)
		}
		var rows []struct {
			Name, Driver, Mountpoint string
			Options                  map[string]string
		}
		if json.Unmarshal(out, &rows) != nil || len(rows) != 1 || rows[0].Name != name ||
			rows[0].Driver != "local" || len(rows[0].Options) != 0 || rows[0].Mountpoint != sharedVolumeRoot(name) {
			return fmt.Errorf("shared runner volume %s has an unsupported daemon path or driver", name)
		}
	}
	return nil
}

func legacySharedWorkFolder(name string) (string, error) {
	letter := strings.TrimPrefix(name, "mbp-")
	if name != "mbp-"+letter || !containsStr(Letters, letter) {
		return "", fmt.Errorf("unknown shared-volume runner name")
	}
	return sharedWorkRoot(letter), nil
}

// Only successfully decoded legacy metadata is drift. Unknown output is not
// permission to replace a runner. JIT admission rechecks the GitHub name and
// refuses busy registrations before any Compose force-recreate is possible.
func (c *Config) sharedPathsDrifted(letter string) bool {
	if c.ContainerContract != "" {
		return false
	}
	out, err := runTimed(queryTimeout, "", false, "docker", "inspect", "--format", `{{json .Config.Labels}}`, "github-runner-mbp-"+letter)
	var labels map[string]string
	return err == nil && json.Unmarshal(out, &labels) == nil && labels["fleety.shared-job-paths"] == ""
}
