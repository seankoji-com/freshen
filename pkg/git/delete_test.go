package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var archivedRepo = GHRepoInfo{Name: "archived", IsArchived: true, URL: "https://github.com/org/archived"}

func archiveFixture(t *testing.T, local, origin string) (string, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workspace, local)
	runGit(t, workspace, "init", path)
	if origin != "" {
		runGit(t, path, "remote", "add", "origin", origin)
	}
	return workspace, path
}

func archiveLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func interceptRemoval(t *testing.T, remove func(*os.Root, string) error) {
	t.Helper()
	original := removeAll
	removeAll = remove
	t.Cleanup(func() { removeAll = original })
}

func TestDeleteLocalRepo(t *testing.T) {
	for _, tc := range []struct {
		name, local, remote, origin string
		wantErr                     error
	}{
		{"HTTPS", "archived", "archived", archivedRepo.URL, nil},
		{"SSH alias", "custom", "archived", "git@github.com:Org/Archived.git", nil},
		{"built-in alias", "github", ".github", "ssh://git@github.com/org/.github.git", nil},
		{"tracked symlink", "archived", "archived", archivedRepo.URL + ".git/", nil},
		{"permission denied", "archived", "archived", archivedRepo.URL, os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.local == "custom" {
				withAliases(t, map[string]string{"custom": tc.remote})
			}
			workspace, path := archiveFixture(t, tc.local, tc.origin)
			repo := GHRepoInfo{Name: tc.remote, URL: "https://github.com/org/" + tc.remote, IsArchived: true}
			sibling := filepath.Join(workspace, "sibling")
			runGit(t, workspace, "init", sibling)
			if tc.name == "tracked symlink" {
				archiveLink(t, sibling, filepath.Join(path, "link"))
				runGit(t, path, "add", "link")
			}
			if err := os.WriteFile(filepath.Join(path, "marker"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			want, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			interceptRemoval(t, func(root *os.Root, leaf string) error {
				calls++
				got, statErr := root.Lstat(leaf)
				if root.Name() != workspace || leaf != tc.local || statErr != nil || !got.IsDir() || !os.SameFile(got, want) {
					t.Errorf("unexpected removal %q / %q: %v", root.Name(), leaf, statErr)
				}
				if b, readErr := root.ReadFile(filepath.Join(leaf, "marker")); readErr != nil || string(b) != "fixture" {
					t.Errorf("wrong fixture: %q %v", b, readErr)
				}
				return tc.wantErr
			})
			err = DeleteLocalRepo(t.Context(), workspace, path, "ORG", repo)
			if !errors.Is(err, tc.wantErr) || calls != 1 {
				t.Fatalf("removal calls %d, error %v, want one call and %v", calls, err, tc.wantErr)
			}
			if _, err := os.Stat(filepath.Join(sibling, ".git")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeleteRefusesUnsafeCheckout(t *testing.T) {
	interceptRemoval(t, func(*os.Root, string) error {
		t.Error("unsafe checkout reached removal")
		return nil
	})
	for _, origin := range []string{
		"", "https://example.org/org/archived", "git@github.com:someone/archived.git",
		"https://github.com/org/other", "file://github.com/org/archived", "git@alias:org/archived",
		"https://secret@github.com/org/archived", archivedRepo.URL + "?query", archivedRepo.URL + "\n",
		archivedRepo.URL + "/extra", archivedRepo.URL + "#fragment", "https://github.com/org/%61rchived",
	} {
		t.Run("origin "+origin, func(t *testing.T) {
			workspace, path := archiveFixture(t, "archived", origin)
			err := DeleteLocalRepo(t.Context(), workspace, path, "org", archivedRepo)
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("expected a redacted refusal, got %v", err)
			}
		})
	}
	for _, name := range []string{
		"plain", "file", "outside", "parent checkout", "enclosing checkout", "nested checkout", "nested gitfile", "nested bare",
		"target link", "workspace link", "git link", "config link", "gitfile", "linked worktree", "bare",
		"multiple URLs", "other push", "rewrite", "overridden worktree", "env spoof", "different folder",
		"traversal", "workspace itself", "alias conflict", "active", "wrong owner", "wrong API name", "missing URL",
	} {
		t.Run(name, func(t *testing.T) {
			workspace, path := archiveFixture(t, "archived", archivedRepo.URL)
			meta := filepath.Join(path, ".git")
			repo := archivedRepo
			move := func(from, to string) {
				t.Helper()
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			write := func(file string) {
				t.Helper()
				if err := os.WriteFile(file, []byte("gitdir: elsewhere"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "parent checkout":
				move(meta, filepath.Join(workspace, ".git"))
			case "enclosing checkout":
				runGit(t, workspace, "init")
			case "plain", "gitfile", "git link":
				move(meta, filepath.Join(workspace, "elsewhere"))
				if name == "gitfile" {
					write(meta)
				} else if name == "git link" {
					archiveLink(t, filepath.Join(workspace, "elsewhere"), meta)
				}
			case "file", "target link":
				move(path, path+"-other")
				if name == "file" {
					write(path)
				} else {
					archiveLink(t, path+"-other", path)
				}
			case "outside":
				workspace = t.TempDir()
			case "workspace link":
				alias := filepath.Join(t.TempDir(), "alias")
				archiveLink(t, workspace, alias)
				workspace, path = alias, filepath.Join(alias, "archived")
			case "nested checkout":
				runGit(t, path, "init", "nested")
			case "nested bare":
				runGit(t, path, "init", "--bare", "nested")
			case "nested gitfile":
				if err := os.Mkdir(filepath.Join(path, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(path, "nested", ".git"))
			case "config link":
				config := filepath.Join(meta, "config")
				move(config, config+"-real")
				archiveLink(t, config+"-real", config)
			case "linked worktree":
				if err := os.MkdirAll(filepath.Join(meta, "worktrees", "other"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "bare":
				runGit(t, path, "config", "core.bare", "true")
			case "multiple URLs":
				runGit(t, path, "config", "--add", "remote.origin.url", archivedRepo.URL)
			case "other push":
				runGit(t, path, "remote", "set-url", "--push", "origin", archivedRepo.URL+"-fork")
			case "rewrite":
				runGit(t, path, "config", "url.https://other.example/.insteadOf", "https://github.com/")
			case "overridden worktree":
				runGit(t, path, "config", "core.worktree", workspace)
			case "env spoof":
				runGit(t, workspace, "init", "decoy")
				runGit(t, filepath.Join(workspace, "decoy"), "remote", "add", "origin", repo.URL)
				runGit(t, path, "remote", "set-url", "origin", repo.URL+"-other")
				t.Setenv("GIT_DIR", filepath.Join(workspace, "decoy", ".git"))
				t.Setenv("GIT_WORK_TREE", path)
			case "different folder":
				move(path, path+"-other")
				path += "-other"
			case "traversal":
				path = workspace + "/archived/../archived"
			case "workspace itself":
				path = workspace
			case "alias conflict":
				withAliases(t, map[string]string{"archived": "other"})
			case "active":
				repo.IsArchived = false
			case "wrong owner":
				repo.URL = "https://github.com/other/archived"
			case "wrong API name":
				repo.URL += "-other"
			case "missing URL":
				repo.URL = ""
			}
			if err := DeleteLocalRepo(t.Context(), workspace, path, "org", repo); err == nil {
				t.Fatal("expected refusal")
			}
		})
	}
	t.Run("already absent", func(t *testing.T) {
		workspace, _ := archiveFixture(t, "other", "")
		if err := DeleteLocalRepo(t.Context(), workspace, filepath.Join(workspace, "archived"), "org", archivedRepo); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFetchOrgReposMarksAmbiguousArchive(t *testing.T) {
	withFakeRunner(t, func(string, []string) ([]byte, error) {
		return []byte(`[{"name":".github","isArchived":true,"url":"https://github.com/org/.github"},{"name":"GitHub"}]`), nil
	})
	repos, err := FetchOrgRepos(context.Background(), "org")
	if err != nil || len(repos) != 2 || !repos[0].AmbiguousPath || !repos[1].AmbiguousPath {
		t.Fatalf("expected ambiguous local names: %+v %v", repos, err)
	}
	workspace, path := archiveFixture(t, "github", repos[0].URL)
	interceptRemoval(t, func(*os.Root, string) error { t.Error("ambiguous name reached removal"); return nil })
	if err := DeleteLocalRepo(t.Context(), workspace, path, "org", repos[0]); err == nil {
		t.Fatal("expected ambiguous path refusal")
	}
}
