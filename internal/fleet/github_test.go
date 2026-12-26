//go:build darwin || linux

package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// setGitHubBase points githubAPIBase at an httptest server for the duration of
// a test. Tests using it must not run in parallel (package-level global).
func setGitHubBase(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = old })
}

func TestGhReqSuccess(t *testing.T) {
	var gotAuth, gotAccept, gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotVersion = r.Header.Get("X-GitHub-Api-Version")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	body, err := ghReq(http.MethodGet, srv.URL+"/things", "tok-123")
	if err != nil {
		t.Fatalf("ghReq: %v", err)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("body = %q", body)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want Bearer tok-123", gotAuth)
	}
	if gotAccept != "application/vnd.github+json" {
		t.Errorf("Accept = %q", gotAccept)
	}
	if gotVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", gotVersion)
	}
}

func TestGhReqAnonymousOmitsAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	// Empty token must mean "no auth", not "Bearer " — GitHub answers an empty
	// bearer with 401 Bad credentials where an anonymous request succeeds
	// (e.g. the public actions/runner releases endpoint).
	if _, err := ghReq(http.MethodGet, srv.URL+"/public", ""); err != nil {
		t.Fatalf("ghReq anonymous: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("Authorization = %q, want empty header for empty token", gotAuth)
	}
}

func TestGhReqErrorSurfacesStatusAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()

	_, err := ghReq(http.MethodGet, srv.URL+"/nope", "tok")
	if err == nil {
		t.Fatal("expected error for 404")
	}
	for _, want := range []string{"404", "Not Found"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestGhReqNetworkError(t *testing.T) {
	// Port 1 is closed everywhere; connection refused surfaces as a transport
	// error, not a GitHub-format one.
	_, err := ghReq(http.MethodGet, "http://127.0.0.1:1/x", "tok")
	if err == nil {
		t.Fatal("expected transport error")
	}
}

func TestOrgRunners(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orgs/seankoji-com/actions/runners" || r.URL.Query().Get("per_page") != "100" || r.URL.Query().Get("page") != "1" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"total_count":3,"runners":[{"id":1,"name":"mbp-alpha","busy":false},{"id":2,"name":"mac-beta","busy":false},{"id":3,"name":"unrelated","busy":false}]}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "seankoji-com"
	runners, err := c.orgRunners("tok")
	if err != nil {
		t.Fatalf("orgRunners: %v", err)
	}
	if len(runners) != 3 {
		t.Fatalf("got %d runners, want 3", len(runners))
	}
	if runners[0].Name != "mbp-alpha" || runners[0].ID != 1 {
		t.Errorf("runner[0] = %+v", runners[0])
	}
}

func TestMintRegistrationToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/orgs/acme/actions/runners/registration-token" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"token":"regtok-1","expires_at":"2025-01-01"}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	tok, err := c.mintRegistrationToken("tok")
	if err != nil {
		t.Fatalf("mintRegistrationToken: %v", err)
	}
	if tok != "regtok-1" {
		t.Errorf("token = %q", tok)
	}
}

func TestMintRegistrationTokenEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	if _, err := c.mintRegistrationToken("tok"); err == nil ||
		!strings.Contains(err.Error(), "empty registration token") {
		t.Errorf("err = %v, want empty-token error", err)
	}
}

func TestMintRemoveToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orgs/acme/actions/runners/remove-token" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"token":"rmtok-1"}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	tok, err := c.mintRemoveToken("tok")
	if err != nil {
		t.Fatalf("mintRemoveToken: %v", err)
	}
	if tok != "rmtok-1" {
		t.Errorf("token = %q", tok)
	}
}

func TestDeleteOrgRunner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s, want DELETE", r.Method)
		}
		if r.URL.Path != "/orgs/acme/actions/runners/42" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	if err := c.deleteOrgRunner("tok", 42); err != nil {
		t.Fatalf("deleteOrgRunner: %v", err)
	}
}

func TestRemoveExactOrgEntriesRefusesUncertainRunnerState(t *testing.T) {
	var deletes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/orgs/acme/actions/runners":
			fmt.Fprint(w, `{"total_count":2,"runners":[{"id":42,"name":"mbp-alpha","status":"online","busy":false},{"id":43,"name":"mbp-omega-2","status":"offline","busy":false}]}`)
		case r.Method == http.MethodDelete:
			deletes++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	setGitHubBase(t, srv)
	c := defaultConfig()
	c.Org = "acme"
	err := c.removeExactOrgEntries("tok", []string{"mbp-alpha"})
	if err == nil || !strings.Contains(err.Error(), "not proven offline and idle") {
		t.Fatalf("uncertain runner state error = %v", err)
	}
	if deletes != 0 {
		t.Fatalf("deleted %d runners despite uncertain state", deletes)
	}
}

func TestHintOrgAccess(t *testing.T) {
	restricted := fmt.Errorf("github POST ... -> 403: {\"message\":\"... the `seankoji-com` organization has enabled OAuth App access restrictions ...\"}")
	restrictedHint := hintOrgAccess("seankoji-com", restricted)
	if restrictedHint == nil || !strings.Contains(restrictedHint.Error(), "oauth_application_policy") {
		t.Errorf("restricted error missing policy hint: %v", restrictedHint)
	}

	other := fmt.Errorf("github GET ... -> 404: Not Found")
	if got := hintOrgAccess("seankoji-com", other); got != other {
		t.Errorf("unrelated error should pass through unchanged, got %v", got)
	}
	// Errors are wrapped (errors.Is still matches the original).
	if !errors.Is(restrictedHint, restricted) {
		t.Error("hint must wrap the original error")
	}
}

const fixtureSHA = "5a2cd92908a93d7276a194e1de6008099f3e7946f3f8e14aa7a1a7b4a31fdec2"

func TestLatestRunnerRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/actions/runner/releases/latest" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprintf(w, `{"tag_name":"v2.337.0","body":"- actions-runner-osx-arm64-2.337.0.tar.gz <!-- BEGIN SHA osx-arm64 -->%s<!-- END SHA osx-arm64 -->"}`, fixtureSHA)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	rel, err := latestRunnerRelease()
	if err != nil {
		t.Fatalf("latestRunnerRelease: %v", err)
	}
	if rel.Version != "2.337.0" {
		t.Errorf("version = %q, want 2.337.0 (v-prefix stripped)", rel.Version)
	}
	if sum, err := rel.sha256For("osx-arm64"); err != nil || sum != fixtureSHA {
		t.Errorf("sha256For = %q, %v", sum, err)
	}
}

func TestRunnerReleaseSHA256For(t *testing.T) {
	body := "- x64 <!-- BEGIN SHA osx-x64 -->" + strings.Repeat("a", 64) + "<!-- END SHA osx-x64 -->\n" +
		"- broken <!-- BEGIN SHA linux-x64 -->not-a-sha<!-- END SHA linux-x64 -->"
	rel := &runnerRelease{Version: "2.337.0", Body: body}
	rel.Assets = append(rel.Assets, struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}{Name: "actions-runner-osx-arm64-2.337.0.tar.gz", Digest: "sha256:" + strings.ToUpper(fixtureSHA)})

	if got, err := rel.sha256For("osx-x64"); err != nil || got != strings.Repeat("a", 64) {
		t.Errorf("release-notes marker: %q, %v", got, err)
	}
	if got, err := rel.sha256For("osx-arm64"); err != nil || got != fixtureSHA {
		t.Errorf("asset digest fallback: %q, %v", got, err)
	}
	// A malformed marker and no digest must refuse, never trust the download.
	if _, err := rel.sha256For("linux-x64"); err == nil {
		t.Error("malformed checksum accepted")
	}
	if _, err := rel.sha256For("win-x64"); err == nil {
		t.Error("missing checksum accepted")
	}
}

func TestDownloadVerifiesSHA256(t *testing.T) {
	content := "runner tarball bytes"
	sum := sha256.Sum256([]byte(content))
	good := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, content)
	}))
	defer srv.Close()

	dir := t.TempDir()
	dest := filepath.Join(dir, "archive.tgz")
	if err := download(srv.URL+"/runner.tgz", dest, good); err != nil {
		t.Fatalf("download: %v", err)
	}
	data, readErr := os.ReadFile(dest)
	if readErr != nil {
		t.Fatalf("read downloaded file: %v", readErr)
	}
	if string(data) != content {
		t.Errorf("downloaded content = %q, want %q", data, content)
	}
	if err := verifySHA256(dest, good); err != nil {
		t.Errorf("verifySHA256: %v", err)
	}

	bad := filepath.Join(dir, "tampered.tgz")
	readErr = download(srv.URL+"/runner.tgz", bad, strings.Repeat("0", 64))
	if readErr == nil || !strings.Contains(readErr.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v, want sha256 mismatch", readErr)
	}
	if fileExists(bad) || fileExists(bad+".partial") {
		t.Error("a download that failed verification was left on disk")
	}
	if err := verifySHA256(dest, strings.Repeat("0", 64)); err == nil {
		t.Error("verifySHA256 accepted a wrong checksum")
	}
}

func TestOrgRunnersPaginates(t *testing.T) {
	const total = 230
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages = append(pages, r.URL.Query().Get("page"))
		var rs []string
		for i := (page - 1) * 100; i < page*100 && i < total; i++ {
			rs = append(rs, fmt.Sprintf(`{"id":%d,"name":"r%d","busy":false}`, i+1, i+1))
		}
		fmt.Fprintf(w, `{"total_count":%d,"runners":[%s]}`, total, strings.Join(rs, ","))
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	runners, err := c.orgRunners("tok")
	if err != nil {
		t.Fatalf("orgRunners: %v", err)
	}
	if len(runners) != total {
		t.Errorf("got %d runners, want %d", len(runners), total)
	}
	if want := []string{"1", "2", "3"}; !reflect.DeepEqual(pages, want) {
		t.Errorf("pages requested = %v, want %v", pages, want)
	}
}

func TestOrgRunnersRejectsInconsistentPages(t *testing.T) {
	for _, variant := range []string{"null-count", "changed-count", "repeated-page", "duplicate-name", "missing-id"} {
		t.Run(variant, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page == 1 {
					fmt.Fprint(w, `{"total_count":101,"runners":[`)
					for i := 1; i <= 100; i++ {
						if i > 1 {
							fmt.Fprint(w, ",")
						}
						fmt.Fprintf(w, `{"id":%d,"name":"r%d","busy":false}`, i, i)
					}
					fmt.Fprint(w, `]}`)
					return
				}
				switch variant {
				case "null-count":
					fmt.Fprint(w, `{"total_count":null,"runners":[]}`)
				case "changed-count":
					fmt.Fprint(w, `{"total_count":100,"runners":[]}`)
				case "repeated-page":
					fmt.Fprint(w, `{"total_count":101,"runners":[{"id":1,"name":"r1","busy":false}]}`)
				case "duplicate-name":
					fmt.Fprint(w, `{"total_count":101,"runners":[{"id":101,"name":"r1","busy":false}]}`)
				case "missing-id":
					fmt.Fprint(w, `{"total_count":101,"runners":[{"name":"r101","busy":false}]}`)
				}
			}))
			defer srv.Close()
			setGitHubBase(t, srv)
			c := defaultConfig()
			c.Org = "acme"
			if runners, err := c.orgRunners("fixture"); err == nil || runners != nil {
				t.Fatalf("accepted inconsistent inventory: %v, %v", runners, err)
			}
		})
	}
}

func TestOrphanRunners(t *testing.T) {
	c := defaultConfig()
	runners := []ghRunner{
		{ID: 1, Name: "mbp-alpha", Status: "offline"},              // a fleet letter: handled by name, not the sweep
		{ID: 2, Name: "mbp-alpha-2", Status: "offline"},            // orphan
		{ID: 3, Name: "mbp-1", Status: "offline"},                  // orphan
		{ID: 4, Name: "mbp-x7Q", Status: "online"},                 // online: never swept
		{ID: 5, Name: "mbp-beta-9", Status: "offline", Busy: true}, // busy: never swept
		{ID: 6, Name: "mac-01", Status: "offline"},                 // other pool
		{ID: 7, Name: "someone-else-1", Status: "offline"},         // not ours
		{ID: 8, Name: "mbp-", Status: "offline"},                   // empty suffix
	}
	var got []int64
	for _, r := range c.orphanRunners("linux", runners) {
		got = append(got, r.ID)
	}
	if want := []int64{2, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("linux orphans = %v, want %v", got, want)
	}
	got = nil
	for _, r := range c.orphanRunners("macos", runners) {
		got = append(got, r.ID)
	}
	if want := []int64{6}; !reflect.DeepEqual(got, want) {
		t.Errorf("macos orphans = %v, want %v", got, want)
	}
}

func TestRemoveOrgEntriesDeletesNamedAndOrphans(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"total_count":4,"runners":[
				{"id":1,"name":"mac-alpha","status":"offline","busy":false},
				{"id":2,"name":"mac-beta","status":"online","busy":true},
				{"id":3,"name":"mac-alpha-old1","status":"offline","busy":false},
				{"id":4,"name":"mac-gamma","status":"offline","busy":false}]}`)
		case http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	if err := c.removeOrgEntries("macos", []string{"alpha", "beta"}, "tok"); err != nil {
		t.Fatal(err)
	}
	want := []string{"/orgs/acme/actions/runners/1", "/orgs/acme/actions/runners/3"}
	if !reflect.DeepEqual(deleted, want) {
		t.Errorf("deleted = %v, want %v (busy beta and unrequested gamma kept)", deleted, want)
	}
}

func TestGenerateJITConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/orgs/acme/actions/runners/generate-jitconfig" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		var body struct {
			Name          string   `json:"name"`
			RunnerGroupID int      `json:"runner_group_id"`
			Labels        []string `json:"labels"`
			WorkFolder    string   `json:"work_folder"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Name != "mbp-linux-alpha" || body.RunnerGroupID != 1 || body.WorkFolder != sharedWorkRoot("alpha") ||
			!reflect.DeepEqual(body.Labels, []string{"self-hosted", "Linux"}) {
			t.Errorf("request body = %+v", body)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"runner":{"id":9,"name":"mbp-alpha"},"encoded_jit_config":"jit-blob"}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	got, err := c.generateJITConfig("tok", "alpha", []string{"self-hosted", "Linux"})
	if err != nil || got != "jit-blob" {
		t.Fatalf("generateJITConfig = %q, %v", got, err)
	}
}

// A lingering idle entry with the same name (killed container, or GitHub not
// yet reaping a finished ephemeral runner) is deleted and the mint retried.
func TestGenerateJITConfigClearsIdleNameConflict(t *testing.T) {
	var posts int
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			posts++
			if posts == 1 {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"message":"Already exists - A runner with the name mbp-linux-alpha already exists."}`)
				return
			}
			fmt.Fprint(w, `{"encoded_jit_config":"jit-2"}`)
		case http.MethodGet:
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-linux-alpha","status":"offline","busy":false}]}`)
		case http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	got, err := c.generateJITConfig("tok", "alpha", []string{"self-hosted"})
	if err != nil || got != "jit-2" {
		t.Fatalf("generateJITConfig = %q, %v", got, err)
	}
	if posts != 2 || !reflect.DeepEqual(deleted, []string{"/orgs/acme/actions/runners/77"}) {
		t.Errorf("posts=%d deleted=%v", posts, deleted)
	}
}

func TestGenerateJITConfigNeverDeletesBusyRunner(t *testing.T) {
	var deletes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"message":"Already exists"}`)
		case http.MethodGet:
			fmt.Fprint(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-linux-alpha","status":"online","busy":true}]}`)
		case http.MethodDelete:
			deletes++
		}
	}))
	defer srv.Close()
	setGitHubBase(t, srv)

	c := defaultConfig()
	c.Org = "acme"
	_, err := c.generateJITConfig("tok", "alpha", []string{"self-hosted"})
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want busy conflict", err)
	}
	if deletes != 0 {
		t.Error("a busy runner was deleted")
	}
}

func TestGenerateJITConfigRefusesUnknownBusyState(t *testing.T) {
	for _, field := range []string{"", `,"busy":null`, `,"busy":"false"`, `,"busy":0`} {
		t.Run(field, func(t *testing.T) {
			var posts, deletes int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					posts++
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"message":"Already exists"}`)
				case http.MethodGet:
					fmt.Fprintf(w, `{"total_count":1,"runners":[{"id":77,"name":"mbp-linux-alpha","status":"offline"%s}]}`, field)
				case http.MethodDelete:
					deletes++
				}
			}))
			defer srv.Close()
			setGitHubBase(t, srv)
			c := defaultConfig()
			c.Org = "acme"
			_, err := c.generateJITConfig("tok", "alpha", []string{"self-hosted"})
			if err == nil || posts != 0 || deletes != 0 {
				t.Fatalf("err=%v posts=%d deletes=%d; unknown state must not delete or retry", err, posts, deletes)
			}
		})
	}
}

func TestOrgRunnersRejectsUnknownBusyStateOnLaterPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"total_count":101,"runners":[`)
			for i := 0; i < 100; i++ {
				if i > 0 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"id":%d,"name":"r%d","busy":false}`, i+1, i+1)
			}
			fmt.Fprint(w, `]}`)
			return
		}
		fmt.Fprint(w, `{"total_count":101,"runners":[{"id":101,"name":"late","busy":null}]}`)
	}))
	defer srv.Close()
	setGitHubBase(t, srv)
	c := defaultConfig()
	c.Org = "acme"
	runners, err := c.orgRunners("tok")
	if err == nil || runners != nil {
		t.Fatalf("accepted partial inventory: runners=%v err=%v", runners, err)
	}
}

func TestRunnerName(t *testing.T) {
	c := defaultConfig()
	if got := c.runnerName("linux", "alpha"); got != "mbp-linux-alpha" {
		t.Errorf("runnerName(linux,alpha) = %q", got)
	}
	if got := c.runnerName("macos", "beta"); got != "mbp-macos-beta" {
		t.Errorf("runnerName(macos,beta) = %q", got)
	}
}
