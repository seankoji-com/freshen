//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// nameAPI serves the given org runners and records every mutation in order.
func nameAPI(t *testing.T, runners ...ghRunner) *[]string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
		case http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			var p struct {
				Name string `json:"name"`
				Work string `json:"work_folder"`
			}
			_ = json.Unmarshal(body, &p)
			if slices.ContainsFunc(runners, func(x ghRunner) bool { return x.Name == p.Name }) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			calls = append(calls, "mint "+p.Name+" "+p.Work)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"encoded_jit_config":"cfg"}`))
		case http.MethodDelete:
			id, _ := strconv.ParseInt(filepath.Base(r.URL.Path), 10, 64)
			calls = append(calls, "delete "+strconv.FormatInt(id, 10))
			runners = slices.DeleteFunc(runners, func(x ghRunner) bool { return x.ID == id })
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = old })
	return &calls
}

func TestRegisteredNamesFollowTheConvention(t *testing.T) {
	c := &Config{Org: "o"}
	for _, tc := range []struct{ mode, slot, name string }{
		{"linux", "mbp-alpha", "mbp-linux-alpha"},
		{"macos", "mac-alpha", "mbp-macos-alpha"},
	} {
		if got := c.registeredNames(tc.mode, "alpha"); !slices.Equal(got, []string{tc.name, tc.slot}) {
			t.Errorf("%s names = %v", tc.mode, got)
		}
		if got := LegacyName(tc.name); got != tc.slot {
			t.Errorf("LegacyName(%q) = %q, want %q", tc.name, got, tc.slot)
		}
	}
	if got := LegacyName("builder"); got != "" {
		t.Errorf("LegacyName(builder) = %q", got)
	}
	if got := c.macOSServiceName("alpha"); got != "actions.runner.o.mac-alpha" {
		t.Errorf("launchd label changed: %q", got)
	}
}

func TestOldNameRegistrationKeepsItsSlotBusy(t *testing.T) {
	c := &Config{Org: "o"}
	for mode, old := range map[string]string{"linux": "mbp-alpha", "macos": "mac-alpha"} {
		idle, busy := c.splitBusy(mode, []string{"alpha", "beta"}, []ghRunner{
			{ID: 1, Name: old, Busy: true},
			{ID: 2, Name: c.runnerName(mode, "alpha"), Status: "offline"},
		})
		if !slices.Equal(busy, []string{"alpha"}) || !slices.Equal(idle, []string{"beta"}) {
			t.Errorf("%s idle=%v busy=%v", mode, idle, busy)
		}
	}
}

// A new name raises no 409 against the old one, so the busy check must be ours.
func TestJITNeverMintsBesideABusyOldName(t *testing.T) {
	calls := nameAPI(t, ghRunner{ID: 1, Name: "mbp-alpha", Status: "online", Busy: true})
	c := &Config{Org: "o"}
	_, err := c.generateJITConfigBeforeDelete("t", "alpha", nil, func() error {
		t.Fatal("quiesced a busy runner")
		return nil
	})
	var busy *busyRunnerError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want busy", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("mutations = %v", *calls)
	}
}

func TestJITReplacesAnIdleOrStaleOldName(t *testing.T) {
	for _, status := range []string{"online", "offline"} {
		calls := nameAPI(t, ghRunner{ID: 1, Name: "mbp-alpha", Status: status})
		c := &Config{Org: "o"}
		if _, err := c.generateJITConfig("t", "alpha", nil); err != nil {
			t.Fatal(err)
		}
		// The work folder stays on the slot's volume.
		want := []string{"delete 1", "mint mbp-linux-alpha " + sharedWorkRoot("alpha")}
		if !slices.Equal(*calls, want) {
			t.Fatalf("%s: calls = %v, want %v", status, *calls, want)
		}
	}
}

func TestJITStaleOldNameBesideABusyNewOne(t *testing.T) {
	calls := nameAPI(t,
		ghRunner{ID: 1, Name: "mbp-alpha", Status: "offline"},
		ghRunner{ID: 2, Name: "mbp-linux-alpha", Status: "online", Busy: true})
	c := &Config{Org: "o"}
	_, err := c.generateJITConfig("t", "alpha", nil)
	var busy *busyRunnerError
	if !errors.As(err, &busy) || busy.name != "mbp-linux-alpha" {
		t.Fatalf("err = %v, want the new name busy", err)
	}
	if want := []string{"delete 1"}; !slices.Equal(*calls, want) {
		t.Fatalf("calls = %v, want %v", *calls, want)
	}
}

func TestDriftRecreateLeavesABusyOldNameContainerAlone(t *testing.T) {
	calls := nameAPI(t, ghRunner{ID: 1, Name: "mbp-alpha", Status: "online", Busy: true})
	bin := t.TempDir()
	log := filepath.Join(bin, "docker.log")
	script := "#!/bin/sh\necho \"$*\" >>" + log + "\n" +
		`[ "$1 $2" = "volume inspect" ] && exit 1` + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Config{Org: "o", LinuxCount: 1, MaxTotal: 1}
	err := c.provisionLinux([]string{"alpha"}, "t")
	var busy *busyRunnerError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want busy", err)
	}
	ran, _ := os.ReadFile(log)
	for _, verb := range []string{" up ", " stop ", " rm ", "rm -f"} {
		if strings.Contains(string(ran), verb) {
			t.Fatalf("docker touched the busy slot: %s", ran)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("mutations = %v", *calls)
	}
}

func TestCleanupCoversBothNamesAndSparesCurrentOnes(t *testing.T) {
	rows := []ghRunner{
		{ID: 1, Name: "mbp-alpha", Status: "offline"},
		{ID: 2, Name: "mbp-linux-alpha", Status: "offline"},
		{ID: 3, Name: "mbp-linux-beta", Status: "offline"},
		{ID: 4, Name: "mbp-macos-alpha", Status: "offline"},
		{ID: 5, Name: "mbp-linux-beta-2", Status: "offline"},
		{ID: 6, Name: "mbp-gamma-2", Status: "offline"},
	}
	calls := nameAPI(t, rows...)
	c := &Config{Org: "o"}
	if err := c.removeOrgEntries("linux", []string{"alpha"}, "t"); err != nil {
		t.Fatal(err)
	}
	slices.Sort(*calls)
	if want := []string{"delete 1", "delete 2", "delete 5", "delete 6"}; !slices.Equal(*calls, want) {
		t.Fatalf("calls = %v, want %v", *calls, want)
	}
}

func TestCleanupLeavesABusyOldNameBesideTheNewOne(t *testing.T) {
	calls := nameAPI(t,
		ghRunner{ID: 1, Name: "mac-alpha", Status: "online", Busy: true},
		ghRunner{ID: 2, Name: "mbp-macos-alpha", Status: "offline"})
	c := &Config{Org: "o"}
	if err := c.removeOrgEntries("macos", []string{"alpha"}, "t"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"delete 2"}; !slices.Equal(*calls, want) {
		t.Fatalf("calls = %v, want %v", *calls, want)
	}
}

func TestPinMacOSServiceNameKeepsTheSlotLabel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "svc.sh")
	script := "#!/bin/bash\nSVC_NAME=\"actions.runner.o.mbp-macos-alpha\"\nSVC_NAME=${SVC_NAME// /_}\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Config{Org: "o"}
	if err := c.pinMacOSServiceName(dir, "alpha"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if want := strings.Replace(script, "mbp-macos-alpha", "mac-alpha", 1); string(got) != want {
		t.Fatalf("svc.sh = %q", got)
	}
	if err := os.WriteFile(path, []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.pinMacOSServiceName(dir, "alpha"); err == nil {
		t.Fatal("a svc.sh without SVC_NAME must fail before install")
	}
}
