//go:build darwin || linux

package fleet

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedPathMigrationDoesNotReplaceBusyRunner(t *testing.T) {
	useTempConfig(t)
	deleted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"message":"Already exists"}`)
		case http.MethodGet:
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-alpha","status":"online","busy":true}]}`)
		case http.MethodDelete:
			deleted = true
		}
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)
	log := filepath.Join(t.TempDir(), "docker-calls")
	t.Setenv("DOCKER_CALLS", log)
	stubDocker(t, `[ "$1" = ps ] && exit 0
printf '%s\n' "$*" >> "$DOCKER_CALLS"
exit 0
`)
	c := defaultConfig()
	c.Org = "acme"
	if err := c.provisionLinux([]string{"alpha"}, "host-only-token"); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("expected busy refusal: %v", err)
	}
	if deleted {
		t.Fatal("busy GitHub registration deleted")
	}
	if calls, _ := os.ReadFile(log); len(calls) != 0 {
		t.Fatalf("busy listener mutated: %s", calls)
	}
}

func TestSharedPathsDriftRequiresKnownLegacyMarker(t *testing.T) {
	for _, value := range []string{`{}`, `{"fleety.shared-job-paths":"v1"}`, "", "unexpected"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("MOUNT_MARKER", value)
			stubDocker(t, "printf '%s' \"$MOUNT_MARKER\"\n")
			if got := defaultConfig().sharedPathsDrifted("alpha"); got != (value == "{}") {
				t.Fatalf("drift=%v for %q", got, value)
			}
		})
	}
}

func TestSharedComposeUsesDaemonPathsForWorkAndCompleteRuntime(t *testing.T) {
	useTempConfig(t)
	file, err := defaultConfig().generateCompose()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, want := range []string{
		"set -euo pipefail", `cp -a /actions-runner/. "$$app/"`,
		`trap cleanup EXIT`, `unset cfg`,
		"FLEETY_SHARED_WORK_ROOT: " + sharedWorkRoot("alpha"),
		"runner_workdir_alpha:" + sharedWorkRoot("alpha"),
		"name: " + sharedWorkVolume("alpha"),
		"RUNNER_TOOL_CACHE: " + sharedToolcacheRoot(),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, ":/root/work") {
		t.Fatal("listener-only work mount retained")
	}
	if strings.Contains(body, "gha-bootstrap.py") {
		t.Fatal("candidate contract activated")
	}
}

func TestSharedWorkFolderKeepsSlotsDistinct(t *testing.T) {
	a, err := defaultConfig().workFolder("mbp-alpha")
	if err != nil {
		t.Fatal(err)
	}
	b, err := defaultConfig().workFolder("mbp-beta")
	if err != nil || a == b {
		t.Fatalf("slot paths %q %q: %v", a, b, err)
	}
	for _, name := range []string{"other-alpha", "mbp-../alpha", "mbp-unknown"} {
		if _, err := legacySharedWorkFolder(name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestSharedVolumesRejectUnsupportedDaemonMounts(t *testing.T) {
	for _, row := range []string{
		`[]`,
		`[{"Name":"wrong","Driver":"local","Mountpoint":"/var/lib/docker/volumes/zsh-macos-docker-fleety_runner_toolcache/_data"}]`,
		`[{"Name":"zsh-macos-docker-fleety_runner_toolcache","Driver":"local","Mountpoint":"/different-root"}]`,
		`[{"Name":"zsh-macos-docker-fleety_runner_toolcache","Driver":"plugin","Mountpoint":"/var/lib/docker/volumes/zsh-macos-docker-fleety_runner_toolcache/_data"}]`,
		`[{"Name":"zsh-macos-docker-fleety_runner_toolcache","Driver":"local","Mountpoint":"/var/lib/docker/volumes/zsh-macos-docker-fleety_runner_toolcache/_data","Options":{"device":"/foreign"}}]`,
	} {
		t.Run(row, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "docker")
			if err := os.WriteFile(file, []byte("#!/bin/sh\n[ \"$2\" = create ] && exit 0\nprintf '%s' \"$VOLUME_RESPONSE\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			t.Setenv("VOLUME_RESPONSE", row)
			if err := prepareSharedVolumes([]string{"alpha"}); err == nil {
				t.Fatal("accepted unsupported mount")
			}
		})
	}
}

func TestSharedVolumesAcceptExistingLocalVolumes(t *testing.T) {
	stubDocker(t, "exit 99\n")
	if err := prepareSharedVolumes([]string{"alpha", "beta"}); err != nil {
		t.Fatal(err)
	}
	if err := prepareSharedVolumes([]string{"../foreign"}); err == nil {
		t.Fatal("accepted unknown slot")
	}
}
