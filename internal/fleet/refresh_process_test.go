//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReconcilePreservesLegacyBusyAcrossStaleProvision(t *testing.T) {
	for _, tc := range []struct {
		stage string
		code  int
	}{
		{"no-stale", 0}, {"success", 0}, {"volume", 21},
		{"compose", 22}, {"remove", 23}, {"retry", 24},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			useTempConfig(t)
			state := t.TempDir()
			t.Setenv("TEST_STATE", state)
			t.Setenv("FAIL_STAGE", tc.stage)
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			script := `#!/bin/sh
case "$1" in
 ps)
  case "$3" in
   *-beta*) echo github-runner-mbp-beta;;
   *-gamma*) [ ! -f "$TEST_STATE/gamma" ] || echo github-runner-mbp-gamma;;
  esac;;
 inspect)
  case "$4" in
   *-beta) case "$3" in
    *State*) echo running;;
    *Image*) if [ "$FAIL_STAGE" = no-stale ] || [ -f "$TEST_STATE/beta" ]; then echo "$TEST_IMAGE"; else echo old-image; fi;;
    *) echo PATH=/usr/bin;; esac;;
   *-gamma) [ -f "$TEST_STATE/gamma" ] && echo running || { echo 'no such object' >&2; exit 1; };;
   *) echo 'no such object' >&2; exit 1;; esac;;
 volume)
  if [ "$2" = create ]; then
   for name in "$@"; do :; done
   case "$name" in *workdir_beta) [ "$FAIL_STAGE" != volume ] || exit 21;; esac
   echo "$name"
  else printf '[{"Name":"%s","Driver":"local","Mountpoint":"/var/lib/docker/volumes/%s/_data","Options":null}]\n' "$3" "$3"; fi;;
 compose)
  case "$*" in
   *--force-recreate*gamma*) : > "$TEST_STATE/gamma";;
   *--force-recreate*beta*)
    case "$FAIL_STAGE" in
     compose) exit 22;;
     remove|retry) if [ ! -f "$TEST_STATE/attempt" ]; then : > "$TEST_STATE/attempt"; echo conflict; exit 22; fi; exit 24;;
     *) : > "$TEST_STATE/beta";; esac;;
  esac;;
 rm) [ "$FAIL_STAGE" != remove ] || exit 23;;
esac
exit 0
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c := defaultConfig()
			c.Org = "acme"
			t.Setenv("TEST_IMAGE", c.Image)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-linux-alpha","busy":true}]}`)
				case http.MethodPost:
					var body struct {
						Name string `json:"name"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body.Name == "mbp-linux-alpha" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"message":"Already exists"}`)
						return
					}
					fmt.Fprint(w, `{"encoded_jit_config":"fixture"}`)
				case http.MethodDelete:
					t.Error("busy registration deleted")
				}
			}))
			t.Cleanup(srv.Close)
			setGitHubBase(t, srv)
			result, err := c.reconcile("linux", 3, "fixture")
			var busy *busyRunnerError
			var api *apiError
			if !errors.As(err, &busy) || busy.name != "mbp-linux-alpha" || !errors.As(err, &api) || api.Status != http.StatusConflict {
				t.Fatalf("busy conflict causes lost: %v", err)
			}
			if result == nil {
				t.Fatal("missing reconcile result")
			}
			beta := "failed to recreate (see output above)"
			if tc.stage == "no-stale" {
				beta = "already running"
			}
			if tc.stage == "success" {
				beta = "recreated (JIT registration)"
			}
			for letter, want := range map[string]string{"alpha": "failed (see output above)", "beta": beta, "gamma": "created"} {
				if got := result.Outcomes[letter]; got != want {
					t.Errorf("%s outcome = %q, want %q", letter, got, want)
				}
			}
			if tc.code != 0 {
				// Walk the tree because a removal failure can follow another exit error.
				var findCode func(error) bool
				findCode = func(e error) bool {
					if x, ok := e.(*exec.ExitError); ok && x.ExitCode() == tc.code {
						return true
					}
					if m, ok := e.(interface{ Unwrap() []error }); ok {
						for _, child := range m.Unwrap() {
							if findCode(child) {
								return true
							}
						}
					}
					if one := errors.Unwrap(e); one != nil {
						return findCode(one)
					}
					return false
				}
				var exit *exec.ExitError
				if !errors.As(err, &exit) || !findCode(err) {
					t.Errorf("missing typed later exit %d: %v", tc.code, err)
				}
			}
		})
	}
}

func stubDocker(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+stubSharedVolumes+body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

const stubSharedVolumes = `case "$1 $2" in
 "volume create") for name in "$@"; do :; done; printf '%s\n' "$name"; exit 0;;
 "volume inspect") printf '[{"Name":"%s","Driver":"local","Mountpoint":"/var/lib/docker/volumes/%s/_data","Options":null}]\n' "$3" "$3"; exit 0;;
esac
`

// stubJIT serves generate-jitconfig, answering with "jit-<runner name>" (or a
// 500 for names in fail), and returns the list of names it minted.
func stubJIT(t *testing.T, fail ...string) *[]string {
	t.Helper()
	var minted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		for _, f := range fail {
			if body.Name == f {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"fixture failure"}`)
				return
			}
		}
		minted = append(minted, body.Name)
		fmt.Fprintf(w, `{"encoded_jit_config":"jit-%s"}`, body.Name)
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)
	return &minted
}

func TestLinuxNeedsReplacement(t *testing.T) {
	stubDocker(t, `case "$3" in *Image*) echo `+DefaultImage+`; exit 0;; esac
case "$4" in
 *alpha) case "$3" in *State*) echo running;; *) echo PATH=/usr/bin;; esac;;
 *beta) case "$3" in *State*) echo running;; *) echo ACCESS_TOKEN=gho_legacy;; esac;; *gamma) echo restarting;;
 *delta) echo exited;;
 *epsilon) echo "Error: No such object: github-runner-mbp-epsilon" >&2; exit 1;;
 *zeta) echo paused;;
 *-theta) echo created;;
 *-eta) case "$3" in *State*) echo running;; *) exit 1;; esac;;
 *) exit 98;;
 esac
`)
	got := defaultConfig().linuxNeedsReplacement([]string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"})
	if want := []string{"beta", "gamma", "delta", "epsilon", "theta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("replace=%v want=%v", got, want)
	}
}

// The container must receive only its single-use JIT config: no OAuth token in
// the environment compose runs with, and the config cleared afterwards.
func TestProvisionPassesOnlyJITConfig(t *testing.T) {
	useTempConfig(t)
	minted := stubJIT(t)
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, `[ "$1" = ps ] && exit 0
printf '%s|alpha=%s|beta=%s|token=%s\n' "$*" "$FLEETY_JITCONFIG_ALPHA" "$FLEETY_JITCONFIG_BETA" "$ACCESS_TOKEN" >> "$DOCKER_ARGS"
exit 0
`)
	c := defaultConfig()
	c.Org = "acme"
	if err := c.provisionLinux([]string{"alpha", "beta"}, "gho_host_only"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"mbp-linux-alpha", "mbp-linux-beta"}; !reflect.DeepEqual(*minted, want) {
		t.Errorf("minted=%v want=%v", *minted, want)
	}
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.SplitN(string(calls), "\n", 2)[0]
	want := "compose -f " + composePath() + " up -d --force-recreate github-runner-mbp-alpha github-runner-mbp-beta|alpha=jit-mbp-linux-alpha|beta=jit-mbp-linux-beta|token="
	if first != want {
		t.Fatalf("compose call=%q\nwant=%q", first, want)
	}
	if strings.Contains(string(calls), "gho_host_only") {
		t.Fatal("OAuth token reached docker")
	}
	if os.Getenv(jitEnvVar("alpha")) != "" {
		t.Error("JIT config left in the fleety process environment")
	}
}

func TestProvisionSkipsRunnersWhoseJITMintFails(t *testing.T) {
	useTempConfig(t)
	stubJIT(t, "mbp-linux-beta")
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, "printf '%s\\n' \"$*\" >> \"$DOCKER_ARGS\"\nexit 0\n")
	c := defaultConfig()
	c.Org = "acme"
	if err := c.provisionLinux([]string{"alpha", "beta"}, "tok"); err == nil || !candidateLetterFailed(err, "beta") || candidateLetterFailed(err, "alpha") {
		t.Fatalf("partial provisioning error = %v", err)
	}
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "--force-recreate github-runner-mbp-alpha\n") ||
		strings.Contains(string(calls), "github-runner-mbp-beta") {
		t.Fatalf("calls=%s", calls)
	}
}

func TestProvisionWithNoMintedConfigNeverMutatesDocker(t *testing.T) {
	useTempConfig(t)
	stubJIT(t, "mbp-linux-alpha")
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, "[ \"$1\" = ps ] && exit 0\nprintf '%s\\n' \"$*\" >> \"$DOCKER_ARGS\"\nexit 0\n")
	c := defaultConfig()
	c.Org = "acme"
	if err := c.provisionLinux([]string{"alpha"}, "tok"); err == nil || !strings.Contains(err.Error(), "fixture failure") {
		t.Fatalf("err=%v", err)
	}
	if fileExists(capture) {
		t.Fatal("docker was mutated without a JIT config")
	}
}

func TestProvisionFailureNeverStartsHousekeeping(t *testing.T) {
	useTempConfig(t)
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, "[ \"$1\" = ps ] && exit 0\nprintf '%s\\n' \"$*\" >> \"$DOCKER_ARGS\"\nexit 7\n")
	stubJIT(t)
	if err := defaultConfig().provisionLinux([]string{"alpha"}, "tok"); err == nil {
		t.Fatal("runner creation failure reported success")
	}
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(calls), "\n") != 1 || strings.Contains(string(calls), "docker-prune") {
		t.Fatalf("housekeeping ran after failed provisioning: %s", calls)
	}
}

// Housekeeping is never part of provisioning a runner: provisionLinux does
// not start docker-prune, and ensureHousekeeping, run after the runners are
// up, retries once past a squatting container and then only warns.
func TestHousekeepingFailureIsBoundedAndDoesNotFailProvisioning(t *testing.T) {
	useTempConfig(t)
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$*" in
 *"up -d docker-prune") exit 7;;
 *) exit 0;;
esac
`)
	stubJIT(t)
	c := defaultConfig()
	if err := c.provisionLinux([]string{"alpha"}, "tok"); err != nil {
		t.Fatal(err)
	}
	if calls, _ := os.ReadFile(capture); strings.Contains(string(calls), "docker-prune") {
		t.Fatalf("provisionLinux started housekeeping:\n%s", calls)
	}
	c.ensureHousekeeping()
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(calls), "up -d docker-prune\n") != 2 || strings.Count(string(calls), "rm -f docker-prune-carey-mac\n") != 1 {
		t.Fatalf("retry sequence=%s", calls)
	}
	if strings.Count(string(calls), "github-runner-mbp-alpha\n") != 1 {
		t.Fatal("runner was provisioned more than once")
	}
}

func TestProvisionRetriesOnContainerConflict(t *testing.T) {
	useTempConfig(t)
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)
	flag := filepath.Join(t.TempDir(), "failed_once")
	t.Setenv("CONFLICT_FLAG", flag)
	stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$*" in
 *"up -d"*"github-runner-mbp-alpha"*)
   if [ ! -f "$CONFLICT_FLAG" ]; then
     : > "$CONFLICT_FLAG"
     echo 'Error response from daemon: Conflict. The container name "/github-runner-mbp-alpha" is already in use by container "abc".' >&2
     exit 1
   fi
   exit 0
   ;;
 *) exit 0;;
esac
`)
	stubJIT(t)
	if err := defaultConfig().provisionLinux([]string{"alpha"}, "tok"); err != nil {
		t.Fatalf("provisionLinux failed: %v", err)
	}
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(calls), "rm -f github-runner-mbp-alpha\n") != 1 {
		t.Fatalf("expected rm -f retry on conflict, calls:\n%s", calls)
	}
	if strings.Count(string(calls), "up -d --force-recreate github-runner-mbp-alpha\n") != 2 {
		t.Fatalf("expected 2 compose up calls, calls:\n%s", calls)
	}
}
func TestRefreshRecreatesRunningContainerOnImageDrift(t *testing.T) {
	stubDocker(t, `case "$3" in
 *State*) echo running;;
 *Image*) case "$4" in *beta) echo myoung34/github-runner:2.337.0-ubuntu-jammy;; *) echo `+DefaultImage+`;; esac;;
 *) echo PATH=/usr/bin;;
 esac
`)
	cfg := defaultConfig()
	if got, want := cfg.linuxNeedsReplacement([]string{"alpha", "beta"}), []string{"beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("replacement=%v want=%v", got, want)
	}
	if got, want := cfg.staleLinux([]string{"alpha", "beta"}), []string{"beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stale=%v want=%v", got, want)
	}
}

func TestImageDriftedIgnoresEmptyConfig(t *testing.T) {
	stubDocker(t, "echo myoung34/github-runner:2.337.0-ubuntu-jammy\nexit 0\n")
	c := defaultConfig()
	c.Image = ""
	if c.imageDrifted("alpha") {
		t.Fatal("empty IMAGE must not count as drift")
	}
}

// Downscale after an IMAGE change must tear down excess drifted runners and
// not mint them back. A missing wanted letter is provisioned; a wanted drifted
// letter is recreated; the next replacement check is empty.
func TestReconcileRecreatesDriftedWantedAndNotExcess(t *testing.T) {
	useTempConfig(t)
	state := t.TempDir()
	for _, letter := range []string{"beta", "gamma"} {
		if err := os.WriteFile(filepath.Join(state, "up-"+letter), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DRIFT_STATE", state)
	t.Setenv("CONFIGURED_IMAGE", DefaultImage)
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(t.TempDir(), "calls")
	t.Setenv("DOCKER_ARGS", capture)

	var minted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runners"):
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/generate-jitconfig"):
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			minted = append(minted, body.Name)
			fmt.Fprintf(w, `{"encoded_jit_config":"jit-%s"}`, body.Name)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)

	stubDocker(t, `printf '%s\n' "$*" >> "$DOCKER_ARGS"
letter=""
case "$1" in
  ps)
    letter=${3#name=^github-runner-mbp-}
    letter=${letter%$}
    if [ -f "$DRIFT_STATE/up-$letter" ] && [ ! -f "$DRIFT_STATE/down-$letter" ]; then
      printf 'github-runner-mbp-%s\n' "$letter"
    fi
    ;;
  rm)
    letter=${3#github-runner-mbp-}
    : > "$DRIFT_STATE/down-$letter"
    ;;
  inspect)
    letter=${4#github-runner-mbp-}
    if [ ! -f "$DRIFT_STATE/up-$letter" ] || [ -f "$DRIFT_STATE/down-$letter" ]; then
      echo "error: no such object: $4" >&2
      exit 1
    fi
    case "$3" in
      *State*) echo running;;
      *Image*)
        if [ -f "$DRIFT_STATE/recreated-$letter" ]; then
          printf '%s\n' "$CONFIGURED_IMAGE"
        else
          echo myoung34/github-runner:2.337.0-ubuntu-jammy
        fi
        ;;
      *) echo PATH=/usr/bin;;
    esac
    ;;
  compose)
    case "$*" in
      *"--force-recreate"*)
        for arg in "$@"; do
          case "$arg" in
            github-runner-mbp-*)
              letter=${arg#github-runner-mbp-}
              : > "$DRIFT_STATE/up-$letter"
              : > "$DRIFT_STATE/recreated-$letter"
              ;;
          esac
        done
        ;;
      *"rm -f"*)
        for arg in "$@"; do
          case "$arg" in
            github-runner-mbp-*)
              letter=${arg#github-runner-mbp-}
              : > "$DRIFT_STATE/down-$letter"
              ;;
          esac
        done
        ;;
    esac
    ;;
esac
exit 0
`)

	c := defaultConfig()
	c.Org = "acme"
	res, err := c.reconcile("linux", 2, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcomes["alpha"] != "created" {
		t.Errorf("alpha=%q, want created", res.Outcomes["alpha"])
	}
	if res.Outcomes["beta"] != "recreated (JIT registration)" {
		t.Errorf("beta=%q, want recreated (JIT registration)", res.Outcomes["beta"])
	}
	if res.Outcomes["gamma"] != "torn down" {
		t.Errorf("gamma=%q, want torn down", res.Outcomes["gamma"])
	}
	calls, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	text := string(calls)
	if !strings.Contains(text, "up -d --force-recreate github-runner-mbp-alpha\n") {
		t.Errorf("missing alpha was not provisioned:\n%s", text)
	}
	if !strings.Contains(text, "up -d --force-recreate github-runner-mbp-beta\n") {
		t.Errorf("drifted beta was not recreated:\n%s", text)
	}
	if strings.Contains(text, "force-recreate github-runner-mbp-gamma") {
		t.Errorf("excess gamma was recreated:\n%s", text)
	}
	if !strings.Contains(text, "rm -f github-runner-mbp-gamma\n") {
		t.Errorf("excess gamma was not removed:\n%s", text)
	}
	if strings.Contains(text, "rm -f github-runner-mbp-alpha\n") ||
		strings.Contains(text, "rm -f github-runner-mbp-beta\n") {
		t.Errorf("wanted runners were removed:\n%s", text)
	}
	if want := []string{"mbp-linux-alpha", "mbp-linux-beta"}; !reflect.DeepEqual(minted, want) {
		t.Errorf("minted=%v, want=%v", minted, want)
	}
	if got := c.linuxNeedsReplacement([]string{"alpha", "beta"}); len(got) != 0 {
		t.Fatalf("drift did not clear after recreate: %v", got)
	}
}

func TestReconcileDoesNotClaimRecreationAfterBatchFailure(t *testing.T) {
	for _, failure := range []string{"volume", "compose"} {
		t.Run(failure, func(t *testing.T) {
			useTempConfig(t)
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("FAIL_STAGE", failure)
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("DOCKER_ARGS", calls)
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_ARGS"
case "$1" in
 ps) case "$3" in *-alpha*|*-beta*) name=${3#name=^}; name=${name%$}; echo "$name";; esac;;
 inspect) case "$4" in
   *-alpha|*-beta) case "$3" in *State*) echo 'running fixture';; *Image*) echo old-image;; *) echo PATH=/usr/bin;; esac;;
   *) echo 'no such object' >&2; exit 1;; esac;;
 volume) if [ "$2" = create ]; then [ "$FAIL_STAGE" = volume ] && exit 21; for name in "$@"; do :; done; echo "$name"; else printf '[{"Name":"%s","Driver":"local","Mountpoint":"/var/lib/docker/volumes/%s/_data","Options":null}]\n' "$3" "$3"; fi;;
 compose) exit 22;;
esac
exit 0
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-linux-alpha","busy":true}]}`)
				case http.MethodPost:
					var body struct {
						Name string `json:"name"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					if body.Name == "mbp-linux-alpha" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"message":"Already exists"}`)
					} else {
						fmt.Fprint(w, `{"encoded_jit_config":"fixture"}`)
					}
				case http.MethodDelete:
					t.Error("busy runner deleted")
				}
			}))
			defer srv.Close()
			setGitHubBase(t, srv)
			c := defaultConfig()
			c.Org = "acme"
			res, err := c.reconcile("linux", 2, "fixture")
			if err == nil || res == nil || !strings.Contains(res.Outcomes["alpha"], "failed") || !strings.Contains(res.Outcomes["beta"], "failed") {
				t.Fatalf("misreported reconciliation: result=%+v err=%v", res, err)
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "docker-prune") || (failure == "volume" && strings.Contains(string(data), "--force-recreate")) {
				t.Fatalf("unexpected provisioning after failure: %s", data)
			}
		})
	}
}
