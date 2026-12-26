//go:build darwin || linux

package fleet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const listenerAdmissionProtocol = "created-id-v1"
const listenerReceiptLimit = 64 * 1024

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type listenerIdentity struct {
	RunnerName  string `json:"runner_name"`
	ContainerID string `json:"listener_container_id"`
	Epoch       string `json:"listener_epoch"`
	Generation  string `json:"generation_sha256"`
	DaemonID    string `json:"daemon_id"`
	HostBootID  string `json:"host_boot_id"`
}

type listenerReply struct {
	Version       int              `json:"v"`
	OK            bool             `json:"ok"`
	Protocol      string           `json:"protocol"`
	Phase         string           `json:"phase"`
	BrokerHealthy bool             `json:"broker_healthy"`
	Identity      listenerIdentity `json:"identity"`
	RunnerName    string           `json:"runner_name"`
	DaemonID      string           `json:"daemon_id"`
	HostBootID    string           `json:"host_boot_id"`
	LaunchSHA256  string           `json:"launch_sha256"`
	SlotEmpty     bool             `json:"slot_empty"`
}

// No JIT credential is persisted. The intent precedes Compose create, and its
// exact ID is retained across every uncertain broker reply or cleanup failure.
type listenerAttempt struct {
	Name         string `json:"name"`
	Epoch        string `json:"epoch"`
	ContainerID  string `json:"container_id"`
	ContractHash string `json:"contract_sha256"`
	DaemonID     string `json:"daemon_id"`
	HostBootID   string `json:"host_boot_id"`
	LaunchSHA256 string `json:"launch_sha256"`
	Phase        string `json:"phase"`
}

type listenerReceipts struct {
	Version  int                        `json:"version"`
	Attempts map[string]listenerAttempt `json:"attempts"`
}

type candidateProvisionError struct {
	failures map[string]error
	cause    error // batch-wide failure; successful starts are not established
}

func (e *candidateProvisionError) Error() string {
	return errors.Join(e.Unwrap()...).Error()
}

func (e *candidateProvisionError) Unwrap() []error {
	var failures []error
	if e.cause != nil {
		failures = append(failures, e.cause)
	}
	for _, letter := range Letters {
		if err := e.failures[letter]; err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", letter, err))
		}
	}
	return failures
}

func candidateLetterFailed(err error, letter string) bool {
	var partial *candidateProvisionError
	if errors.As(err, &partial) {
		return partial.cause != nil || partial.failures[letter] != nil
	}
	return err != nil
}

func listenerReceiptPath() string { return filepath.Join(configDir(), "listener-attempts.json") }

func loadListenerReceipts() (*listenerReceipts, error) {
	r := &listenerReceipts{Version: 1, Attempts: map[string]listenerAttempt{}}
	f, err := os.OpenFile(listenerReceiptPath(), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listener receipts untrusted: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > listenerReceiptLimit {
		return nil, errors.New("listener receipts untrusted")
	}
	data, err := io.ReadAll(io.LimitReader(f, listenerReceiptLimit+1))
	if err != nil || len(data) > listenerReceiptLimit {
		return nil, errors.New("listener receipts unreadable or oversized")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(r); err != nil {
		return nil, fmt.Errorf("listener receipts corrupt: %w", err)
	}
	if d.Decode(new(any)) != io.EOF || r.Version != 1 || r.Attempts == nil || len(r.Attempts) > 3 {
		return nil, errors.New("listener receipts corrupt")
	}
	for letter, a := range r.Attempts {
		if !containsStr(Letters[:3], letter) || a.Name != "mbp-"+letter || !uuidPattern.MatchString(a.Epoch) ||
			!fullSHA256.MatchString(a.ContractHash) || !fullSHA256.MatchString(a.LaunchSHA256) || a.DaemonID == "" || a.HostBootID == "" ||
			(a.ContainerID != "" && !fullSHA256.MatchString(a.ContainerID)) ||
			(a.ContainerID == "" && a.Phase != "intent" && a.Phase != "creating" && a.Phase != "retired") ||
			!containsStr([]string{"intent", "creating", "created", "active", "closed", "retired"}, a.Phase) {
			return nil, errors.New("listener receipt identity is incomplete")
		}
	}
	return r, nil
}

func (r *listenerReceipts) save() error {
	data, marshalErr := json.Marshal(r)
	if marshalErr != nil {
		return marshalErr
	}
	if len(r.Attempts) > 3 || len(data) > listenerReceiptLimit {
		return errors.New("listener receipt capacity exceeded")
	}
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		return err
	}
	if err := writeFileAtomic(listenerReceiptPath(), data, 0600); err != nil {
		return err
	}
	dir, marshalErr := os.Open(configDir())
	if marshalErr != nil {
		return marshalErr
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (c *Config) listenerContractHash(contract *ContainerContract) string {
	data, _ := json.Marshal(struct {
		Contract    *ContainerContract
		CPU, Memory string
	}{contract, c.CPUS, c.MemLimit})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (contract *ContainerContract) listenerOperation(op, name, id, epoch string, expected *listenerAttempt) (listenerReply, error) {
	var reply listenerReply
	args := []string{"-m", contract.Machine, "sudo", "python3", "/opt/runner-fleet/runner-container-budget.py", op,
		"--config", "/etc/gha-budget/host.json", "--runner", name, "--policy", contract.Policies[name],
		"--contract-sha256", contract.SharedContractSHA256}
	if op != "listener-context" {
		if !fullSHA256.MatchString(id) || !uuidPattern.MatchString(epoch) || expected == nil || expected.DaemonID == "" || expected.HostBootID == "" || !fullSHA256.MatchString(expected.LaunchSHA256) {
			return reply, errors.New("candidate listener exact identity unavailable")
		}
		args = append(args, "--container", id, "--epoch", epoch)
		args = append(args, "--expected-daemon-id", expected.DaemonID, "--expected-host-boot-id", expected.HostBootID,
			"--expected-launch-sha256", expected.LaunchSHA256)
	}
	out, err := runTimed(queryTimeout, "", false, "orb", args...)
	if err != nil {
		return reply, fmt.Errorf("candidate VM broker %s refused: %w", op, err)
	}
	if len(out) > listenerReceiptLimit || json.Unmarshal(out, &reply) != nil || reply.Version != 1 || !reply.OK {
		return reply, fmt.Errorf("candidate VM broker %s returned no valid receipt", op)
	}
	return reply, nil
}

func (a listenerAttempt) matches(reply listenerReply, generation string) bool {
	i := reply.Identity
	return i.RunnerName == a.Name && i.ContainerID == a.ContainerID && i.Epoch == a.Epoch &&
		i.Generation == generation && i.DaemonID == a.DaemonID && i.HostBootID == a.HostBootID
}

func (c *Config) candidateHealthy(letter, id string) (bool, error) {
	contract, err := c.containerContract()
	if err != nil || contract == nil {
		return false, err
	}
	receipts, err := loadListenerReceipts()
	if err != nil {
		return false, err
	}
	a, ok := receipts.Attempts[letter]
	if !ok || a.ContainerID != id || a.ContractHash != c.listenerContractHash(contract) {
		return false, errors.New("candidate listener lacks its exact durable attempt receipt")
	}
	reply, err := contract.listenerOperation("listener-status", a.Name, id, a.Epoch, &a)
	if err != nil {
		return false, err
	}
	return a.matches(reply, contract.Generations[a.Name]) && reply.Phase == "active" && reply.BrokerHealthy, nil
}

// The broker owns admission/start and exact non-force removal. A published
// activation may already have run a job, even when the caller lost the reply.
func (c *Config) retireCandidate(contract *ContainerContract, receipts *listenerReceipts, letter, token string) (err error) {
	finish, err := c.beginAudit("retire-candidate", c.runnerNames("linux", []string{letter}))
	if err != nil {
		return err
	}
	defer finish(&err)
	a, ok := receipts.Attempts[letter]
	if !ok || a.ContainerID == "" || a.ContractHash != c.listenerContractHash(contract) {
		return errors.New("candidate recovery requires its unchanged durable receipt")
	}
	if a.Phase != "closed" {
		reply, err := contract.listenerOperation("retire", a.Name, a.ContainerID, a.Epoch, &a)
		if err != nil {
			return err
		}
		if !a.matches(reply, contract.Generations[a.Name]) || reply.Phase != "closed" {
			return errors.New("candidate broker has not confirmed exact listener removal")
		}
		a.Phase = "closed"
		receipts.Attempts[letter] = a
		if err := receipts.save(); err != nil {
			return err
		}
	}
	if state, _ := c.containerInfo(letter); state != "" {
		return errors.New("candidate listener removal is uncertain; preserving its registration")
	}
	if err := c.removeExactOrgEntries(token, c.registeredNames("linux", letter)); err != nil {
		return err
	}
	a.Phase = "retired"
	receipts.Attempts[letter] = a
	return receipts.save()
}

func (c *Config) provisionCandidateListener(contract *ContainerContract, receipts *listenerReceipts, letter, token string) error {
	name := c.slotName("linux", letter)
	initialState, id := c.containerInfo(letter)
	if initialState == stateUnknown || (initialState != "" && initialState != "created" && initialState != "exited" && initialState != "running" && initialState != "paused") {
		return fmt.Errorf("candidate listener %s has an unknown state: %s", name, initialState)
	}
	a, exists := receipts.Attempts[letter]
	if exists && a.Phase == "retired" && initialState == "" {
		exists = false
	}
	if exists && (a.Name != name || a.ContractHash != c.listenerContractHash(contract)) {
		return errors.New("candidate contract changed with an unfinished listener; held for original-context recovery")
	}
	if initialState == "running" || initialState == "paused" {
		if initialState == "running" && exists && a.ContainerID == id && !c.imageDrifted(letter) {
			return c.admitCandidate(contract, receipts, letter, token)
		}
		return fmt.Errorf("candidate listener %s is running or paused; replacement deferred until natural exit", name)
	}
	if exists && a.ContainerID != "" {
		if initialState != "" && id != a.ContainerID {
			return errors.New("candidate listener changed identity; preserving both receipts and containers")
		}
		if initialState == "created" && a.Phase != "closed" {
			return c.admitCandidate(contract, receipts, letter, token)
		}
		if err := c.retireCandidate(contract, receipts, letter, token); err != nil {
			return err
		}
		exists = false
		initialState = ""
	}
	if initialState != "" {
		if !exists || a.Phase != "creating" || initialState != "created" || !fullSHA256.MatchString(id) {
			return errors.New("candidate container has no durable creation identity; refusing adoption")
		}
		out, err := runTimed(queryTimeout, "", false, "docker", "inspect", "--format", `{{index .Config.Labels "gha.epoch"}}`, id)
		if err != nil || strings.TrimSpace(string(out)) != a.Epoch {
			return errors.New("candidate create result differs from retained attempt epoch")
		}
		a.ContainerID, a.Phase = id, "created"
		receipts.Attempts[letter] = a
		if err := receipts.save(); err != nil {
			return err
		}
		return c.admitCandidate(contract, receipts, letter, token)
	}
	if exists && a.Phase != "intent" {
		return errors.New("candidate create outcome is unconfirmed; retained intent requires exact reconciliation")
	}
	if err := contract.vmOperation("preflight", name, "", ""); err != nil {
		return err
	}
	context, operationErr := contract.listenerOperation("listener-context", name, "", "", nil)
	if operationErr != nil {
		return operationErr
	}
	if context.Protocol != listenerAdmissionProtocol || context.RunnerName != name || context.DaemonID == "" || context.HostBootID == "" || !fullSHA256.MatchString(context.LaunchSHA256) {
		return errors.New("candidate broker lacks the reviewed listener admission protocol")
	}
	if !exists {
		epoch, err := listenerEpoch()
		if err != nil {
			return err
		}
		a = listenerAttempt{Name: name, Epoch: epoch, ContractHash: c.listenerContractHash(contract), DaemonID: context.DaemonID,
			HostBootID: context.HostBootID, LaunchSHA256: context.LaunchSHA256, Phase: "intent"}
	} else if a.DaemonID != context.DaemonID || a.HostBootID != context.HostBootID || a.LaunchSHA256 != context.LaunchSHA256 {
		return errors.New("candidate daemon, boot or trusted launch changed; retained attempt held")
	}
	receipts.Attempts[letter] = a
	if err := receipts.save(); err != nil {
		return err
	}
	// A same-name conflict can delete only an offline, idle registration while
	// Docker has proven this slot absent. No running listener is quiesced here.
	jit, operationErr := c.generateJITConfigBeforeDelete(token, letter, c.jitLabels(), func() error {
		if state, _ := c.containerInfo(letter); state != "" {
			return errors.New("candidate appeared before registration conflict cleanup")
		}
		return nil
	})
	if operationErr != nil {
		return fmt.Errorf("candidate JIT mint failed for %s: %w", name, operationErr)
	}
	if err := os.Setenv(jitEnvVar(letter), jit); err != nil {
		return err
	}
	defer func() { _ = os.Unsetenv(jitEnvVar(letter)) }()
	if err := os.Setenv(epochEnvVar(letter), a.Epoch); err != nil {
		return err
	}
	defer func() { _ = os.Unsetenv(epochEnvVar(letter)) }()
	if _, err := c.generateCompose(); err != nil {
		return err
	}
	a.Phase = "creating"
	receipts.Attempts[letter] = a
	if err := receipts.save(); err != nil {
		return err
	}
	args := append([]string{"create", "--no-recreate", "--no-build", "--no-deps"}, c.composeServices([]string{letter})...)
	if _, err := c.dockerCompose(args...); err != nil {
		return fmt.Errorf("candidate create uncertain; receipt retained: %w", err)
	}
	initialState, id = c.containerInfo(letter)
	if initialState != "created" || !fullSHA256.MatchString(id) {
		return errors.New("candidate create did not yield one exact never-started ID; receipt retained")
	}
	a.ContainerID, a.Phase = id, "created"
	receipts.Attempts[letter] = a
	if err := receipts.save(); err != nil {
		return err
	}
	return c.admitCandidate(contract, receipts, letter, token)
}

func (c *Config) admitCandidate(contract *ContainerContract, receipts *listenerReceipts, letter, token string) error {
	a := receipts.Attempts[letter]
	reply, err := contract.listenerOperation("admit", a.Name, a.ContainerID, a.Epoch, &a)
	if err == nil && a.matches(reply, contract.Generations[a.Name]) && reply.Phase == "active" && reply.BrokerHealthy {
		a.Phase = "active"
		receipts.Attempts[letter] = a
		return receipts.save()
	}
	if err == nil {
		err = errors.New("candidate admission has not produced a healthy active identity")
	}
	status, statusErr := contract.listenerOperation("listener-status", a.Name, a.ContainerID, a.Epoch, &a)
	if statusErr != nil || !a.matches(status, contract.Generations[a.Name]) {
		return fmt.Errorf("%w; broker status unknown, exact receipt retained", err)
	}
	if status.Phase == "active" {
		// A lost reply or failed projection write must never stop active work.
		a.Phase = "active"
		receipts.Attempts[letter] = a
		if saveErr := receipts.save(); saveErr != nil {
			return saveErr
		}
		if status.BrokerHealthy {
			return nil
		}
		return fmt.Errorf("%w; activation may have run, listener held", err)
	}
	if retireErr := c.retireCandidate(contract, receipts, letter, token); retireErr != nil {
		return fmt.Errorf("%w; candidate recovery incomplete: %v", err, retireErr)
	}
	return err
}

func (c *Config) provisionCandidateLinux(contract *ContainerContract, letters []string, token string) error {
	receipts, err := loadListenerReceipts()
	if err != nil {
		return err
	}
	failures := map[string]error{}
	for _, letter := range letters {
		if !containsStr(c.linuxLetters(), letter) {
			return errors.New("candidate provisioning names a runner outside the selected pool")
		}
		_ = os.Unsetenv(epochEnvVar(letter))
		defer func(l string) { _ = os.Unsetenv(epochEnvVar(l)) }(letter)
		state, id := c.containerInfo(letter)
		if state == stateUnknown || (state != "" && state != "created" && state != "exited" && state != "running" && state != "paused") {
			return fmt.Errorf("candidate listener %s has an unknown state: %s", letter, state)
		}
		if state != "" && !fullSHA256.MatchString(id) {
			return errors.New("candidate listener has no inspectable exact container ID")
		}
	}
	for _, letter := range letters {
		if err := c.provisionCandidateListener(contract, receipts, letter, token); err != nil {
			failures[letter] = err
		}
	}
	if len(failures) > 0 {
		return &candidateProvisionError{failures: failures}
	}
	return nil
}

func (c *Config) teardownCandidateLinux(contract *ContainerContract, letters []string, token string) error {
	receipts, err := loadListenerReceipts()
	if err != nil {
		return err
	}
	var empty []string
	// Validate the complete requested batch before touching the first listener.
	for _, letter := range letters {
		state, id := c.containerInfo(letter)
		a, ok := receipts.Attempts[letter]
		if state == "running" || state == "paused" || state == stateUnknown {
			return errors.New("candidate teardown refuses a running or unknown listener")
		}
		if state == "" && ok && a.Phase == "retired" {
			continue
		}
		if state == "" && (!ok || a.Phase == "intent") {
			empty = append(empty, letter)
			continue
		}
		if !ok || a.ContainerID == "" || (state != "" && id != a.ContainerID) || a.ContractHash != c.listenerContractHash(contract) {
			return errors.New("candidate teardown requires an unchanged exact durable receipt")
		}
	}
	for _, letter := range empty {
		context, err := contract.listenerOperation("listener-context", c.slotName("linux", letter), "", "", nil)
		if err != nil {
			return err
		}
		if !context.SlotEmpty || context.Protocol != listenerAdmissionProtocol || context.RunnerName != c.slotName("linux", letter) {
			return errors.New("candidate broker has not proven the unrecorded slot empty")
		}
		if a, ok := receipts.Attempts[letter]; ok && (a.DaemonID != context.DaemonID || a.HostBootID != context.HostBootID || a.LaunchSHA256 != context.LaunchSHA256 || a.ContractHash != c.listenerContractHash(contract)) {
			return errors.New("candidate intent context changed before cancellation")
		}
	}
	for _, letter := range letters {
		a, ok := receipts.Attempts[letter]
		if !ok || a.Phase == "retired" {
			continue
		}
		if containsStr(empty, letter) {
			if err := c.removeExactOrgEntries(token, c.registeredNames("linux", letter)); err != nil {
				return err
			}
			a.Phase = "retired"
			receipts.Attempts[letter] = a
			if err := receipts.save(); err != nil {
				return err
			}
			continue
		}
		if err := c.retireCandidate(contract, receipts, letter, token); err != nil {
			return err
		}
	}
	return nil
}
