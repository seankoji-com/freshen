// Package gittest builds temporary Git repositories for tests in more than one
// package. It uses local paths only, never the network.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Workspace is a workspace that is itself a checkout. Parent holds two
// ordinary directories, "alpha" (with a tracked file) and "beta" (empty), and
// one independent checkout, "nested". Parent and nested are both one commit
// behind Upstream, and Parent has a local edit, so a sync that reached Parent
// would stash and pull it.
type Workspace struct {
	Parent   string
	Nested   string
	Upstream string
}

// UpstreamFile exists only in a checkout that pulled the latest commit.
const UpstreamFile = "upstream.txt"

// Git runs git in dir and returns its trimmed output.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Write creates or replaces a file in dir, creating its directory.
func Write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func identify(t *testing.T, dir string) {
	t.Helper()
	Git(t, dir, "config", "user.email", "test@example.invalid")
	Git(t, dir, "config", "user.name", "freshen test")
	Git(t, dir, "config", "commit.gpgsign", "false")
}

// NewWorkspace builds a Workspace under a temporary directory.
func NewWorkspace(t *testing.T) *Workspace {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Windows runners default to core.autocrlf=true, which would show every
	// fixture file as edited.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.autocrlf")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")

	root := t.TempDir()
	w := &Workspace{
		Parent:   filepath.Join(root, "parent"),
		Nested:   filepath.Join(root, "parent", "nested"),
		Upstream: filepath.Join(root, "upstream"),
	}
	Git(t, root, "init", "-b", "main", w.Upstream)
	identify(t, w.Upstream)
	Write(t, w.Upstream, "tracked.txt", "base\n")
	Write(t, w.Upstream, "alpha/file.txt", "plain\n")
	Git(t, w.Upstream, "add", "tracked.txt", "alpha/file.txt")
	Git(t, w.Upstream, "commit", "-m", "initial")

	Git(t, root, "clone", w.Upstream, w.Parent)
	identify(t, w.Parent)
	Git(t, w.Parent, "clone", w.Upstream, w.Nested)
	identify(t, w.Nested)
	if err := os.Mkdir(filepath.Join(w.Parent, "beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	Write(t, w.Parent, "tracked.txt", "local edit\n")

	Write(t, w.Upstream, UpstreamFile, "new\n")
	Git(t, w.Upstream, "add", UpstreamFile)
	Git(t, w.Upstream, "commit", "-m", "upstream change")
	return w
}

// ParentState describes everything a sync could change in Parent: its branch,
// refs, reflog, stash, last fetch, working tree and the files outside nested.
func (w *Workspace) ParentState(t *testing.T) string {
	t.Helper()
	parts := []string{
		Git(t, w.Parent, "symbolic-ref", "HEAD"),
		Git(t, w.Parent, "for-each-ref"),
		Git(t, w.Parent, "reflog", "--all"),
		Git(t, w.Parent, "stash", "list"),
		Git(t, w.Parent, "status", "--porcelain", "--untracked-files=all"),
	}
	if _, err := os.Stat(filepath.Join(w.Parent, ".git", "FETCH_HEAD")); err == nil {
		parts = append(parts, "fetched")
	}
	err := filepath.WalkDir(w.Parent, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == w.Nested || d.Name() == ".git" {
				return filepath.SkipDir
			}
			parts = append(parts, path)
			return nil
		}
		content, readErr := os.ReadFile(path)
		parts = append(parts, path+": "+string(content))
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(parts, "\n")
}

// ReplaceNested swaps the nested checkout for an ordinary directory, as can
// happen between discovery and a sync.
func (w *Workspace) ReplaceNested(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(w.Nested); err != nil {
		t.Fatal(err)
	}
	Write(t, w.Nested, "notes.txt", "not a checkout\n")
}
