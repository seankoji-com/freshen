//go:build darwin || linux

package fleet

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestImageUpdatePauseBlocksLinuxReconcileBeforeMutation(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir(), "image-update-paused"), []byte("owned"), 0600); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	_, err := c.reconcile("linux", 0, "unused")
	if !errors.Is(err, errImageUpdatePaused) {
		t.Fatalf("got %v, want pause before teardown", err)
	}
}

func TestImageUpdatePauseTreatsBrokenSymlinkAsPaused(t *testing.T) {
	useTempConfig(t)
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(configDir(), "image-update-paused")); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(checkImageUpdatePause(), errImageUpdatePaused) {
		t.Fatal("linked pause was ignored")
	}
}

func TestFleetAPIRejectsUnrelatedOperationsBeforeAuth(t *testing.T) {
	useTempConfig(t)
	c := &Config{Org: "seankoji-com"}
	for _, args := range [][]string{
		{"GET", "orgs/elsewhere/actions/runners"},
		{"GET", "repos/seankoji-com/private/contents/.env"},
		{"GET", "orgs/seankoji-com/actions/../../repos/private"},
		{"GET", "orgs/seankoji-com/actions/runner-groups/123/repositories"},
		{"POST", "orgs/seankoji-com/actions/runners"},
		{"PUT", "orgs/seankoji-com/actions/runner-groups/1/runners/2", "{}"},
		{"POST", "orgs/seankoji-com/actions/runner-groups", `{"name":"public","visibility":"all"}`},
	} {
		if err := cmdFleetAPI(c, args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestFleetAPIAllowsOnlyRunnerGroupMembershipReads(t *testing.T) {
	useTempConfig(t)
	c := &Config{Org: "seankoji-com"}
	for _, path := range []string{
		"orgs/seankoji-com/actions/runners",
		"orgs/seankoji-com/actions/runner-groups",
		"orgs/seankoji-com/actions/runner-groups/123/runners",
	} {
		err := cmdFleetAPI(c, []string{"GET", path})
		if err == nil || err.Error() == "fleet-api method/path is not a runner update operation" {
			t.Fatalf("GET %s did not pass the allow-list: %v", path, err)
		}
	}
}

func TestQuarantineGroupNamePattern(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"runner-image-mac-012345abcdef", true},
		{"runner-image-mac-012345ABCDEf", false},
		{"runner-image-mac-012345abcdef-extra", false},
	} {
		if got := quarantineGroupName.MatchString(tc.name); got != tc.want {
			t.Errorf("quarantineGroupName.MatchString(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestImageProtocolRejectsALegacyRunningSupervisor(t *testing.T) {
	useTempConfig(t)
	unlock, err := lockFile(supervisorLockPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := cmdFleetProtocol(); err == nil {
		t.Fatal("accepted supervisor without pause protocol receipt")
	}
}

func TestImageProtocolAcceptsThePublishingSupervisor(t *testing.T) {
	useTempConfig(t)
	unlock, err := lockFile(supervisorLockPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := publishImageProtocol(); err != nil {
		t.Fatal(err)
	}
	if err := cmdFleetProtocol(); err != nil {
		t.Fatal(err)
	}
}

func TestImageProtocolPreservesProcessLookupErrors(t *testing.T) {
	useTempConfig(t)
	unlock, lockErr := lockFile(supervisorLockPath(), false)
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	defer unlock()
	if err := writeFileAtomic(imageProtocolPath(), []byte(`{"pid":123,"started":"old"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	lockErr = cmdFleetProtocol()
	var execErr *exec.Error
	if !errors.As(lockErr, &execErr) {
		t.Fatalf("got %v, want the process lookup error", lockErr)
	}
}
