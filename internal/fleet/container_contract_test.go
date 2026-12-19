//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func candidateConfig(t *testing.T) (*Config, *ContainerContract) {
	t.Helper()
	useTempConfig(t)
	c := defaultConfig()
	c.Org = "seankoji-com"
	c.LinuxCount, c.MacCount = 3, 1
	c.ContainerContract = filepath.Join(t.TempDir(), "candidate.json")
	contract := &ContainerContract{Enabled: true, Version: containerContractVersion,
		Image:                "ghcr.io/seankoji-com/careynas-runner:fixture@sha256:" + strings.Repeat("a", 64),
		SharedContractSHA256: strings.Repeat("b", 64), Machine: "fixture-vm", Policies: map[string]string{}, Generations: map[string]string{}}
	for _, l := range c.linuxLetters() {
		name := c.runnerName("linux", l)
		contract.Policies[name] = "/etc/gha-budget/policies/" + name + ".json"
		contract.Generations[name] = strings.Repeat("c", 64)
	}
	writeCandidate(t, c, contract)
	return c, contract
}

func stubJITWithOrgEntries(t *testing.T) (*[]string, func() []string) {
	t.Helper()
	entries := map[string]ghRunner{"mbp-omega-2": {ID: 900, Name: "mbp-omega-2", Status: "offline"}}
	var minted []string
	var nextID int64 = 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/generate-jitconfig"):
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode JIT request: %v", err)
			}
			nextID++
			minted = append(minted, body.Name)
			entries[body.Name] = ghRunner{ID: nextID, Name: body.Name, Status: "offline"}
			fmt.Fprintf(w, `{"encoded_jit_config":"jit-%s"}`, body.Name)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runners"):
			runners := make([]ghRunner, 0, len(entries))
			for _, runner := range entries {
				runners = append(runners, runner)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/orgs/seankoji-com/actions/runners/")
			for name, runner := range entries {
				if fmt.Sprint(runner.ID) == id {
					if os.Getenv("FLEET_FAIL_ORG_DELETE") == name {
						http.Error(w, "fixture delete failure", http.StatusInternalServerError)
						return
					}
					delete(entries, name)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)
	return &minted, func() []string {
		out := make([]string, 0, len(entries))
		for name := range entries {
			out = append(out, name)
		}
		return out
	}
}

func writeCandidate(t *testing.T, c *Config, contract *ContainerContract) {
	t.Helper()
	b, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.ContainerContract, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCandidateComposeUsesExactDaemonPathsAndNoGlobalHookEnv(t *testing.T) {
	c, _ := candidateConfig(t)
	file, err := c.generateCompose()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, l := range c.linuxLetters() {
		root := "/srv/gha/" + c.runnerName("linux", l)
		for _, want := range []string{"working_dir: " + root + "/app", "source: " + root, "target: " + root, "RUNNER_WORKDIR: " + root + "/work", "RUNNER_TOOL_CACHE: " + root + "/toolcache", epochEnvVar(l)} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q", want)
			}
		}
		folder, err := c.workFolder(c.runnerName("linux", l))
		if err != nil || folder != root+"/work" {
			t.Fatalf("work folder=%q err=%v", folder, err)
		}
	}
	if strings.Count(s, `restart: "no"`) != 3 {
		t.Fatal("candidate must be one-shot exactly three Linux")
	}
	if strings.Count(s, "security_opt:\n      - no-new-privileges:true") != 3 {
		t.Fatal("every candidate must prevent privilege escalation")
	}
	for _, bad := range []string{"/Users/", "/root/work", "runner_toolcache", "ACTIONS_RUNNER_CONTAINER_HOOKS:", "ACCESS_TOKEN", "docker-prune", "container-jobs", "gen-"} {
		if strings.Contains(s, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
	if !strings.Contains(s, "source: /var/run/docker.sock") || !strings.Contains(s, "source: /run/gha-budget") {
		t.Fatal("missing runner-only broker/socket binds")
	}
	if !strings.Contains(s, "GHA_CONTAINER_POLICY: "+candidatePolicyContainerPath) ||
		!strings.Contains(s, "target: "+candidatePolicyContainerPath) ||
		strings.Contains(s, "container-contract.json") {
		t.Fatal("policy file is mounted at a contract-shaped path")
	}
	if !strings.Contains(s, "gha.epoch: ${FLEETY_LISTENER_EPOCH_ALPHA:-}") {
		t.Fatal("non-selected services must not require an epoch during compose interpolation")
	}
	if c.countFor("macos") != 1 {
		t.Fatal("native count changed")
	}
}

func TestImageOnlyRetainsLegacyWorkFolderAndCompose(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	c.Image = "ghcr.io/seankoji-com/careynas-runner:fixture@sha256:" + strings.Repeat("a", 64)
	file, err := c.generateCompose()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), "runner_toolcache:"+sharedToolcacheRoot()) || strings.Contains(string(b), "gha-bootstrap.py") {
		t.Fatal("image bump activated candidate")
	}
	folder, err := c.workFolder("mbp-alpha")
	if err != nil || folder != sharedWorkRoot("alpha") {
		t.Fatal("shared legacy JIT path missing")
	}
	if !strings.Contains(string(b), "unset ACTIONS_RUNNER_CONTAINER_HOOKS") {
		t.Fatal("legacy hook env not cleared")
	}
}

func TestExplicitCandidateUnknownOrDisabledNeverFallsBack(t *testing.T) {
	for _, variant := range []string{"disabled", "version", "digest", "policy", "generation", "counts", "vm", "missing"} {
		t.Run(variant, func(t *testing.T) {
			c, contract := candidateConfig(t)
			switch variant {
			case "disabled":
				contract.Enabled = false
			case "version":
				contract.Version = "unknown"
			case "digest":
				contract.Image = "image:latest"
			case "policy":
				delete(contract.Policies, c.runnerName("linux", "alpha"))
			case "generation":
				contract.Generations[c.runnerName("linux", "alpha")] = strings.Repeat("0", 64)
			case "counts":
				c.LinuxCount = 8
			case "vm":
				contract.Machine = "/Users/shared"
			}
			writeCandidate(t, c, contract)
			if variant == "missing" {
				if err := os.Remove(c.ContainerContract); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.generateCompose(); err == nil {
				t.Fatal("candidate silently admitted/fell back")
			}
			if _, err := os.Stat(composePath()); !os.IsNotExist(err) {
				t.Fatal("invalid candidate wrote compose")
			}
		})
	}
}

func TestCandidatePoolCountRefusalIsDistinct(t *testing.T) {
	c, _ := candidateConfig(t)
	c.LinuxCount = 2
	if _, err := c.containerContract(); err == nil || !strings.Contains(err.Error(), "exactly three Linux runners") {
		t.Fatalf("count mismatch should have a distinct refusal, got %v", err)
	}
}

func TestContractSelectionRoundTripAndNativeLabelsAreUnchanged(t *testing.T) {
	c, _ := candidateConfig(t)
	native := c.labels("macos")
	linux := c.labels("linux")
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	again, err := load()
	if err != nil {
		t.Fatal(err)
	}
	if again.ContainerContract != c.ContainerContract || again.labels("macos") != native || again.labels("linux") != linux {
		t.Fatal("selection changed count/labels")
	}
	if again.LinuxCount != 3 || again.MacCount != 1 {
		t.Fatal("counts changed")
	}
}

func TestCandidateEpochIsFreshAndExact(t *testing.T) {
	a, err := listenerEpoch()
	if err != nil {
		t.Fatal(err)
	}
	b, err := listenerEpoch()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) != 36 || a[14] != '4' {
		t.Fatal("listener epoch reused or malformed")
	}
}

func TestCandidateVMRefusalPrecedesJITAndCompose(t *testing.T) {
	c, _ := candidateConfig(t)
	bin := t.TempDir()
	docker := filepath.Join(bin, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n[ \"$1\" = ps ] && exit 0\necho 'No such container' >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	orb := filepath.Join(bin, "orb")
	if err := os.WriteFile(orb, []byte("#!/bin/sh\nexit 75\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := c.provisionLinux([]string{"alpha"}, "synthetic-token"); err == nil || !strings.Contains(err.Error(), "preflight refused") {
		t.Fatalf("expected VM refusal before GitHub, got %v", err)
	}
	if _, err := os.Stat(composePath()); !os.IsNotExist(err) {
		t.Fatal("preflight denial wrote compose")
	}
}

func TestCandidateCreateFailurePreservesAdmittedListenerAndAttempt(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	t.Setenv("FLEET_FAIL_CREATE", "beta")
	err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "create uncertain") {
		t.Fatalf("create failure hidden: %v", err)
	}
	receipts, err := loadListenerReceipts()
	if err != nil || receipts.Attempts["alpha"].Phase != "active" || receipts.Attempts["beta"].Phase != "creating" {
		t.Fatalf("partial create lost durable identities: %v %v", receipts, err)
	}
	if c.containerState("alpha") != "running" || c.containerState("beta") != "" || len(entries()) != 3 {
		t.Fatalf("uncertain create interrupted active listener or lost registration: %v", entries())
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls), " up ") || strings.Contains(string(calls), "--force-recreate") || strings.Contains(string(calls), " stop ") || strings.Contains(string(calls), " rm ") {
		t.Fatalf("unsafe caller mutation: %s", calls)
	}
}

func TestCandidateRecoveryReportsStopFailureAndKeepsUncertainIdentity(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	t.Setenv("FLEET_FAIL_REGISTER", "alpha")
	t.Setenv("FLEET_FAIL_STOP", "alpha")
	err := c.provisionLinux([]string{"alpha"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "recovery incomplete") {
		t.Fatalf("stop failure hidden: %v", err)
	}
	receipts, readErr := loadListenerReceipts()
	if readErr != nil || receipts.Attempts["alpha"].ContainerID == "" || len(entries()) != 2 {
		t.Fatalf("uncertain cleanup deleted receipt or org entry: %v %v %v", receipts, readErr, entries())
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls), " rm ") || strings.Contains(string(calls), " stop ") {
		t.Fatalf("caller bypassed broker cleanup: %s", calls)
	}
}

func TestCandidatePreflightRefusalPrecedesJITMint(t *testing.T) {
	c, contract := candidateConfig(t)
	minted := stubJIT(t)
	staleEpoch := "stale-epoch-from-previous-pass"
	t.Setenv(epochEnvVar("alpha"), staleEpoch)
	bin := t.TempDir()
	orb := filepath.Join(bin, "orb")
	args := filepath.Join(t.TempDir(), "orb-args")
	t.Setenv("ORB_ARGS", args)
	if err := os.WriteFile(orb, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ORB_ARGS\"\nexit 75\n"), 0700); err != nil {
		t.Fatal(err)
	}
	docker := filepath.Join(bin, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n[ \"$1\" = ps ] && exit 0\necho 'No such container' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	err := c.provisionLinux([]string{"alpha"}, "synthetic-token")
	if err == nil || !strings.Contains(err.Error(), "preflight refused") {
		t.Fatalf("expected VM source preflight refusal, got %v", err)
	}
	if len(*minted) != 0 {
		t.Fatalf("minted JIT credentials before VM source preflight: %v", *minted)
	}
	callBytes, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	call := string(callBytes)
	if !strings.Contains(call, "preflight") || !strings.Contains(call, contract.Policies[c.runnerName("linux", "alpha")]) {
		t.Fatalf("VM preflight did not receive the exact policy source: %s", call)
	}
	if _, err := os.Stat(composePath()); !os.IsNotExist(err) {
		t.Fatal("preflight denial wrote compose")
	}
	if _, present := os.LookupEnv(epochEnvVar("alpha")); present {
		t.Fatal("failed pass retained a stale epoch")
	}
}

func TestCandidateUnknownListenerStateFailsClosed(t *testing.T) {
	c, _ := candidateConfig(t)
	minted := stubJIT(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n[ \"$1\" = ps ] && exit 0\necho 'daemon unavailable' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "orb"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	err := c.provisionLinux([]string{"alpha"}, "synthetic-token")
	if err == nil || !strings.Contains(err.Error(), "unknown state") {
		t.Fatalf("unknown listener state should fail closed, got %v", err)
	}
	if len(*minted) != 0 {
		t.Fatalf("minted JIT credentials with unknown listener state: %v", *minted)
	}
	if _, err := os.Stat(composePath()); !os.IsNotExist(err) {
		t.Fatal("unknown listener state wrote compose")
	}
}

func candidateLifecycleFixtures(t *testing.T, c *Config) (string, string, string) {
	t.Helper()
	bin := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "states")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	dockerLog := filepath.Join(t.TempDir(), "docker-calls")
	orbLog := filepath.Join(t.TempDir(), "orb-calls")
	t.Setenv("FLEET_STATE_DIR", stateDir)
	t.Setenv("FLEET_DOCKER_LOG", dockerLog)
	t.Setenv("FLEET_ORB_LOG", orbLog)
	dockerScript := `#!/bin/sh
printf '%s|epoch=%s\n' "$*" "$FLEETY_LISTENER_EPOCH_ALPHA" >> "$FLEET_DOCKER_LOG"
if [ "$1" = ps ]; then
  for file in "$FLEET_STATE_DIR"/*; do
    [ -f "$file" ] || continue
    generation=fixture-generation
    [ "$FLEET_CONTAINER_MODE" = legacy ] && generation=
    printf 'github-runner-mbp-%s|%s\n' "${file##*/}" "$generation"
  done
  exit 0
fi
if [ "$1" = inspect ]; then
  case "$3" in
    *Config.Image*) printf '%s\n' "${FLEET_OLD_IMAGE:-old-image}"; exit 0;;
    *State.Status*)
      name=$4; letter=${name##*-}; file="$FLEET_STATE_DIR/$letter"
      if [ ! -f "$file" ]; then echo 'Error: No such container' >&2; exit 1; fi
      case "$letter" in alpha) id=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd;; beta) id=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee;; *) id=ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff;; esac
      if [ "$FLEET_CHANGE_IDENTITY" = "$letter" ] && [ "$(cat "$file")" = exited ]; then id=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc; fi
      printf '%s %s\n' "$(cat "$file")" "$id"; exit 0;;
  esac
fi
if [ "$1" = compose ]; then
  shift 3; command=$1; shift
  case "$command" in
    stop) for service in "$@"; do
      letter=${service##*-}
      [ -f "$FLEET_STATE_DIR/$letter" ] || continue
      [ "$FLEET_FAIL_STOP" = "$letter" ] && { echo stop-refused; exit 19; }
      [ "$FLEET_STILL_RUNNING" = "$letter" ] && continue
      printf exited > "$FLEET_STATE_DIR/$letter"
    done;;
    up) for service in "$@"; do case "$service" in -*) continue;; esac; letter=${service##*-}; printf running > "$FLEET_STATE_DIR/$letter"; done;;
    rm) [ -n "$FLEET_UNCERTAIN_REMOVE" ] && exit 0
      shift; for service in "$@"; do case "$service" in -*) continue;; esac; letter=${service##*-}; rm -f "$FLEET_STATE_DIR/$letter"; done;;
  esac
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(dockerScript), 0700); err != nil {
		t.Fatal(err)
	}
	orbScript := `#!/bin/sh
printf '%s\n' "$*" >> "$FLEET_ORB_LOG"
if [ "$6" = register ] && [ -n "$FLEET_FAIL_REGISTER" ] && [ "${10}" = "$FLEET_FAIL_REGISTER" ]; then exit 75; fi
if [ "$6" = recover ] && [ -n "$FLEET_FAIL_RECOVER" ] && [ "${10}" = "$FLEET_FAIL_RECOVER" ]; then exit 76; fi
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "orb"), []byte(orbScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin:/bin:/usr/sbin:/sbin")
	if _, err := c.generateCompose(); err != nil {
		t.Fatal(err)
	}
	return stateDir, dockerLog, orbLog
}

func TestCandidateImageDriftDefersRunningListener(t *testing.T) {
	c, contract := candidateConfig(t)
	_, dockerLog, orbLog := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(dockerLog)
	brokerBefore, _ := os.ReadFile(orbLog)
	contract.Image = "ghcr.io/seankoji-com/careynas-runner:new@sha256:" + strings.Repeat("e", 64)
	writeCandidate(t, c, contract)
	if !c.imageDrifted("alpha") {
		t.Fatal("fixture must report drift")
	}
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err == nil || !strings.Contains(err.Error(), "contract changed") {
		t.Fatalf("drift replaced running work: %v", err)
	}
	calls, _ := os.ReadFile(dockerLog)
	broker, _ := os.ReadFile(orbLog)
	if c.containerState("alpha") != "running" || strings.Contains(string(calls[len(before):]), "compose") || len(broker) != len(brokerBefore) {
		t.Fatalf("drift mutated active listener: docker=%s broker=%s", calls, broker)
	}
}

func TestCandidateJITMintFailurePreservesRunningListener(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(dockerLog)
	minted := stubJIT(t, c.runnerName("linux", "alpha"))
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	if len(*minted) != 0 || c.containerState("alpha") != "running" {
		t.Fatal("active listener was reminted or interrupted")
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls[len(before):]), "compose") {
		t.Fatalf("running listener recreated: %s", calls)
	}
}

func TestCandidatePausedListenerDefersReplacement(t *testing.T) {
	c, _ := candidateConfig(t)
	states, dockerLog, orbLog := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	setAdmissionState(t, states, "alpha", "paused")
	before, _ := os.ReadFile(dockerLog)
	brokerBefore, _ := os.ReadFile(orbLog)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err == nil || !strings.Contains(err.Error(), "replacement deferred") {
		t.Fatalf("paused listener not held: %v", err)
	}
	calls, _ := os.ReadFile(dockerLog)
	broker, _ := os.ReadFile(orbLog)
	if c.containerState("alpha") != "paused" || strings.Contains(string(calls[len(before):]), "compose") || len(broker) != len(brokerBefore) {
		t.Fatalf("paused listener was mutated: %s %s", calls, broker)
	}
}

func TestCandidateRegistrationFailurePreservesAdmittedServicesAndCleansPending(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, orbLog := admissionFixtures(t, c)
	t.Setenv("FLEET_FAIL_REGISTER", c.runnerName("linux", "beta"))
	_, entries := stubJITWithOrgEntries(t)
	err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "admit refused") {
		t.Fatalf("registration failure hidden: %v", err)
	}
	if c.containerState("alpha") != "running" || c.containerState("beta") != "" {
		t.Fatal("earlier active listener interrupted or unregistered pending listener left behind")
	}
	broker, _ := os.ReadFile(orbLog)
	if strings.Contains(string(broker), "retire --config /etc/gha-budget/host.json --runner mbp-alpha") || !strings.Contains(string(broker), "retire --config /etc/gha-budget/host.json --runner mbp-beta") {
		t.Fatalf("wrong recovery scope: %s", broker)
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls), " up ") || strings.Contains(string(calls), " rm ") || strings.Contains(string(calls), " stop ") {
		t.Fatalf("caller bypassed broker: %s", calls)
	}
	if len(entries()) != 2 || !containsStr(entries(), "mbp-alpha") || !containsStr(entries(), "mbp-omega-2") {
		t.Fatalf("wrong org entries removed: %v", entries())
	}
}
