//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var errImageUpdatePaused = errors.New("runner replenishment is paused by the image updater")

// Keep this name pattern aligned with the homelab image updater that creates
// quarantine groups for Fleety's configured organization.
var quarantineGroupName = regexp.MustCompile(`^runner-image-mac-[a-f0-9]{12}$`)

func imageProtocolPath() string { return filepath.Join(configDir(), "supervisor-image-protocol.json") }

type imageProtocol struct {
	PID     int    `json:"pid"`
	Started string `json:"started"`
}

func publishImageProtocol() error {
	started, err := runTimed(queryTimeout, "", false, "ps", "-p", strconv.Itoa(os.Getpid()), "-o", "lstart=")
	if err != nil {
		return err
	}
	body, err := json.Marshal(imageProtocol{PID: os.Getpid(), Started: strings.TrimSpace(string(started))})
	if err != nil {
		return err
	}
	return writeFileAtomic(imageProtocolPath(), body, 0600)
}

// A new binary alone is insufficient: a supervisor started by an old binary
// can still be alive. Prove that the lock holder published the pause protocol.
func cmdFleetProtocol() error {
	unlock, err := lockFile(supervisorLockPath(), false)
	if err == nil {
		unlock()
		fmt.Println("1")
		return nil
	}
	if !errors.Is(err, errLocked) {
		return err
	}
	body, err := os.ReadFile(imageProtocolPath())
	if err != nil {
		return errors.New("restart the Freshen fleet supervisor after rebuilding it")
	}
	var proof imageProtocol
	if json.Unmarshal(body, &proof) != nil || proof.PID <= 0 || proof.Started == "" {
		return errors.New("invalid supervisor image protocol receipt")
	}
	started, err := runTimed(queryTimeout, "", false, "ps", "-p", strconv.Itoa(proof.PID), "-o", "lstart=")
	if err != nil {
		return fmt.Errorf("cannot verify supervisor image protocol receipt: %w", err)
	}
	if strings.TrimSpace(string(started)) != proof.Started {
		return errors.New("supervisor image protocol receipt is stale")
	}
	fmt.Println("1")
	return nil
}

// Called under fleet.lock, also held by the host image updater when placing
// or removing this marker. Native macOS lifecycle remains independent.
func checkImageUpdatePause() error {
	_, err := os.Lstat(filepath.Join(configDir(), "image-update-paused"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect image update pause: %w", err)
	}
	return errImageUpdatePaused
}

// cmdFleetAPI lets the host updater use this host's existing expiring OAuth
// session for runner/group operations. It cannot access repositories, secrets,
// arbitrary API hosts, another org, or unrelated organization APIs.
func cmdFleetAPI(c *Config, args []string) error {
	if len(args) < 2 || len(args) > 3 || c.Org == "" {
		return errors.New("fleet-api requires METHOD orgs/<configured-org>/actions/<runner-path> [JSON]")
	}
	method, path := args[0], args[1]
	prefix := "orgs/" + c.Org + "/actions/"
	if !strings.HasPrefix(path, prefix) {
		return errors.New("fleet-api path is outside the configured organization")
	}
	suffix := strings.TrimPrefix(path, prefix)
	allowed := map[string]*regexp.Regexp{
		"GET":    regexp.MustCompile(`^(?:runners|runner-groups|runner-groups/[0-9]+/runners)(?:\?per_page=100&page=[1-9][0-9]*)?$`),
		"POST":   regexp.MustCompile(`^runner-groups$`),
		"PUT":    regexp.MustCompile(`^runner-groups/[0-9]+/runners/[0-9]+$`),
		"DELETE": regexp.MustCompile(`^(?:runner-groups/[0-9]+|runners/[0-9]+)$`),
	}
	pattern, ok := allowed[method]
	if !ok || !pattern.MatchString(suffix) {
		return errors.New("fleet-api method/path is not a runner update operation")
	}
	var payload any
	if len(args) == 3 {
		if method != "POST" {
			return errors.New("fleet-api payload is only permitted for quarantine group creation")
		}
		var group struct {
			Name         string  `json:"name"`
			Visibility   string  `json:"visibility"`
			Repositories []int64 `json:"selected_repository_ids"`
			Public       bool    `json:"allows_public_repositories"`
		}
		if err := json.Unmarshal([]byte(args[2]), &group); err != nil {
			return errors.New("invalid quarantine group payload")
		}
		if !quarantineGroupName.MatchString(group.Name) ||
			group.Visibility != "selected" || len(group.Repositories) != 0 || group.Public {
			return errors.New("fleet-api can create only an empty private quarantine group")
		}
		payload = group
	} else if method == "POST" {
		return errors.New("quarantine group creation requires JSON")
	}
	token, tokenErr := c.resolveTokenForRefresh()
	if tokenErr != nil {
		return tokenErr
	}
	if method == http.MethodDelete && strings.HasPrefix(suffix, "runners/") {
		id, err := strconv.ParseInt(strings.TrimPrefix(suffix, "runners/"), 10, 64)
		if err != nil {
			return err
		}
		runners, err := c.orgRunners(token)
		if err != nil {
			return err
		}
		var names []string
		for _, r := range runners {
			if r.ID == id {
				names = append(names, r.Name)
			}
		}
		if err := c.deleteOrgRunner(token, id, names...); err != nil {
			return err
		}
		fmt.Println("null")
		return nil
	}
	body, tokenErr := ghReqJSON(method, githubAPIBase+"/"+path, token, payload)
	if tokenErr != nil {
		return tokenErr
	}
	if len(body) == 0 {
		fmt.Println("null")
	} else {
		fmt.Println(string(body))
	}
	return nil
}
