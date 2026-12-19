//go:build darwin || linux

package fleet

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const containerContractVersion = "gha-container-v1"

// This explicit file selects a candidate. An image update alone keeps legacy
// compose/JIT behavior. Proofs and policy are VM-root owned, outside macOS shares.
type ContainerContract struct {
	Enabled              bool              `json:"enabled"`
	Version              string            `json:"contract_version"`
	Image                string            `json:"image"`
	SharedContractSHA256 string            `json:"shared_contract_sha256"`
	Machine              string            `json:"orbstack_machine"`
	Policies             map[string]string `json:"policies"`
	Generations          map[string]string `json:"generations"`
}

var exactRunnerName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var fullSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
var candidateImage = regexp.MustCompile(`^ghcr\.io/seankoji-com/careynas-runner:[A-Za-z0-9_.-]+@sha256:[0-9a-f]{64}$`)
var canonicalCPU = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,3})?$`)
var canonicalMemory = regexp.MustCompile(`^[1-9][0-9]*[kmg]?$`)

const candidatePolicyContainerPath = "/etc/careynas-runner/policy.json"

func (c *Config) containerContract() (*ContainerContract, error) {
	if c.ContainerContract == "" {
		return nil, nil
	}
	file, err := os.OpenFile(c.ContainerContract, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("container contract file is missing or untrusted")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 64*1024 {
		return nil, fmt.Errorf("container contract file is missing or untrusted")
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) {
		return nil, fmt.Errorf("container contract owner differs")
	}
	data, err := io.ReadAll(io.LimitReader(file, 64*1024+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64*1024 {
		return nil, fmt.Errorf("container contract too large")
	}
	var contract ContainerContract
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&contract); err != nil {
		return nil, fmt.Errorf("container contract: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("container contract trailing data")
	}
	if !contract.Enabled {
		return nil, fmt.Errorf("container contract explicitly selected but disabled")
	}
	if contract.Version != containerContractVersion || !candidateImage.MatchString(contract.Image) ||
		strings.HasSuffix(contract.Image, "@sha256:"+strings.Repeat("0", 64)) ||
		!fullSHA256.MatchString(contract.SharedContractSHA256) || contract.SharedContractSHA256 == strings.Repeat("0", 64) ||
		!exactRunnerName.MatchString(contract.Machine) {
		return nil, fmt.Errorf("candidate requires an approved immutable image/contract")
	}
	if c.LinuxCount != 3 || len(c.linuxLetters()) != 3 || c.MacCount != 1 {
		return nil, fmt.Errorf("candidate requires exactly three Linux runners and one native runner")
	}
	cpu, cpuErr := strconv.ParseFloat(c.CPUS, 64)
	if cpuErr != nil || cpu <= 0 || !canonicalCPU.MatchString(c.CPUS) || !canonicalMemory.MatchString(c.MemLimit) {
		return nil, fmt.Errorf("candidate outer limits must be explicit positive canonical CPU/memory values")
	}
	if len(contract.Policies) != len(c.linuxLetters()) || len(contract.Generations) != len(c.linuxLetters()) {
		return nil, fmt.Errorf("candidate policies must name only the exact selected Linux pool")
	}
	for _, l := range c.linuxLetters() {
		name := c.runnerName("linux", l)
		if !exactRunnerName.MatchString(name) || contract.Policies[name] != "/etc/gha-budget/policies/"+name+".json" ||
			!fullSHA256.MatchString(contract.Generations[name]) || contract.Generations[name] == strings.Repeat("0", 64) {
			return nil, fmt.Errorf("candidate policy identity is incomplete for %s", name)
		}
	}
	return &contract, nil
}

func (c *Config) workFolder(name string) (string, error) {
	contract, err := c.containerContract()
	if err != nil {
		return "", err
	}
	if contract == nil {
		return legacySharedWorkFolder(name)
	}
	if !exactRunnerName.MatchString(name) || contract.Policies[name] == "" {
		return "", fmt.Errorf("unregistered exact candidate runner name")
	}
	return "/srv/gha/" + name + "/work", nil
}

func epochEnvVar(letter string) string { return "FLEETY_LISTENER_EPOCH_" + strings.ToUpper(letter) }

func listenerEpoch() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// Only the VM-host broker can register /proc identities. A runner container
// cannot register itself or infer its host init PID from caller environment.
func (contract *ContainerContract) vmOperation(op, name, id, epoch string) error {
	args := []string{"-m", contract.Machine, "sudo", "python3", "/opt/runner-fleet/runner-container-budget.py", op,
		"--config", "/etc/gha-budget/host.json", "--runner", name, "--policy", contract.Policies[name],
		"--contract-sha256", contract.SharedContractSHA256}
	if op == "register" || op == "recover" {
		if !fullSHA256.MatchString(id) || op == "register" && epoch == "" {
			return fmt.Errorf("candidate listener identity unavailable")
		}
		args = append(args, "--container", id)
		if op == "register" {
			args = append(args, "--epoch", epoch)
		}
	}
	_, err := runTimed(queryTimeout, "", false, "orb", args...)
	if err != nil {
		return fmt.Errorf("candidate VM broker %s refused", op)
	}
	return nil
}

// guardContainerMode requires teardown under the original mode before switching.
// Include stopped containers: candidate recovery must never receive a legacy ID.
func (c *Config) guardContainerMode(candidate bool) error {
	out, err := runTimed(queryTimeout, "", false, "docker", "ps", "-a", "--filter", "name=github-runner-mbp-",
		"--format", `{{.Names}}|{{.Label "gha.generation"}}`)
	if err != nil {
		return fmt.Errorf("inspect listener contract modes: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, generation, ok := strings.Cut(line, "|")
		letter, ours := runnerLetter(name)
		if !ours {
			continue
		}
		if candidate && !containsStr(c.linuxLetters(), letter) {
			return fmt.Errorf("candidate listener %s is outside the exact selected pool; held for reconciliation", name)
		}
		if !ok || (generation != "") != candidate {
			return fmt.Errorf("container contract mode change refused for %s; restore the original CONTAINER_CONTRACT setting and tear down its listeners before switching", name)
		}
	}
	return nil
}

func (c *Config) generateCandidateCompose(contract *ContainerContract) (string, error) {
	var b strings.Builder
	b.WriteString("# Explicit opt-in candidate; VM-local binds. No automatic activation.\nservices:\n")
	for _, l := range c.linuxLetters() {
		name := c.runnerName("linux", l)
		root := "/srv/gha/" + name
		fmt.Fprintf(&b, `  github-runner-mbp-%s:
    image: %s
    container_name: github-runner-mbp-%s
    restart: "no"
    init: true
    security_opt:
      - no-new-privileges:true
    mem_limit: %s
    memswap_limit: %s
    cpus: %s
    working_dir: %s/app
    entrypoint: ["/usr/bin/python3", "/usr/local/libexec/gha-bootstrap.py"]
    environment:
      GHA_CONTAINER_CONTRACT: gha-container-v1
      GHA_CONTAINER_POLICY: %s
      GHA_IMAGE_DIGEST: %s
      RUNNER_NAME: %s
      RUNNER_TOOL_CACHE: %s/toolcache
      RUNNER_WORKDIR: %s/work
      ACTIONS_RUNNER_JITCONFIG: ${%s:-}
      RUNNER_ALLOW_RUNASROOT: "1"
    labels:
      gha.generation: %s
      gha.epoch: ${%s:-}
    volumes:
      - type: bind
        source: %s
        target: %s
        bind: {create_host_path: false}
      - type: bind
        source: /run/gha-budget
        target: /run/gha-budget
        read_only: true
        bind: {create_host_path: false}
      - type: bind
        source: /var/run/docker.sock
        target: /var/run/docker.sock
        bind: {create_host_path: false}
      - type: bind
        source: %s
        target: %s
        read_only: true
        bind: {create_host_path: false}
`, l, contract.Image, l, c.MemLimit, c.MemLimit, c.CPUS, root,
			candidatePolicyContainerPath, strings.Split(contract.Image, "@")[1], name, root, root, jitEnvVar(l),
			contract.Generations[name], epochEnvVar(l), root, root, contract.Policies[name], candidatePolicyContainerPath)
	}
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		return "", err
	}
	if err := writeFileAtomic(composePath(), []byte(b.String()), 0600); err != nil {
		return "", err
	}
	return composePath(), tightenConfigPerms()
}
