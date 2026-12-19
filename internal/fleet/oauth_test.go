//go:build darwin || linux

package fleet

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- pure logic -------------------------------------------------------------

// A token that is still valid but inside the proactive window must refresh on
// the reconcile/refresh path, while a one-shot 30s-slack check still says "use".
// This keeps a multi-runner reconcile from holding a token that lapses mid-run.
func TestProactiveRefreshWindow(t *testing.T) {
	now := time.Now()
	tok := &oauthToken{
		AccessToken:      "a",
		RefreshToken:     "r",
		ExpiresAt:        now.Add(45 * time.Minute),
		RefreshExpiresAt: now.Add(30 * 24 * time.Hour),
	}
	if got := oauthAction(tok, now); got != "use" {
		t.Errorf("oauthAction (30s slack) = %q, want use", got)
	}
	if got := oauthActionWithin(tok, now, tokenRefreshWindow); got != "refresh" {
		t.Errorf("oauthActionWithin(%s) = %q, want refresh", tokenRefreshWindow, got)
	}
	// Outside the window it stays a no-op.
	tok.ExpiresAt = now.Add(tokenRefreshWindow + time.Minute)
	if got := oauthActionWithin(tok, now, tokenRefreshWindow); got != "use" {
		t.Errorf("token outside the %s window = %q, want use", tokenRefreshWindow, got)
	}
}

func TestOAuthAction(t *testing.T) {
	now := time.Now()
	fresh := &oauthToken{
		AccessToken:      "a",
		RefreshToken:     "r",
		ExpiresAt:        now.Add(time.Hour),
		RefreshExpiresAt: now.Add(30 * 24 * time.Hour),
	}
	expired := *fresh
	expired.ExpiresAt = now.Add(-time.Minute)

	expiredRefresh := *fresh
	expiredRefresh.ExpiresAt = now.Add(-time.Minute)
	expiredRefresh.RefreshExpiresAt = now.Add(-time.Hour)

	cases := []struct {
		name string
		tok  *oauthToken
		want string
	}{
		{"nil session -> flow", nil, "flow"},
		{"empty access -> flow", &oauthToken{RefreshToken: "r"}, "flow"},
		{"fresh -> use", fresh, "use"},
		{"expired access, fresh refresh -> refresh", &expired, "refresh"},
		{"expired everything -> flow", &expiredRefresh, "flow"},
	}
	for _, tc := range cases {
		if got := oauthAction(tc.tok, now); got != tc.want {
			t.Errorf("%s: oauthAction = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The expiry checks keep slack (30s / 24h) so a dying token is never handed to
// a long-running reconcile. Verify both sides of each boundary.
func TestExpirySlack(t *testing.T) {
	now := time.Now()
	tok := &oauthToken{
		AccessToken:      "a",
		ExpiresAt:        now.Add(29 * time.Second),
		RefreshExpiresAt: now.Add(23*time.Hour + 59*time.Minute),
	}
	if !tok.expired(now) {
		t.Error("access token expiring within the 30s slack must count as expired")
	}
	if !tok.refreshExpired(now) {
		t.Error("refresh token expiring within the 24h slack must count as expired")
	}
	tok.ExpiresAt = now.Add(31 * time.Second)
	tok.RefreshExpiresAt = now.Add(24*time.Hour + time.Minute)
	if tok.expired(now) {
		t.Error("access token more than 30s out must not be expired")
	}
	if tok.refreshExpired(now) {
		t.Error("refresh token more than 24h out must not be expired")
	}
}

func TestTokenRespToToken(t *testing.T) {
	tr := tokenResp{
		AccessToken:           "gho_a",
		ExpiresIn:             100,
		RefreshToken:          "ghr_r",
		RefreshTokenExpiresIn: 10000,
		Scope:                 "admin:org",
	}
	tok := tr.token()
	if tok.AccessToken != "gho_a" || tok.RefreshToken != "ghr_r" || tok.Scope != tr.Scope {
		t.Errorf("field mapping wrong: %+v", tok)
	}
	if !tok.ExpiresAt.After(time.Now().Add(90 * time.Second)) {
		t.Errorf("ExpiresAt not derived from expires_in: %v", tok.ExpiresAt)
	}
	if !tok.RefreshExpiresAt.After(time.Now().Add(9900 * time.Second)) {
		t.Errorf("RefreshExpiresAt not derived: %v", tok.RefreshExpiresAt)
	}
}

// --- persistence ------------------------------------------------------------

func TestOAuthRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth.json")
	tok := &oauthToken{
		AccessToken:      "gho_access",
		RefreshToken:     "ghr_refresh",
		ExpiresAt:        time.Now().Add(8 * time.Hour),
		RefreshExpiresAt: time.Now().Add(30 * 24 * time.Hour),
		Scope:            "admin:org",
	}
	if err := saveOAuth(path, tok); err != nil {
		t.Fatalf("saveOAuth: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("oauth.json permissions = %o, want 600", perm)
	}

	got, err := loadOAuth(path)
	if err != nil {
		t.Fatalf("loadOAuth: %v", err)
	}
	if got.AccessToken != tok.AccessToken || got.RefreshToken != tok.RefreshToken ||
		got.Scope != tok.Scope || !got.ExpiresAt.Equal(tok.ExpiresAt) {
		t.Errorf("round trip mismatch: got %+v, want %+v", got, tok)
	}
}

func TestLoadOAuthMissing(t *testing.T) {
	got, err := loadOAuth(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("loadOAuth missing: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil for missing file, got %+v", got)
	}
}

func TestLoadOAuthCorrupt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "oauth.json")
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOAuth(p); err == nil {
		t.Error("expected error for corrupt oauth.json")
	}
}

// --- redaction --------------------------------------------------------------

func TestRedactSecrets(t *testing.T) {
	form := url.Values{
		"client_id":     {"Iv1.abc"},
		"grant_type":    {"refresh_token"},
		"refresh_token": {"ghr_secret"},
		"access_token":  {"gho_secret"},
	}
	got := redactSecrets(form)
	for _, k := range []string{"refresh_token", "access_token"} {
		if got[k][0] != "[redacted]" {
			t.Errorf("%s not redacted: %q", k, got[k][0])
		}
	}
	if got["client_id"][0] != "Iv1.abc" {
		t.Errorf("client_id should pass through, got %q", got["client_id"][0])
	}
	if got["grant_type"][0] != "refresh_token" {
		t.Errorf("grant_type should pass through, got %q", got["grant_type"][0])
	}
}

func TestRedactTokenFields(t *testing.T) {
	body := `{"access_token":"gho_secret","token_type":"bearer","refresh_token":"ghr_secret","scope":"admin:org"}`
	got := redactTokenFields(body)
	if strings.Contains(got, "gho_secret") || strings.Contains(got, "ghr_secret") {
		t.Errorf("secrets leaked into log line: %s", got)
	}
	for _, want := range []string{"[redacted]", "token_type", "bearer", "scope", "admin:org"} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted body missing %q: %s", want, got)
		}
	}
}

// --- device flow & refresh against a fake GitHub ----------------------------

// oauthFake stands in for GitHub's OAuth endpoints. It serves the two paths the
// real ones live on and counts hits so tests can assert how often each endpoint
// was called (e.g. that a cached session makes zero network requests).
type oauthFake struct {
	srv                 *httptest.Server
	deviceHits, tokHits atomic.Int32
}

func newOAuthFake(t *testing.T, device, token http.HandlerFunc) *oauthFake {
	f := &oauthFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			f.deviceHits.Add(1)
			device(w, r)
		case "/login/oauth/access_token":
			f.tokHits.Add(1)
			token(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	oldD, oldT := deviceCodeURL, tokenURL
	deviceCodeURL = f.srv.URL + "/login/device/code"
	tokenURL = f.srv.URL + "/login/oauth/access_token"
	t.Cleanup(func() {
		f.srv.Close()
		deviceCodeURL, tokenURL = oldD, oldT
	})
	return f
}

const okDeviceResp = `{"device_code":"dc-123","user_code":"CODE-1234","verification_uri":"https://github.com/login/device","expires_in":600,"interval":1}`

// GitHub echoes the granted scopes without offline_access (it is not tracked as
// a normal scope), so realistic token responses carry just the real scopes.
const okTokenResp = `{"access_token":"gho_new","token_type":"bearer","expires_in":28800,"refresh_token":"ghr_new","refresh_token_expires_in":15897600,"scope":"admin:org"}`

// flowWithPending returns a token endpoint that answers authorization_pending
// once (forcing one poll cycle) before succeeding — the realistic happy path.
// The device handler asserts the request actually asked for offline_access,
// the exact scope GitHub requires for device-flow refresh tokens.
func flowWithPending(t *testing.T) (device, token http.HandlerFunc) {
	t.Helper()
	device = func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("device code request: parse form: %v", err)
		}
		if got := r.Form.Get("client_id"); got != "Iv1.test" {
			t.Errorf("device code request client_id = %q", got)
		}
		if got := r.Form.Get("scope"); got != oauthScope {
			t.Errorf("device code request scope = %q, want %q (refresh tokens need offline_access)", got, oauthScope)
		}
		fmt.Fprint(w, okDeviceResp)
	}
	var polls atomic.Int32
	token = func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) == 1 {
			fmt.Fprint(w, `{"error":"authorization_pending","error_description":"Waiting for the user to authorize"}`)
			return
		}
		fmt.Fprint(w, okTokenResp)
	}
	return device, token
}

func TestRunDeviceFlowSuccess(t *testing.T) {
	if oauthScope != "admin:org offline_access" {
		t.Fatalf("oauthScope = %q — GitHub rejects refresh_token as a scope; must use offline_access", oauthScope)
	}
	device, token := flowWithPending(t)
	f := newOAuthFake(t, device, token)

	tok, err := runDeviceFlow("Iv1.test")
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	if tok.AccessToken != "gho_new" || tok.RefreshToken != "ghr_new" {
		t.Errorf("session = %+v", tok)
	}
	if tok.Scope != "admin:org" {
		t.Errorf("scope = %q, want the granted scopes echoed back", tok.Scope)
	}
	if f.deviceHits.Load() != 1 || f.tokHits.Load() != 2 {
		t.Errorf("hits: device=%d token=%d, want 1 and 2", f.deviceHits.Load(), f.tokHits.Load())
	}
}

func TestRunDeviceFlowRejected(t *testing.T) {
	// GitHub refuses apps that haven't enabled Device Flow or have a bad
	// client id via an error object, not an HTTP status.
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"device_flow_disabled","error_description":"Device Flow is disabled for this OAuth application"}`)
		},
		func(w http.ResponseWriter, r *http.Request) {})

	_, err := runDeviceFlow("Iv1.test")
	if err == nil {
		t.Fatal("expected device_flow_disabled error")
	}
	for _, want := range []string{"device_flow_disabled", "Enable Device Flow"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if f.deviceHits.Load() != 1 || f.tokHits.Load() != 0 {
		t.Errorf("hits: device=%d token=%d, want 1 and 0", f.deviceHits.Load(), f.tokHits.Load())
	}
}

func TestRunDeviceFlowEmptyResponse(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) },
		func(w http.ResponseWriter, r *http.Request) {})
	_, err := runDeviceFlow("Iv1.test")
	if err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Errorf("err = %v, want empty-response error", err)
	}
	if f.deviceHits.Load() != 1 || f.tokHits.Load() != 0 {
		t.Errorf("hits: device=%d token=%d, want 1 and 0", f.deviceHits.Load(), f.tokHits.Load())
	}
}

func TestRunDeviceFlowAccessDenied(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, okDeviceResp) },
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"access_denied","error_description":"The user denied the request"}`)
		})
	_, err := runDeviceFlow("Iv1.test")
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("err = %v, want access-denied error", err)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("polling continued past access_denied: %d token hits", f.tokHits.Load())
	}
}

func TestRunDeviceFlowExpiredCode(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, okDeviceResp) },
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"expired_token","error_description":"The device code has expired"}`)
		})
	_, err := runDeviceFlow("Iv1.test")
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("err = %v, want expired-code error", err)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("polling continued past expired_token: %d token hits", f.tokHits.Load())
	}
}

func TestRunDeviceFlowUnknownOAuthError(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, okDeviceResp) },
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"something_strange","error_description":"who knows"}`)
		})
	_, err := runDeviceFlow("Iv1.test")
	if err == nil || !strings.Contains(err.Error(), "something_strange") {
		t.Errorf("err = %v, want the raw oauth error surfaced", err)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("polling continued past an unknown error: %d token hits", f.tokHits.Load())
	}
}

func TestRefreshSuccess(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) {
			// refresh must POST the old refresh token as a form field
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
				return
			}
			if got := r.Form.Get("grant_type"); got != "refresh_token" {
				t.Errorf("grant_type = %q", got)
			}
			if got := r.Form.Get("refresh_token"); got != "ghr_old" {
				t.Errorf("refresh_token = %q, want ghr_old", got)
			}
			fmt.Fprint(w, okTokenResp)
		})
	old := &oauthToken{AccessToken: "gho_old", RefreshToken: "ghr_old"}
	tok, err := old.refresh("Iv1.test")
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if tok.AccessToken != "gho_new" || tok.RefreshToken != "ghr_new" {
		t.Errorf("refreshed session = %+v", tok)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("token endpoint hit %d times, want 1", f.tokHits.Load())
	}
}

func TestRefreshFailure(t *testing.T) {
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"bad_refresh_token","error_description":"The refresh token is invalid"}`)
		})
	old := &oauthToken{AccessToken: "gho_old", RefreshToken: "ghr_bad"}
	_, err := old.refresh("Iv1.test")
	if err == nil || !strings.Contains(err.Error(), "bad_refresh_token") {
		t.Errorf("err = %v, want refresh failure surfaced", err)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("token endpoint hit %d times, want 1", f.tokHits.Load())
	}
}

// --- resolveToken (the single auth path) ------------------------------------

func freshSession(now time.Time) *oauthToken {
	return &oauthToken{
		AccessToken:      "gho_cached",
		RefreshToken:     "ghr_cached",
		ExpiresAt:        now.Add(2 * time.Hour),
		RefreshExpiresAt: now.Add(30 * 24 * time.Hour),
		Scope:            "admin:org",
	}
}

func TestResolveTokenNoClientID(t *testing.T) {
	useTempConfig(t)
	c := defaultConfig()
	_, err := c.resolveToken()
	if err == nil || !strings.Contains(err.Error(), "GITHUB_CLIENT_ID") {
		t.Fatalf("err = %v, want missing-client-id error", err)
	}
}

func TestResolveTokenUsesCachedSessionWithoutNetwork(t *testing.T) {
	useTempConfig(t)
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) {})

	if err := saveOAuth(oauthPath(), freshSession(time.Now())); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.ClientID = "Iv1.test"

	tok, err := c.resolveToken()
	if err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if tok != "gho_cached" {
		t.Errorf("token = %q, want cached access token", tok)
	}
	// A fresh cached session must never touch the network.
	if f.deviceHits.Load() != 0 || f.tokHits.Load() != 0 {
		t.Errorf("network was hit: device=%d token=%d", f.deviceHits.Load(), f.tokHits.Load())
	}
	// Memoized: a second call stays offline too.
	if _, err := c.resolveToken(); err != nil {
		t.Fatalf("second resolveToken: %v", err)
	}
}

func TestResolveTokenRefreshesExpiredAccess(t *testing.T) {
	useTempConfig(t)
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, okTokenResp) })

	expired := freshSession(time.Now())
	expired.AccessToken = "gho_expired"
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	if err := saveOAuth(oauthPath(), expired); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.ClientID = "Iv1.test"

	tok, err := c.resolveToken()
	if err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if tok != "gho_new" {
		t.Errorf("token = %q, want refreshed access token", tok)
	}
	if f.tokHits.Load() != 1 {
		t.Errorf("token endpoint hit %d times, want 1", f.tokHits.Load())
	}
	// The rotated session must be persisted (refresh tokens are single-use).
	got, err := loadOAuth(oauthPath())
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "gho_new" || got.RefreshToken != "ghr_new" {
		t.Errorf("persisted session not rotated: %+v", got)
	}
}

func TestResolveTokenRefreshFailureSurfaces(t *testing.T) {
	useTempConfig(t)
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"error":"bad_refresh_token","error_description":"nope"}`)
		})

	expired := freshSession(time.Now())
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	if err := saveOAuth(oauthPath(), expired); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.ClientID = "Iv1.test"

	if _, err := c.resolveToken(); err == nil ||
		!strings.Contains(err.Error(), "bad_refresh_token") {
		t.Errorf("err = %v, want refresh failure", err)
	}
	// Refresh failure must not silently fall through to the device flow.
	if f.deviceHits.Load() != 0 {
		t.Error("device flow was started after a refresh failure")
	}
}

func TestResolveTokenForRefreshDoesNotStartDeviceFlow(t *testing.T) {
	useTempConfig(t)
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {}, // device endpoint must stay untouched
		func(w http.ResponseWriter, r *http.Request) {})

	// No refresh token, dead access token: the only fallback would be the
	// device flow, which the unattended path must refuse rather than block on.
	if err := saveOAuth(oauthPath(), &oauthToken{
		AccessToken: "gho_dead",
		ExpiresAt:   time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	c := defaultConfig()
	c.ClientID = "Iv1.test"

	_, err := c.resolveTokenForRefresh()
	if err == nil || !strings.Contains(err.Error(), "freshen fleet login") {
		t.Fatalf("err = %v, want a fast-fail pointing at freshen fleet login", err)
	}
	if f.deviceHits.Load() != 0 || f.tokHits.Load() != 0 {
		t.Errorf("scheduled refresh hit the network: device=%d token=%d", f.deviceHits.Load(), f.tokHits.Load())
	}
}

func TestResolveTokenRunsDeviceFlowWhenNoSession(t *testing.T) {
	useTempConfig(t)
	device, token := flowWithPending(t)
	f := newOAuthFake(t, device, token)

	c := defaultConfig()
	c.ClientID = "Iv1.test"

	tok, err := c.resolveToken()
	if err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if tok != "gho_new" {
		t.Errorf("token = %q, want device-flow token", tok)
	}
	if f.deviceHits.Load() != 1 || f.tokHits.Load() != 2 {
		t.Errorf("hits: device=%d token=%d, want 1 and 2", f.deviceHits.Load(), f.tokHits.Load())
	}
	// Session persisted for the next process.
	got, err := loadOAuth(oauthPath())
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "gho_new" {
		t.Errorf("persisted access = %q", got.AccessToken)
	}

	// A fresh Config (new process) picks the session up from disk, offline.
	before := f.tokHits.Load()
	c2 := defaultConfig()
	c2.ClientID = "Iv1.test"
	if tok, err := c2.resolveToken(); err != nil || tok != "gho_new" {
		t.Errorf("reload from disk: tok=%q err=%v", tok, err)
	}
	if f.tokHits.Load() != before {
		t.Error("reloaded session hit the network")
	}
}

// --- atomic, locked persistence ---------------------------------------------

func TestSaveOAuthReplacesAtomicallyWithoutLeftovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	// A pre-existing, looser-permission file must end up 0600 too: the new file
	// is created 0600 and renamed over it.
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveOAuth(path, freshSession(time.Now())); err != nil {
		t.Fatalf("saveOAuth: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("permissions = %o, want 600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("temp files left behind: %v", names)
	}
	if got, err := loadOAuth(path); err != nil || got == nil || got.AccessToken == "" {
		t.Errorf("reload = %+v, %v", got, err)
	}
}

func TestSaveOAuthFailureKeepsExistingSession(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	orig := freshSession(time.Now())
	if err := saveOAuth(path, orig); err != nil {
		t.Fatal(err)
	}
	// A read-only directory makes the temp-file create fail; the live session
	// must survive untouched rather than being truncated.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := saveOAuth(path, &oauthToken{AccessToken: "gho_other"}); err == nil {
		t.Fatal("save into read-only dir succeeded")
	}
	got, err := loadOAuth(path)
	if err != nil || got.AccessToken != orig.AccessToken {
		t.Errorf("existing session damaged: %+v, %v", got, err)
	}
}

// Two processes (the scheduled refresh and an interactive run) resolving an
// expired session at once must spend the single-use refresh token only once:
// the loser of the lock re-reads the rotated session instead of refreshing.
func TestConcurrentResolveTokenRefreshesOnce(t *testing.T) {
	useTempConfig(t)
	var refreshes atomic.Int32
	f := newOAuthFake(t,
		func(w http.ResponseWriter, r *http.Request) {},
		func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			if r.Form.Get("refresh_token") != "ghr_cached" {
				// A second refresh with the already-rotated token is exactly
				// the race this lock prevents; GitHub would reject it.
				fmt.Fprint(w, `{"error":"bad_refresh_token","error_description":"already used"}`)
				return
			}
			refreshes.Add(1)
			time.Sleep(50 * time.Millisecond) // widen the race window
			fmt.Fprint(w, okTokenResp)
		})

	expired := freshSession(time.Now())
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	if err := saveOAuth(oauthPath(), expired); err != nil {
		t.Fatal(err)
	}

	const n = 4
	errs := make(chan error, n)
	toks := make(chan string, n)
	for i := 0; i < n; i++ {
		go func() {
			c := defaultConfig()
			c.ClientID = "Iv1.test"
			tok, err := c.resolveToken()
			errs <- err
			toks <- tok
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Errorf("resolveToken: %v", err)
		}
		if tok := <-toks; tok != "gho_new" {
			t.Errorf("token = %q, want gho_new", tok)
		}
	}
	if got := refreshes.Load(); got != 1 {
		t.Errorf("refresh token spent %d times, want 1 (token endpoint hits: %d)", got, f.tokHits.Load())
	}
}
