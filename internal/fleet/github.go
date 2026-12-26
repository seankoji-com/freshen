//go:build darwin || linux

package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/charmbracelet/log"
)

// githubAPIBase is a var so tests can point API calls at an httptest server.
var githubAPIBase = "https://api.github.com"

// apiError is a non-2xx GitHub API response. Callers that need to branch on
// the status (e.g. a 409 name conflict) unwrap it with errors.As.
type apiError struct {
	Method, URL string
	Status      int
	Body        string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("github %s %s -> %d: %s", e.Method, e.URL, e.Status, e.Body)
}

// ghReq is a GitHub API request authenticated with the resolved OAuth token.
func ghReq(method, url, token string) ([]byte, error) {
	return ghReqJSON(method, url, token, nil)
}

// ghReqJSON is ghReq with an optional JSON request body.
func ghReqJSON(method, url, token string, payload any) ([]byte, error) {
	var reqBody io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(opCtx, method, url, reqBody)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Only authenticate when we have a token: an empty "Bearer " header makes
	// GitHub return 401 where an anonymous request would succeed (e.g. the
	// public actions/runner releases endpoint).
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{Method: method, URL: url, Status: resp.StatusCode,
			Body: strings.TrimSpace(string(body))}
	}
	return body, nil
}

type ghRunner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

type busyRunnerError struct{ name string }

func (e *busyRunnerError) Error() string {
	return fmt.Sprintf("runner %s is busy running a job", e.name)
}

// runnersPerPage is the GitHub maximum for the list-runners endpoint.
const runnersPerPage = 100

// maxRunnerPages bounds pagination so a misbehaving API cannot loop forever.
const maxRunnerPages = 50

// orgRunners lists every org runner, following pagination: an org with more
// than one page of runners would otherwise hide lingering entries from cleanup.
func (c *Config) orgRunners(token string) ([]ghRunner, error) {
	type resp struct {
		TotalCount *int `json:"total_count"`
		Runners    []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
			Busy   *bool  `json:"busy"`
		} `json:"runners"`
	}
	var all []ghRunner
	var expected int
	seenIDs := make(map[int64]bool)
	seenNames := make(map[string]bool)
	for page := 1; page <= maxRunnerPages; page++ {
		url := fmt.Sprintf("%s/orgs/%s/actions/runners?per_page=%d&page=%d",
			githubAPIBase, c.Org, runnersPerPage, page)
		body, err := ghReq(http.MethodGet, url, token)
		if err != nil {
			return nil, err
		}
		var r resp
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		if r.Runners == nil {
			return nil, errors.New("org runner inventory has no runner list; refusing incomplete inventory")
		}
		if r.TotalCount == nil || *r.TotalCount < 0 {
			return nil, errors.New("org runner inventory has unknown total count; refusing incomplete inventory")
		}
		if page == 1 {
			expected = *r.TotalCount
		} else if *r.TotalCount != expected {
			return nil, errors.New("org runner inventory count changed between pages; refusing incomplete inventory")
		}
		for _, runner := range r.Runners {
			if runner.ID <= 0 || strings.TrimSpace(runner.Name) == "" || runner.Name != strings.TrimSpace(runner.Name) || seenIDs[runner.ID] || seenNames[runner.Name] {
				return nil, errors.New("org runner inventory has missing or duplicate identity; refusing incomplete inventory")
			}
			if runner.Busy == nil {
				return nil, fmt.Errorf("org runner %q has unknown busy state; refusing incomplete inventory", runner.Name)
			}
			seenIDs[runner.ID] = true
			seenNames[runner.Name] = true
			all = append(all, ghRunner{ID: runner.ID, Name: runner.Name, Status: runner.Status, Busy: *runner.Busy})
		}
		if len(all) > expected || (len(r.Runners) < runnersPerPage && len(all) != expected) {
			return nil, errors.New("org runner inventory count does not match returned runners; refusing incomplete inventory")
		}
		if len(all) == expected {
			return all, nil
		}
	}
	return nil, fmt.Errorf("org runner list exceeded the %d-page limit; refusing incomplete inventory", maxRunnerPages)
}

// orphanRunners returns this pool's offline, idle org runners whose name is
// a pool prefix plus a suffix that is not a plain lowercase word — e.g.
// mbp-linux-alpha-2 or mac-01 left behind by an old provisioner or a random
// suffix. Fleety only ever names runners <prefix>-<greek letter>, so such an
// entry is never one of ours that is still live. Online or busy runners are
// never returned.
func (c *Config) orphanRunners(mode string, runners []ghRunner) []ghRunner {
	var out []ghRunner
	for _, r := range runners {
		suffix, ok := strings.CutPrefix(r.Name, c.registeredPrefix(mode)+"-")
		if !ok {
			suffix, ok = strings.CutPrefix(r.Name, c.serverPrefix(mode)+"-")
			// The Linux slot prefix "mbp-" also starts every current name of
			// both pools; none of those is an orphan of the old scheme.
			ok = ok && !strings.HasPrefix(suffix, "linux-") && !strings.HasPrefix(suffix, "macos-")
		}
		if !ok || suffix == "" || r.Busy || r.Status != "offline" {
			continue
		}
		if strings.IndexFunc(suffix, func(ch rune) bool { return ch < 'a' || ch > 'z' }) >= 0 {
			out = append(out, r)
		}
	}
	return out
}

// removeOrgEntries deletes the org-runner entries left behind for the given
// letters, plus any orphaned entries in the pool (see orphanRunners). Busy
// runners are skipped so cleanup never cancels a running job.
func (c *Config) removeOrgEntries(mode string, letters []string, token string) error {
	runners, err := c.orgRunners(token)
	if err != nil {
		return err
	}
	byName := map[string]ghRunner{}
	for _, r := range runners {
		byName[r.Name] = r
	}
	var targets []ghRunner
	for _, letter := range letters {
		for _, name := range c.registeredNames(mode, letter) {
			if r, ok := byName[name]; ok {
				targets = append(targets, r)
			}
		}
	}
	targets = append(targets, c.orphanRunners(mode, runners)...)
	var lastErr error
	for _, r := range targets {
		if r.Busy {
			log.Warn("org runner is busy; leaving it registered", "name", r.Name, "id", r.ID)
			continue
		}
		infoLine(fmt.Sprintf("removing lingering org runner %s (id=%d)", r.Name, r.ID))
		if err := c.deleteOrgRunner(token, r.ID, r.Name); err != nil {
			log.Error("delete failed", "name", r.Name, "error", err)
			lastErr = err
		}
	}
	return lastErr
}

// removeExactOrgEntries removes only the named, offline and idle runners. It is
// used for rollback of one JIT attempt, where pool-wide orphan cleanup would
// reach runners this attempt did not create.
func (c *Config) removeExactOrgEntries(token string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			return errors.New("cannot remove org runners with an empty name")
		}
		wanted[name] = struct{}{}
	}
	runners, listErr := c.orgRunners(token)
	if listErr != nil {
		return fmt.Errorf("list org runners for rollback: %w", listErr)
	}
	var targets []ghRunner
	for _, r := range runners {
		if _, ok := wanted[r.Name]; !ok {
			continue
		}
		if r.ID <= 0 || r.Busy || r.Status != "offline" {
			return fmt.Errorf("org runner %s is not proven offline and idle; leaving rollback entries untouched", r.Name)
		}
		targets = append(targets, r)
	}
	for _, r := range targets {
		if err := c.deleteOrgRunner(token, r.ID, r.Name); err != nil {
			return fmt.Errorf("remove rollback org runner %s: %w", r.Name, err)
		}
	}
	remaining, listErr := c.orgRunners(token)
	if listErr != nil {
		return fmt.Errorf("verify rollback org runner removal: %w", listErr)
	}
	for _, r := range remaining {
		if _, ok := wanted[r.Name]; ok {
			return fmt.Errorf("rollback org runner %s remains registered after deletion", r.Name)
		}
	}
	return nil
}

// deleteOrgRunner removes a lingering org-level runner entry by id.
func (c *Config) deleteOrgRunner(token string, id int64, names ...string) (err error) {
	finish, err := c.beginAudit("delete-org-runner", names)
	if err != nil {
		return err
	}
	defer finish(&err)
	url := fmt.Sprintf("%s/orgs/%s/actions/runners/%d", githubAPIBase, c.Org, id)
	_, err = ghReq(http.MethodDelete, url, token)
	return err
}

// hintOrgAccess decorates a GitHub error with the org's OAuth App Policy URL
// when the org has oauth app access restrictions enabled: an unapproved app
// gets a 403 whose message names the restriction but not where to fix it.
func hintOrgAccess(org string, err error) error {
	if err != nil && strings.Contains(err.Error(), "OAuth App access restrictions") {
		return fmt.Errorf("%w — an org owner must approve this OAuth app: https://github.com/organizations/%s/settings/oauth_application_policy", err, org)
	}
	return err
}

// mintRegistrationToken returns a fresh registration token.
func (c *Config) mintRegistrationToken(token string) (string, error) {
	url := fmt.Sprintf("%s/orgs/%s/actions/runners/registration-token", githubAPIBase, c.Org)
	body, err := ghReq(http.MethodPost, url, token)
	if err != nil {
		return "", err
	}
	var r struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if r.Token == "" {
		return "", fmt.Errorf("empty registration token from GitHub")
	}
	return r.Token, nil
}

// mintRemoveToken returns a fresh remove token.
func (c *Config) mintRemoveToken(token string) (string, error) {
	url := fmt.Sprintf("%s/orgs/%s/actions/runners/remove-token", githubAPIBase, c.Org)
	body, err := ghReq(http.MethodPost, url, token)
	if err != nil {
		return "", err
	}
	var r struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if r.Token == "" {
		return "", fmt.Errorf("empty remove token from GitHub")
	}
	return r.Token, nil
}

// defaultRunnerGroupID is the org's built-in "Default" runner group.
const defaultRunnerGroupID = 1

// generateJITConfig registers a single-use (just-in-time) org runner for the
// Linux slot letter and returns its encoded config. The container runs exactly one job with
// it and exits; no reusable GitHub credential ever enters the container. A 409
// means an entry with that name is still registered (an idle container that was
// killed, or GitHub not yet reaping a finished ephemeral runner): that entry is
// deleted when idle and the request retried once. A busy entry is left alone.
// An entry under the slot's old name raises no 409, so it is checked first:
// busy refuses the registration (and with it any container recreation), idle
// is deleted.
func (c *Config) generateJITConfig(token, letter string, labels []string) (string, error) {
	return c.generateJITConfigBeforeDelete(token, letter, labels, nil)
}

// beforeDelete quiesces a candidate before its existing registration is lost.
func (c *Config) generateJITConfigBeforeDelete(token, letter string, labels []string, beforeDelete func() error) (string, error) {
	slot, name := c.slotName("linux", letter), c.runnerName("linux", letter)
	workFolder, err := c.workFolder(slot)
	if err != nil {
		return "", err
	}
	if err := c.deleteIdleRunnerNamed(token, slot, beforeDelete); err != nil {
		return "", fmt.Errorf("clearing the old-name entry: %w", err)
	}
	url := fmt.Sprintf("%s/orgs/%s/actions/runners/generate-jitconfig", githubAPIBase, c.Org)
	payload := map[string]any{
		"name":            name,
		"runner_group_id": defaultRunnerGroupID,
		"labels":          labels,
		"work_folder":     workFolder,
	}
	body, err := ghReqJSON(http.MethodPost, url, token, payload)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict {
		if derr := c.deleteIdleRunnerNamed(token, name, beforeDelete); derr != nil {
			return "", fmt.Errorf("%w (and clearing the existing entry failed: %w)", err, derr)
		}
		body, err = ghReqJSON(http.MethodPost, url, token, payload)
	}
	if err != nil {
		return "", err
	}
	var r struct {
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if r.EncodedJITConfig == "" {
		return "", fmt.Errorf("empty JIT config from GitHub for %s", name)
	}
	return r.EncodedJITConfig, nil
}

// deleteIdleRunnerNamed removes the org runner entry called name unless it is
// busy. A missing entry is not an error.
func (c *Config) deleteIdleRunnerNamed(token, name string, beforeDelete func() error) error {
	runners, err := c.orgRunners(token)
	if err != nil {
		return err
	}
	for _, r := range runners {
		if r.Name != name {
			continue
		}
		if r.Busy {
			return &busyRunnerError{name: name}
		}
		if beforeDelete != nil {
			if err := beforeDelete(); err != nil {
				return err
			}
		}
		return c.deleteOrgRunner(token, r.ID, r.Name)
	}
	return nil
}
