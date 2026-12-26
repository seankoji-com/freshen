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

func TestCandidateConflictNeverDeletesRunningListenerRegistration(t *testing.T) {
	c, _ := candidateConfig(t)
	states, dockerLog, orbLog := candidateLifecycleFixtures(t, c)
	for _, letter := range []string{"alpha", "beta"} {
		if err := os.WriteFile(filepath.Join(states, letter), []byte("running"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	beta := c.runnerName("linux", "beta")
	entries := map[string]ghRunner{beta: {ID: 42, Name: beta, Status: "online"}}
	posts, deleted := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var payload struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.Name == beta {
				posts++
				if !deleted {
					w.WriteHeader(http.StatusConflict)
				} else {
					w.WriteHeader(http.StatusInternalServerError)
				}
				return
			}
			entries[payload.Name] = ghRunner{ID: 43, Name: payload.Name, Status: "offline"}
			fmt.Fprint(w, `{"encoded_jit_config":"fixture-jit"}`)
		case http.MethodGet:
			runners := []ghRunner{}
			for _, runner := range entries {
				runners = append(runners, runner)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
		case http.MethodDelete:
			if strings.HasSuffix(r.URL.Path, "/42") {
				state, _ := os.ReadFile(filepath.Join(states, "beta"))
				calls, _ := os.ReadFile(orbLog)
				if string(state) != "exited" || !strings.Contains(string(calls), "recover --config /etc/gha-budget/host.json --runner "+c.slotName("linux", "beta")) {
					t.Errorf("deleted live entry before stop/recover: state=%s broker=%s", state, calls)
				}
				deleted = true
				delete(entries, beta)
			} else {
				delete(entries, c.runnerName("linux", "alpha"))
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)
	err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "replacement deferred") {
		t.Fatalf("running listeners were not held: %v", err)
	}
	if posts != 0 || deleted || len(entries) != 1 {
		t.Fatalf("running registration was reminted or deleted: posts=%d deleted=%v entries=%v", posts, deleted, entries)
	}
	for _, letter := range []string{"alpha", "beta"} {
		if state, err := os.ReadFile(filepath.Join(states, letter)); err != nil || string(state) != "running" {
			t.Fatalf("running listener %s interrupted: state=%s err=%v", letter, state, err)
		}
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls), " up ") || strings.Contains(string(calls), " stop ") || strings.Contains(string(calls), " rm ") {
		t.Fatalf("running listener was mutated: %s", calls)
	}
}

func TestCandidateAbsentConflictRetryFailureKeepsEarlierActiveListener(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	beta := c.runnerName("linux", "beta")
	entries := map[string]ghRunner{beta: {ID: 42, Name: beta, Status: "offline"}}
	posts, deleted := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var payload struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.Name == beta {
				posts++
				if !deleted {
					w.WriteHeader(http.StatusConflict)
				} else {
					w.WriteHeader(http.StatusInternalServerError)
				}
				return
			}
			entries[payload.Name] = ghRunner{ID: 43, Name: payload.Name, Status: "offline"}
			fmt.Fprint(w, `{"encoded_jit_config":"fixture-jit"}`)
		case http.MethodGet:
			runners := []ghRunner{}
			for _, runner := range entries {
				runners = append(runners, runner)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
		case http.MethodDelete:
			if !strings.HasSuffix(r.URL.Path, "/42") || c.containerState("beta") != "" || c.containerState("alpha") != "running" {
				t.Error("conflict deletion touched an unproven or active listener")
			}
			deleted = true
			delete(entries, beta)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	setGitHubBase(t, srv)
	err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "candidate JIT mint failed") || !strings.Contains(err.Error(), "500") || posts != 2 || !deleted {
		t.Fatalf("409/delete/retry500 path not exercised: err=%v posts=%d deleted=%v", err, posts, deleted)
	}
	receipts, readErr := loadListenerReceipts()
	if readErr != nil || receipts.Attempts["alpha"].Phase != "active" || receipts.Attempts["beta"].Phase != "intent" || receipts.Attempts["beta"].ContainerID != "" || len(entries) != 1 {
		t.Fatalf("partial retry failure lost safe state: %v %v entries=%v", receipts, readErr, entries)
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls), "create --no-recreate --no-build --no-deps github-runner-mbp-beta") || strings.Contains(string(calls), " stop ") || strings.Contains(string(calls), " rm ") {
		t.Fatalf("retry failure started beta or interrupted alpha: %s", calls)
	}
	contract, err := c.containerContract()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.teardownCandidateLinux(contract, []string{"beta"}, "fixture"); err != nil {
		t.Fatalf("proven empty failed JIT intent could not be cancelled: %v", err)
	}
	receipts, readErr = loadListenerReceipts()
	if readErr != nil || receipts.Attempts["beta"].Phase != "retired" || c.containerState("alpha") != "running" {
		t.Fatalf("intent cancellation lost proof or interrupted alpha: %v %v", receipts, readErr)
	}
}

func TestCandidatePartialStopFailurePreservesActiveAndReportsIncomplete(t *testing.T) {
	for _, failure := range []string{"FLEET_FAIL_STOP", "FLEET_STILL_RUNNING", "FLEET_FAIL_RECOVER"} {
		t.Run(failure, func(t *testing.T) {
			c, _ := candidateConfig(t)
			_, dockerLog, orbLog := admissionFixtures(t, c)
			_, entries := stubJITWithOrgEntries(t)
			t.Setenv("FLEET_FAIL_REGISTER", "beta")
			t.Setenv(failure, "beta")
			err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
			if err == nil || !strings.Contains(err.Error(), "recovery incomplete") {
				t.Fatalf("partial cleanup failure hidden: %v", err)
			}
			calls, _ := os.ReadFile(dockerLog)
			broker, _ := os.ReadFile(orbLog)
			if strings.Contains(string(calls), " stop ") || strings.Contains(string(calls), " rm ") || strings.Contains(string(calls), " up ") || strings.Contains(string(broker), "retire --config /etc/gha-budget/host.json --runner mbp-alpha") {
				t.Fatalf("unsafe batch rollback: %s %s", calls, broker)
			}
			if c.containerState("alpha") != "running" || len(entries()) != 3 {
				t.Fatalf("incomplete recovery lost active listener or registrations: %v", entries())
			}
		})
	}
}

func TestCandidateRecoveryAndRemovalFailuresPreserveOrgEntries(t *testing.T) {
	for _, failure := range []string{"FLEET_FAIL_RECOVER", "FLEET_UNCERTAIN_REMOVE"} {
		t.Run(failure, func(t *testing.T) {
			c, _ := candidateConfig(t)
			_, dockerLog, _ := admissionFixtures(t, c)
			_, entries := stubJITWithOrgEntries(t)
			t.Setenv("FLEET_FAIL_REGISTER", "beta")
			t.Setenv(failure, "beta")
			err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
			if err == nil || !strings.Contains(err.Error(), "recovery incomplete") {
				t.Fatalf("unsafe rollback reported success: %v", err)
			}
			calls, _ := os.ReadFile(dockerLog)
			if strings.Contains(string(calls), " rm ") || c.containerState("alpha") != "running" || c.containerState("beta") != "exited" || len(entries()) != 3 {
				t.Fatalf("uncertain recovery lost listener or registration: %s entries=%v", calls, entries())
			}
			receipts, readErr := loadListenerReceipts()
			if readErr != nil || receipts.Attempts["beta"].ContainerID == "" {
				t.Fatalf("uncertain removal lost exact ID: %v %v", receipts, readErr)
			}
		})
	}
}

func TestCandidateRecoveryIdentityChangeLeavesReplacementUntouched(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	t.Setenv("FLEET_FAIL_REGISTER", "beta")
	t.Setenv("FLEET_CHANGE_IDENTITY", "beta")
	err := c.provisionLinux([]string{"alpha", "beta"}, "fixture")
	if err == nil || !strings.Contains(err.Error(), "recovery incomplete") {
		t.Fatalf("identity change hidden: %v", err)
	}
	receipts, readErr := loadListenerReceipts()
	_, currentID := c.containerInfo("beta")
	calls, _ := os.ReadFile(dockerLog)
	if readErr != nil || receipts.Attempts["beta"].ContainerID == "" || currentID == receipts.Attempts["beta"].ContainerID || strings.Contains(string(calls), " rm ") || len(entries()) != 3 {
		t.Fatalf("touched replacement or lost uncertain identity: receipts=%v current=%s calls=%s entries=%v err=%v", receipts, currentID, calls, entries(), readErr)
	}
}

func TestContainerModeTransitionsRefusedBeforeMutation(t *testing.T) {
	for _, direction := range []string{"candidate-to-legacy", "legacy-to-candidate"} {
		for _, operation := range []string{"provision", "teardown", "reconcile"} {
			t.Run(direction+"/"+operation, func(t *testing.T) {
				c, _ := candidateConfig(t)
				states, dockerLog, orbLog := candidateLifecycleFixtures(t, c)
				if err := os.WriteFile(filepath.Join(states, "alpha"), []byte("running"), 0600); err != nil {
					t.Fatal(err)
				}
				if direction == "candidate-to-legacy" {
					c.ContainerContract = ""
				} else {
					t.Setenv("FLEET_CONTAINER_MODE", "legacy")
				}
				var err error
				switch operation {
				case "provision":
					err = c.provisionLinux([]string{"alpha"}, "fixture")
				case "teardown":
					err = c.teardownLinux([]string{"alpha"}, "fixture")
				case "reconcile":
					_, err = c.reconcile("linux", 3, "fixture")
				}
				if err == nil || !strings.Contains(err.Error(), "mode change refused") {
					t.Fatalf("unsafe transition accepted: %v", err)
				}
				calls, _ := os.ReadFile(dockerLog)
				broker, _ := os.ReadFile(orbLog)
				if strings.Contains(string(calls), "compose") || len(broker) != 0 {
					t.Fatalf("transition mutated listeners: docker=%s broker=%s", calls, broker)
				}
			})
		}
	}
}

func TestCandidateTeardownKeepsUnrelatedOrphansAndValidatesWholeBatch(t *testing.T) {
	for _, laterInvalid := range []bool{false, true} {
		t.Run(fmt.Sprint(laterInvalid), func(t *testing.T) {
			c, _ := candidateConfig(t)
			states, dockerLog, orbLog := admissionFixtures(t, c)
			_, entries := stubJITWithOrgEntries(t)
			letters := []string{"alpha"}
			if laterInvalid {
				letters = append(letters, "beta")
			}
			if err := c.provisionLinux(letters, "fixture"); err != nil {
				t.Fatal(err)
			}
			setAdmissionState(t, states, "alpha", "exited")
			before, _ := os.ReadFile(dockerLog)
			brokerBefore, _ := os.ReadFile(orbLog)
			err := c.teardownLinux(letters, "fixture")
			if laterInvalid {
				if err == nil || !strings.Contains(err.Error(), "teardown refuses") {
					t.Fatalf("later live listener accepted: %v", err)
				}
				calls, _ := os.ReadFile(dockerLog)
				broker, _ := os.ReadFile(orbLog)
				if strings.Contains(string(calls[len(before):]), "compose") || len(broker) != len(brokerBefore) || len(entries()) != 3 {
					t.Fatalf("partially tore down invalid batch: %s %s %v", calls, broker, entries())
				}
			} else if err != nil || len(entries()) != 1 || entries()[0] != "mbp-omega-2" || c.containerState("alpha") != "" {
				t.Fatalf("teardown deleted unrelated orphan or failed: %v entries=%v", err, entries())
			}
		})
	}
}
func TestRefreshDriftScanSurfacesBrokenContract(t *testing.T) {
	c, _ := candidateConfig(t)
	if err := os.Remove(c.ContainerContract); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "docker-calls")
	t.Setenv("DOCKER_ARGS", calls)
	docker := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_ARGS"
if [ "$1" = info ]; then echo 27.0.0; exit 0; fi
case "$3" in
  *State*) echo "running cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc";;
  *Image*) echo old-image;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if _, err := c.replaceExited(c.linuxLetters(), replaceOpts{drift: true}); err == nil ||
		!strings.Contains(err.Error(), "container contract file is missing or untrusted") {
		t.Fatalf("broken contract was masked by the drift scan: %v", err)
	}
	if data, err := os.ReadFile(calls); err == nil && strings.Contains(string(data), "inspect") {
		t.Fatalf("drift scan inspected listeners under a broken contract: %s", data)
	}
}
