//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReconcilePreservesProvisionPhaseErrors(t *testing.T) {
	for _, tc := range []struct {
		name, failedMissing string
		stale               bool
	}{
		{name: "missing failure without later failure", failedMissing: "alpha"},
		{name: "stale failure without earlier failure", stale: true},
		{name: "missing and stale failures", failedMissing: "alpha", stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := candidateConfig(t)
			states, _, _ := admissionFixtures(t, c)
			stubJITWithOrgEntries(t)
			if err := c.provisionLinux([]string{"beta"}, "fixture"); err != nil {
				t.Fatal(err)
			}
			if tc.stale {
				path := filepath.Join(states, "beta")
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				var row map[string]any
				if err := json.Unmarshal(data, &row); err != nil {
					t.Fatal(err)
				}
				row["image"] = "old-image"
				data, readErr = json.Marshal(row)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("FLEET_FAIL_REGISTER", tc.failedMissing)
			result, err := c.reconcile("linux", 3, "fixture")
			if result == nil || err == nil {
				t.Fatalf("expected partial result and error: %v %v", result, err)
			}
			// Walk all branches: errors.As alone returns only the first matching phase.
			var phases []*candidateProvisionError
			var collect func(error)
			collect = func(e error) {
				if p, ok := e.(*candidateProvisionError); ok {
					phases = append(phases, p)
					return
				}
				if multi, ok := e.(interface{ Unwrap() []error }); ok {
					for _, child := range multi.Unwrap() {
						collect(child)
					}
				} else if one := errors.Unwrap(e); one != nil {
					collect(one)
				}
			}
			collect(err)
			want := map[string]bool{}
			if tc.failedMissing != "" {
				want[tc.failedMissing] = true
			}
			if tc.stale {
				want["beta"] = true
			}
			if len(phases) != len(want) {
				t.Fatalf("typed phase errors = %v, want failures for %v: %v", phases, want, err)
			}
			for _, phase := range phases {
				if len(phase.failures) != 1 {
					t.Fatalf("unexpected phase failures: %v", phase.failures)
				}
				for letter := range phase.failures {
					if !want[letter] {
						t.Fatalf("unexpected failure %s: %v", letter, err)
					}
					delete(want, letter)
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing typed errors: %v", want)
			}
			alpha := "created"
			if tc.failedMissing != "" {
				alpha = "failed (see output above)"
			}
			beta := "already running"
			if tc.stale {
				beta = "failed to recreate (see output above)"
			}
			for letter, expected := range map[string]string{"alpha": alpha, "beta": beta, "gamma": "created"} {
				if got := result.Outcomes[letter]; got != expected {
					t.Errorf("%s outcome = %q, want %q", letter, got, expected)
				}
			}
		})
	}
}

// Stateful subprocess adapters model the broker's durable phase separately
// from Docker state. In particular, failed register is not assumed registered.
func admissionFixtures(t *testing.T, c *Config) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	states := filepath.Join(root, "states")
	for _, dir := range []string{bin, states} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dockerLog, orbLog := filepath.Join(root, "docker.log"), filepath.Join(root, "orb.log")
	t.Setenv("ADMISSION_STATES", states)
	t.Setenv("ADMISSION_DOCKER_LOG", dockerLog)
	t.Setenv("ADMISSION_ORB_LOG", orbLog)
	contract, err := c.containerContract()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMISSION_IMAGE", contract.Image)
	script := `#!/usr/bin/python3
import json, os, pathlib, sys
root = pathlib.Path(os.environ['ADMISSION_STATES'])
args = sys.argv[1:]
is_orb = pathlib.Path(sys.argv[0]).name == 'orb'
log = os.environ['ADMISSION_ORB_LOG' if is_orb else 'ADMISSION_DOCKER_LOG']
with open(log, 'a') as f: f.write(' '.join(args) + '\n')
def load(letter):
 p = root / letter
 return json.loads(p.read_text()) if p.exists() else None
def save(letter, row): (root / letter).write_text(json.dumps(row))
def fail(flag, letter, name):
 return os.environ.get(flag) in (letter, name)
if not is_orb:
 if args[0] == 'ps':
  for p in root.iterdir():
   if p.name.startswith('.'): continue
   row = load(p.name)
   gen = '' if os.environ.get('FLEET_CONTAINER_MODE') == 'legacy' else 'fixture-generation'
   print('github-runner-mbp-' + p.name + '|' + gen)
  sys.exit(0)
 if args[0] == 'inspect':
  key = args[-1]
  letter = key.rsplit('-', 1)[-1]
  row = load(letter) if not len(key) == 64 else None
  if len(key) == 64:
   for p in root.iterdir():
    if not p.name.startswith('.') and load(p.name)['id'] == key: letter, row = p.name, load(p.name)
  if not row: print('No such container', file=sys.stderr); sys.exit(1)
  if 'Config.Image' in args[2]: print(row.get('image', os.environ['ADMISSION_IMAGE']))
  elif 'gha.epoch' in args[2]: print(row['epoch'])
  elif 'State.Status' in args[2]: print(row['state'] + ' ' + row['id'])
  sys.exit(0)
 if args[0] == 'compose':
  op = args[3]
  for service in args[4:]:
   if service.startswith('-'): continue
   letter = service.rsplit('-', 1)[-1]
   if op == 'create':
    counter = root / ('.counter-' + letter)
    n = int(counter.read_text()) + 1 if counter.exists() else 1
    counter.write_text(str(n))
    if fail('FLEET_FAIL_CREATE', letter, 'mbp-' + letter): sys.exit(19)
    save(letter, {'state':'created','id':('%064x' % (n * 10 + ['alpha','beta','gamma'].index(letter))), 'epoch':os.environ['FLEETY_LISTENER_EPOCH_' + letter.upper()], 'image':os.environ['ADMISSION_IMAGE']})
    if os.environ.get('FLEET_CHANGE_CONTEXT_AT_CREATE'):
     (root / '.changed-context').write_text(os.environ['FLEET_CHANGE_CONTEXT_AT_CREATE'])
    if fail('FLEET_LOST_CREATE_REPLY', letter, 'mbp-' + letter): sys.exit(19)
  sys.exit(0)
 sys.exit(0)
op = args[5]
def arg(k): return args[args.index(k) + 1] if k in args else ''
name, ident, epoch = arg('--runner'), arg('--container'), arg('--epoch')
letter = name.rsplit('-', 1)[-1]
if op == 'preflight': sys.exit(75 if fail('FLEET_FAIL_PREFLIGHT', letter, name) else 0)
if op == 'listener-context':
 existing = root / ('.broker-' + letter)
 empty = load(letter) is None and (not existing.exists() or json.loads(existing.read_text())['phase']=='closed')
 print(json.dumps({'v':1,'ok':True,'protocol':'created-id-v1','runner_name':name,'daemon_id':'fixture-daemon','host_boot_id':'fixture-boot','launch_sha256':'a'*64,'slot_empty':empty})); sys.exit(0)
expected = {'daemon_id':arg('--expected-daemon-id'),'host_boot_id':arg('--expected-host-boot-id'),'launch_sha256':arg('--expected-launch-sha256')}
current = {'daemon_id':'fixture-daemon','host_boot_id':'fixture-boot','launch_sha256':'a'*64}
if (root / '.changed-context').exists(): current[(root / '.changed-context').read_text()] = 'changed'
if current != expected: sys.exit(75)
p = root / ('.broker-' + letter)
broker = json.loads(p.read_text()) if p.exists() else None
row = load(letter)
def persist(b): p.write_text(json.dumps(b))
def reply(b):
 print(json.dumps({'v':1,'ok':True,'phase':b['phase'],'broker_healthy':b['phase']=='active' and row is not None and row['state']=='running' and not (op=='listener-status' and fail('FLEET_STATUS_UNHEALTHY',letter,name)),'identity':{'runner_name':name,'listener_container_id':b['id'],'listener_epoch':b['epoch'],'generation_sha256':'c'*64,'daemon_id':'fixture-daemon','host_boot_id':'fixture-boot'}}))
if op == 'admit':
 if not row or row['id'] != ident or row['epoch'] != epoch: sys.exit(75)
 if broker and broker['id'] == ident and broker['phase'] == 'active': reply(broker); sys.exit(0)
 if row['state'] != 'created': sys.exit(75)
 broker = {'id':ident,'epoch':epoch,'phase':'starting'}; persist(broker)
 if fail('FLEET_FAIL_REGISTER', letter, name):
  row['state'] = 'exited'; save(letter,row); sys.exit(75)
 row['state'] = 'running'; save(letter,row)
 broker['phase'] = 'active'; persist(broker)
 if fail('FLEET_LOST_ADMIT_REPLY', letter, name): sys.exit(75)
 reply(broker); sys.exit(0)
if not broker or broker['id'] != ident or broker['epoch'] != epoch: sys.exit(75)
if op == 'listener-status': reply(broker); sys.exit(0)
if op == 'retire':
 if fail('FLEET_FAIL_RECOVER', letter, name): sys.exit(76)
 if row and broker['phase'] == 'active' and row['state'] != 'exited': sys.exit(75)
 broker['phase'] = 'recovering'; persist(broker)
 if row:
  if fail('FLEET_FAIL_STOP', letter, name) or fail('FLEET_STILL_RUNNING', letter, name): sys.exit(75)
  row['state'] = 'exited'; save(letter,row)
  if fail('FLEET_CHANGE_IDENTITY', letter, name):
   row['id'] = 'f'*64; save(letter,row); sys.exit(75)
 broker['phase'] = 'recovered'; persist(broker)
 if fail('FLEET_UNCERTAIN_REMOVE', letter, name): sys.exit(75)
 if row: (root / letter).unlink()
 broker['phase'] = 'closed'; persist(broker)
 row = None; reply(broker); sys.exit(0)
sys.exit(75)
`
	for _, name := range []string{"docker", "orb"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin:/sbin")
	return states, dockerLog, orbLog
}

func setAdmissionState(t *testing.T, states, letter, state string) {
	t.Helper()
	path := filepath.Join(states, letter)
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	row["state"] = state
	data, readErr = json.Marshal(row)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionLostReplyDoesNotStopActiveListener(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, orbLog := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	t.Setenv("FLEET_LOST_ADMIT_REPLY", "alpha")
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	r, err := loadListenerReceipts()
	if err != nil || r.Attempts["alpha"].Phase != "active" {
		t.Fatalf("lost reply lost active identity: receipts=%v err=%v", r, err)
	}
	if healthy, err := c.candidateHealthy("alpha", r.Attempts["alpha"].ContainerID); err != nil || !healthy {
		t.Fatalf("active joined identity not healthy: %v %v", healthy, err)
	}
	docker, _ := os.ReadFile(dockerLog)
	orb, _ := os.ReadFile(orbLog)
	if strings.Contains(string(docker), " up ") || strings.Contains(string(docker), " stop ") || strings.Contains(string(docker), " rm ") || strings.Contains(string(orb), " retire ") {
		t.Fatalf("lost reply stopped/recreated active work: docker=%s broker=%s", docker, orb)
	}
}

func TestAdmissionPartialBatchPreservesEarlierActiveListener(t *testing.T) {
	c, _ := candidateConfig(t)
	_, _, orbLog := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	t.Setenv("FLEET_FAIL_REGISTER", "beta")
	if err := c.provisionLinux([]string{"alpha", "beta"}, "fixture"); err == nil {
		t.Fatal("beta's failure was hidden")
	}
	r, err := loadListenerReceipts()
	if err != nil || r.Attempts["alpha"].Phase != "active" {
		t.Fatalf("partial failure lost alpha: %v %v", r, err)
	}
	if r.Attempts["beta"].Phase != "retired" {
		t.Fatal("confirmed beta cleanup lost its bounded terminal receipt")
	}
	if state := c.containerState("alpha"); state != "running" {
		t.Fatalf("alpha interrupted: %s", state)
	}
	if state := c.containerState("beta"); state != "" {
		t.Fatalf("unregistered beta not removed: %s", state)
	}
	if len(entries()) != 2 || !containsStr(entries(), "mbp-linux-alpha") || !containsStr(entries(), "mbp-omega-2") {
		t.Fatalf("wrong org cleanup scope: %v", entries())
	}
	broker, _ := os.ReadFile(orbLog)
	if strings.Contains(string(broker), "retire --config /etc/gha-budget/host.json --runner mbp-alpha") {
		t.Fatalf("rolled back earlier active alpha: %s", broker)
	}
}

func TestAdmissionPendingRecoveryFailurePreservesExactReceiptAndOrgEntry(t *testing.T) {
	for _, failure := range []string{"FLEET_FAIL_RECOVER", "FLEET_FAIL_STOP", "FLEET_STILL_RUNNING", "FLEET_UNCERTAIN_REMOVE", "FLEET_CHANGE_IDENTITY"} {
		t.Run(failure, func(t *testing.T) {
			c, _ := candidateConfig(t)
			admissionFixtures(t, c)
			_, entries := stubJITWithOrgEntries(t)
			t.Setenv("FLEET_FAIL_REGISTER", "beta")
			t.Setenv(failure, "beta")
			if err := c.provisionLinux([]string{"beta"}, "fixture"); err == nil || !strings.Contains(err.Error(), "recovery incomplete") {
				t.Fatalf("uncertain recovery not held: %v", err)
			}
			r, err := loadListenerReceipts()
			if err != nil || r.Attempts["beta"].ContainerID == "" || !containsStr(entries(), "mbp-linux-beta") {
				t.Fatalf("uncertain cleanup lost identity or registration: %v %v entries=%v", r, err, entries())
			}
		})
	}
}

func TestAdmissionReceiptsRejectUntrustedOrMalformedState(t *testing.T) {
	for _, variant := range []string{"mode", "malformed", "oversized", "symlink"} {
		t.Run(variant, func(t *testing.T) {
			useTempConfig(t)
			if err := os.MkdirAll(configDir(), 0700); err != nil {
				t.Fatal(err)
			}
			data, mode := []byte("bad-json"), os.FileMode(0600)
			if variant == "mode" {
				data, mode = []byte(`{"version":1,"attempts":{}}`), 0644
			}
			if variant == "oversized" {
				data = []byte(strings.Repeat(" ", listenerReceiptLimit+1))
			}
			if err := os.WriteFile(listenerReceiptPath(), data, mode); err != nil {
				t.Fatal(err)
			}
			if variant == "symlink" {
				target := filepath.Join(t.TempDir(), "receipt")
				if err := os.Rename(listenerReceiptPath(), target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, listenerReceiptPath()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := loadListenerReceipts(); err == nil {
				t.Fatal("untrusted receipt silently reset")
			}
		})
	}
}

func TestAdmissionLostCreateReplyResumesRetainedEpochWithoutRemint(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	minted, _ := stubJITWithOrgEntries(t)
	t.Setenv("FLEET_LOST_CREATE_REPLY", "alpha")
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err == nil || !strings.Contains(err.Error(), "create uncertain") {
		t.Fatalf("lost create result not held: %v", err)
	}
	r, receiptErr := loadListenerReceipts()
	if receiptErr != nil || r.Attempts["alpha"].Phase != "creating" || r.Attempts["alpha"].ContainerID != "" {
		t.Fatalf("create intent not retained: %v %v", r, receiptErr)
	}
	epoch := r.Attempts["alpha"].Epoch
	t.Setenv("FLEET_LOST_CREATE_REPLY", "")
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	r, receiptErr = loadListenerReceipts()
	if receiptErr != nil || r.Attempts["alpha"].Epoch != epoch || r.Attempts["alpha"].Phase != "active" || len(*minted) != 1 {
		t.Fatalf("lost reply minted another registration or changed identity: %v %v %v", r, receiptErr, *minted)
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Count(string(calls), " create ") != 1 {
		t.Fatalf("uncertain create repeated: %s", calls)
	}
	data, _ := os.ReadFile(listenerReceiptPath())
	if strings.Contains(string(data), "jit-") || strings.Contains(string(data), "fixture-token") {
		t.Fatal("credential persisted in caller receipt")
	}
}

func TestAdmissionInterruptedProjectionIsRetriedByScanWithoutReplacement(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_STATUS_UNHEALTHY", "alpha")
	replace, kept, unknown := c.linuxScan([]string{"alpha"}, false)
	if len(replace) != 1 || replace[0] != "alpha" || len(kept) != 0 || len(unknown) != 0 {
		t.Fatalf("known interrupted identity not selected for exact retry: %v %v %v", replace, kept, unknown)
	}
	before, _ := os.ReadFile(dockerLog)
	if err := c.provisionLinux(replace, "fixture"); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(string(calls[len(before):]), "compose") {
		t.Fatalf("projection retry recreated listener: %s", calls)
	}
}

func TestAdmissionRejectsContextChangeBeforeBrokerMutation(t *testing.T) {
	for _, field := range []string{"daemon_id", "host_boot_id", "launch_sha256"} {
		t.Run(field, func(t *testing.T) {
			c, _ := candidateConfig(t)
			states, _, orbLog := admissionFixtures(t, c)
			stubJITWithOrgEntries(t)
			t.Setenv("FLEET_CHANGE_CONTEXT_AT_CREATE", field)
			if err := c.provisionLinux([]string{"alpha"}, "fixture"); err == nil {
				t.Fatal("changed context admitted")
			}
			if c.containerState("alpha") != "created" {
				t.Fatal("context mismatch started the listener")
			}
			if _, err := os.Stat(filepath.Join(states, ".broker-alpha")); !os.IsNotExist(err) {
				t.Fatalf("context mismatch bound or activated: %v", err)
			}
			r, err := loadListenerReceipts()
			calls, _ := os.ReadFile(orbLog)
			if err != nil || r.Attempts["alpha"].ContainerID == "" || !strings.Contains(string(calls), "--expected-daemon-id fixture-daemon --expected-host-boot-id fixture-boot --expected-launch-sha256 ") {
				t.Fatalf("expected context not sent from retained receipt: %v %v %s", r, err, calls)
			}
		})
	}
}

func TestAdmissionReconcileZeroRetiresOnlySelectedStoppedPool(t *testing.T) {
	c, _ := candidateConfig(t)
	states, _, _ := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	if err := c.provisionLinux(c.linuxLetters(), "fixture"); err != nil {
		t.Fatal(err)
	}
	for _, letter := range c.linuxLetters() {
		setAdmissionState(t, states, letter, "exited")
	}
	result, err := c.reconcile("linux", 0, "fixture")
	if err != nil || result == nil || len(entries()) != 1 || entries()[0] != "mbp-omega-2" {
		t.Fatalf("actual teardown-all failed or deleted unrelated registration: %v %v %v", result, err, entries())
	}
	r, err := loadListenerReceipts()
	if err != nil || len(r.Attempts) != 3 {
		t.Fatalf("confirmed teardown lost bounded terminal receipts: %v %v", r, err)
	}
	for _, a := range r.Attempts {
		if a.Phase != "retired" {
			t.Fatalf("confirmed teardown retained a live receipt: %v", a)
		}
	}
}

func TestAdmissionPartialSuccessReportedPerLetter(t *testing.T) {
	for _, operation := range []string{"reconcile", "refresh"} {
		t.Run(operation, func(t *testing.T) {
			c, _ := candidateConfig(t)
			admissionFixtures(t, c)
			stubJITWithOrgEntries(t)
			c.token = "fixture"
			t.Setenv("FLEET_FAIL_REGISTER", "beta")
			if operation == "reconcile" {
				result, err := c.reconcile("linux", 3, "fixture")
				if err == nil || result == nil || result.Outcomes["alpha"] != "created" || result.Outcomes["gamma"] != "created" || !strings.Contains(result.Outcomes["beta"], "failed") {
					t.Fatalf("partial outcomes lost: %v %v", result, err)
				}
			} else {
				result, err := c.replaceExited([]string{"alpha", "beta"}, replaceOpts{track: true})
				if err == nil || len(result.started) != 1 || result.started[0] != "alpha" || len(result.failed) != 1 || result.failed[0] != "beta" || result.ids["alpha"] == "" {
					t.Fatalf("refresh lost successful identity or failure scope: %+v %v", result, err)
				}
			}
		})
	}
}

func TestRefreshAllMintFailuresSkipHousekeeping(t *testing.T) {
	c, _ := candidateConfig(t)
	_, dockerLog, _ := admissionFixtures(t, c)
	c.ContainerContract = "" // Legacy mode permits docker-prune.
	stubJIT(t, "mbp-linux-alpha", "mbp-linux-beta")
	c.token = "fixture"
	result, err := c.replaceExited([]string{"alpha", "beta"}, replaceOpts{drift: true})
	if err == nil || len(result.started) != 0 || len(result.failed) != 2 {
		t.Fatalf("expected both starts to fail: %+v %v", result, err)
	}
	calls, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "docker-prune") {
		t.Fatalf("housekeeping started without a runner: %s", calls)
	}
}

func TestAdmissionTeardownResumesAfterPartialSuccess(t *testing.T) {
	for _, failure := range []string{"FLEET_FAIL_RECOVER", "FLEET_FAIL_ORG_DELETE"} {
		t.Run(failure, func(t *testing.T) {
			c, _ := candidateConfig(t)
			states, _, orbLog := admissionFixtures(t, c)
			_, entries := stubJITWithOrgEntries(t)
			if err := c.provisionLinux(c.linuxLetters(), "fixture"); err != nil {
				t.Fatal(err)
			}
			for _, letter := range c.linuxLetters() {
				setAdmissionState(t, states, letter, "exited")
			}
			t.Setenv(failure, map[string]string{"FLEET_FAIL_RECOVER": "mbp-beta", "FLEET_FAIL_ORG_DELETE": "mbp-linux-beta"}[failure])
			if _, err := c.reconcile("linux", 0, "fixture"); err == nil {
				t.Fatal("partial teardown failure hidden")
			}
			r, err := loadListenerReceipts()
			if err != nil || r.Attempts["alpha"].Phase != "retired" {
				t.Fatalf("successful first retirement lost terminal proof: %v %v", r, err)
			}
			t.Setenv(failure, "")
			if _, err := c.reconcile("linux", 0, "fixture"); err != nil {
				t.Fatalf("teardown did not resume: %v", err)
			}
			if len(entries()) != 1 || entries()[0] != "mbp-omega-2" {
				t.Fatalf("resumed cleanup lost registration scope: %v", entries())
			}
			calls, _ := os.ReadFile(orbLog)
			if strings.Count(string(calls), "retire --config /etc/gha-budget/host.json --runner mbp-alpha") != 1 {
				t.Fatalf("terminal alpha was retired again: %s", calls)
			}
		})
	}
}

func TestAdmissionTeardownPartiallyProvisionedPoolRequiresBrokerEmptyProof(t *testing.T) {
	c, _ := candidateConfig(t)
	states, _, _ := admissionFixtures(t, c)
	_, entries := stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	setAdmissionState(t, states, "alpha", "exited")
	if _, err := c.reconcile("linux", 0, "fixture"); err != nil {
		t.Fatalf("uncreated slots prevented proven cleanup: %v", err)
	}
	if len(entries()) != 1 || entries()[0] != "mbp-omega-2" {
		t.Fatalf("unrelated org entry removed: %v", entries())
	}
}

func TestAdmissionTeardownHoldsUnrecordedPendingSlotBeforeAnyRetirement(t *testing.T) {
	c, _ := candidateConfig(t)
	states, _, orbLog := admissionFixtures(t, c)
	stubJITWithOrgEntries(t)
	if err := c.provisionLinux([]string{"alpha"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	setAdmissionState(t, states, "alpha", "exited")
	if err := os.WriteFile(filepath.Join(states, ".broker-beta"), []byte(`{"phase":"starting"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.reconcile("linux", 0, "fixture"); err == nil || !strings.Contains(err.Error(), "proven the unrecorded slot empty") {
		t.Fatalf("unrecorded pending slot was treated as empty: %v", err)
	}
	calls, _ := os.ReadFile(orbLog)
	if strings.Contains(string(calls), " retire ") || c.containerState("alpha") != "exited" {
		t.Fatalf("batch was partially retired before empty proof: %s", calls)
	}
}
