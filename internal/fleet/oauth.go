//go:build darwin || linux

package fleet

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/log"
)

// GitHub OAuth is the only auth path: device flow on first use, tokens cached
// in oauth.json (mode 0600) next to fleet.conf. The access token is short-lived
// (~8h); the refresh token rotates on every refresh and lasts ~6 months, after
// which the user re-runs the device flow. Neither token ever appears in
// fleet.conf.

// GitHub only issues a refresh token when the OAuth app uses expiring tokens
// or the sign-in opts in at runtime via the offline_access scope. Requesting
// "refresh_token" as a scope is rejected outright (invalid_scope), so
// offline_access is how a CLI gets ~8h access tokens plus rotating ~6mo
// refresh tokens from the device flow.
const oauthScope = "admin:org offline_access"

// tokenRefreshWindow is how far ahead of expiry resolveToken proactively
// refreshes. The token never leaves the host (containers get single-use JIT
// configs), but refreshing an hour early means a run that mints several JIT
// configs never holds a token that lapses mid-way. One hour is comfortably
// inside the ~8h access-token lifetime.
const tokenRefreshWindow = time.Hour

// The two endpoints are vars so tests can point them at an httptest server.
var (
	deviceCodeURL = "https://github.com/login/device/code"
	tokenURL      = "https://github.com/login/oauth/access_token"
)

// oauthToken is the persisted device-flow session.
type oauthToken struct {
	AccessToken      string    `json:"access_token"`
	RefreshToken     string    `json:"refresh_token"`
	ExpiresAt        time.Time `json:"expires_at"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
	Scope            string    `json:"scope"`
}

func oauthPath() string {
	return filepath.Join(configDir(), "oauth.json")
}

// saveOAuth writes the session atomically: a temp file in the same directory
// (mode 0600 from creation) is synced and renamed over path, so a concurrent
// reader never sees a truncated file and a crash never loses the only copy of
// the single-use refresh token.
func saveOAuth(path string, t *oauthToken) error {
	data, marshalErr := json.MarshalIndent(t, "", "  ")
	if marshalErr != nil {
		return marshalErr
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, marshalErr := os.CreateTemp(dir, ".oauth-*.json")
	if marshalErr != nil {
		return marshalErr
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // no-op once renamed
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// oauthLockPath guards the load → refresh → save cycle. GitHub refresh tokens
// are single-use, so two processes (the scheduled `freshen fleet refresh` and an
// interactive run) refreshing the same session at once would leave one of them
// holding a revoked token and could persist it over the live one.
func oauthLockPath() string {
	return oauthPath() + ".lock"
}

// saveOAuthLocked persists a session under the OAuth lock.
func saveOAuthLocked(t *oauthToken) error {
	unlock, err := lockFile(oauthLockPath(), true)
	if err != nil {
		return err
	}
	defer unlock()
	return saveOAuth(oauthPath(), t)
}

func loadOAuth(path string) (*oauthToken, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var t oauthToken
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &t, nil
}

// expired reports whether the access token needs refresh (30s slack so we
// never hand a dying token to a long-running reconcile).
func (t *oauthToken) expired(now time.Time) bool {
	return t.expiring(now, 30*time.Second)
}

// expiring reports whether the access token lapses within window — the slack a
// caller needs to act before the token dies.
func (t *oauthToken) expiring(now time.Time, window time.Duration) bool {
	return t.ExpiresAt.Before(now.Add(window))
}

func (t *oauthToken) refreshExpired(now time.Time) bool {
	return t.RefreshExpiresAt.Before(now.Add(24 * time.Hour))
}

// oauthAction decides what to do with a cached session at time `now`, using the
// 30s slack appropriate to a single long-running call.
func oauthAction(tok *oauthToken, now time.Time) string {
	return oauthActionWithin(tok, now, 30*time.Second)
}

// oauthActionWithin is oauthAction with a caller-chosen refresh window: a process
// that must keep a baked container token alive passes a wider window so it
// refreshes before the token lapses rather than after.
func oauthActionWithin(tok *oauthToken, now time.Time, window time.Duration) string {
	switch {
	case tok == nil || tok.AccessToken == "":
		return "flow"
	case !tok.expiring(now, window):
		return "use"
	case tok.RefreshToken != "" && !tok.refreshExpired(now):
		return "refresh"
	default:
		return "flow"
	}
}

type tokenResp struct {
	AccessToken           string `json:"access_token"`
	ExpiresIn             int    `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn int    `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
	TokenType             string `json:"token_type"`
	Error                 string `json:"error"`
	ErrorDescription      string `json:"error_description"`
}

func (r tokenResp) token() *oauthToken {
	now := time.Now()
	return &oauthToken{
		AccessToken:      r.AccessToken,
		RefreshToken:     r.RefreshToken,
		ExpiresAt:        now.Add(time.Duration(r.ExpiresIn) * time.Second),
		RefreshExpiresAt: now.Add(time.Duration(r.RefreshTokenExpiresIn) * time.Second),
		Scope:            r.Scope,
	}
}

// oauthPost posts a form to a GitHub OAuth endpoint and decodes the JSON reply.
// Every request/response is logged at debug level (secrets redacted), so
// `freshen fleet login --verbose` shows exactly what GitHub said instead of leaving
// failures to guesswork.
func oauthPost(endpoint string, form url.Values, out any) error {
	log.Debug("oauth request", "endpoint", endpoint, "form", redactSecrets(form))
	req, err := http.NewRequestWithContext(opCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	log.Debug("oauth response", "endpoint", endpoint, "status", resp.Status,
		"body", redactTokenFields(string(body)))
	return json.Unmarshal(body, out)
}

// redactSecrets blanks credential fields in a form before it hits the log.
func redactSecrets(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		switch k {
		case "access_token", "refresh_token", "client_secret":
			out[k] = []string{"[redacted]"}
		default:
			out[k] = vs
		}
	}
	return out
}

// redactTokenFields blanks access/refresh token values inside a JSON body.
func redactTokenFields(body string) string {
	re := regexp.MustCompile(`("(?:access_token|refresh_token)"\s*:\s*")[^"]*(")`)
	return re.ReplaceAllString(body, `${1}[redacted]${2}`)
}

type deviceCodeResp struct {
	DeviceCode       string `json:"device_code"`
	UserCode         string `json:"user_code"`
	VerificationURI  string `json:"verification_uri"`
	ExpiresIn        int    `json:"expires_in"`
	Interval         int    `json:"interval"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// runDeviceFlow drives GitHub's OAuth device flow: prints the verification URL
// and one-time code, polls until the user approves in a browser, then returns
// the session (which includes a refresh token because oauthScope asks for it).
func runDeviceFlow(clientID string) (*oauthToken, error) {
	var dc deviceCodeResp
	if err := oauthPost(deviceCodeURL, url.Values{
		"client_id": {clientID},
		"scope":     {oauthScope},
	}, &dc); err != nil {
		return nil, fmt.Errorf("request device code: %w", err)
	}
	// A failure here comes back as an error object (or an empty body), not an
	// HTTP status: e.g. device_flow_disabled (not enabled on the app) or
	// incorrect_client_credentials (wrong client id).
	if dc.Error != "" {
		return nil, fmt.Errorf("device flow request rejected: %s: %s — check GITHUB_CLIENT_ID and that 'Enable Device Flow' is on for the OAuth app (github.com/settings/developers)",
			dc.Error, dc.ErrorDescription)
	}
	if dc.DeviceCode == "" || dc.UserCode == "" {
		return nil, fmt.Errorf("device flow returned an empty response — check GITHUB_CLIENT_ID and that 'Enable Device Flow' is enabled for the OAuth app")
	}
	uri := dc.VerificationURI
	if uri == "" {
		uri = "https://github.com/login/device"
	}

	sectionHeader(glyphGitHub, "GitHub Authorization Required")
	infoLine(glyphLink + " open in browser: " + uri)
	codeBox(dc.UserCode)
	if dc.Interval <= 0 {
		dc.Interval = 5
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)

	interval := dc.Interval
	for {
		var tr tokenResp
		err := oauthPost(tokenURL, url.Values{
			"client_id":   {clientID},
			"device_code": {dc.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &tr)
		if err != nil {
			return nil, err
		}
		if tr.AccessToken != "" {
			return tr.token(), nil
		}
		switch tr.Error {
		case "authorization_pending":
			// user hasn't approved yet — keep polling
		case "slow_down":
			interval += 5
		case "expired_token":
			return nil, fmt.Errorf("device code expired — run 'freshen fleet login' again")
		case "access_denied":
			return nil, fmt.Errorf("authorization was denied in the browser")
		default:
			return nil, fmt.Errorf("oauth error: %s: %s", tr.Error, tr.ErrorDescription)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for browser authorization")
		}
		time.Sleep(time.Duration(interval) * time.Second)
	}
}

// refresh exchanges a refresh token for a fresh access token and a rotated
// refresh token. GitHub refresh tokens are single-use, so the caller must
// persist the result immediately.
func (t *oauthToken) refresh(clientID string) (*oauthToken, error) {
	var tr tokenResp
	if err := oauthPost(tokenURL, url.Values{
		"client_id":     {clientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {t.RefreshToken},
	}, &tr); err != nil {
		return nil, err
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("token refresh failed: %s: %s", tr.Error, tr.ErrorDescription)
	}
	return tr.token(), nil
}

// resolveToken returns a valid GitHub access token: the memoized one, else the
// cached session (refreshing or re-running the device flow as needed). This is
// the only auth path — no PATs, no 1Password, no env-var tokens.
func (c *Config) resolveToken() (string, error) {
	return c.resolveTokenMode(tokenRefreshWindow, true)
}

// resolveTokenForRefresh is resolveToken without the device-flow fallback: a
// scheduled `freshen fleet refresh` has no browser, so a session that needs a fresh
// sign-in must fail fast rather than block polling for 15 minutes. Refreshable
// sessions (the overwhelmingly common case) are unaffected.
func (c *Config) resolveTokenForRefresh() (string, error) {
	return c.resolveTokenMode(tokenRefreshWindow, false)
}

func (c *Config) resolveTokenMode(window time.Duration, allowFlow bool) (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	if c.ClientID == "" {
		return "", fmt.Errorf("no GitHub session and GITHUB_CLIENT_ID is not set — create an OAuth app at https://github.com/settings/developers, then: freshen fleet config set GITHUB_CLIENT_ID=<client-id>")
	}

	tok, needFlow, err := c.loadOrRefreshLocked(window)
	if err != nil {
		return "", err
	}
	if needFlow {
		if !allowFlow {
			return "", fmt.Errorf("no usable GitHub session — run 'freshen fleet login' interactively (the scheduled refresh will not start a device flow)")
		}
		// The device flow can poll for minutes, so it runs outside the lock;
		// only its save is serialised.
		infoLine("no valid GitHub session — starting device flow")
		tok, err = runDeviceFlow(c.ClientID)
		if err != nil {
			return "", err
		}
		if tok == nil || tok.AccessToken == "" {
			return "", fmt.Errorf("no GitHub access token available")
		}
		if err := saveOAuthLocked(tok); err != nil {
			return "", err
		}
	}
	c.token = tok.AccessToken
	return c.token, nil
}

// loadOrRefreshLocked loads the cached session and refreshes it if needed,
// holding the OAuth lock across load → refresh → save so a concurrent process
// re-reads the rotated session instead of spending the same refresh token.
// needFlow is true when only a new device flow can help.
func (c *Config) loadOrRefreshLocked(window time.Duration) (tok *oauthToken, needFlow bool, err error) {
	unlock, err := lockFile(oauthLockPath(), true)
	if err != nil {
		return nil, false, err
	}
	defer unlock()

	tok, err = loadOAuth(oauthPath())
	if err != nil {
		return nil, false, err
	}
	switch oauthActionWithin(tok, time.Now(), window) {
	case "use":
		return tok, false, nil
	case "refresh":
		infoLine("refreshing GitHub OAuth token")
		tok, err = tok.refresh(c.ClientID)
		if err != nil {
			return nil, false, err
		}
		if tok == nil || tok.AccessToken == "" {
			return nil, false, fmt.Errorf("no GitHub access token available")
		}
		// Persist immediately: the old refresh token is now spent.
		if err := saveOAuth(oauthPath(), tok); err != nil {
			return nil, false, err
		}
		return tok, false, nil
	default:
		return nil, true, nil
	}
}
