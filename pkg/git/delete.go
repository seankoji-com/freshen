package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/seankoji-com/freshen/pkg/proc"
)

// DeleteLocalRepo removes only a standalone checkout of the archived API
// entry. Keep validation inside the cancellation gate, including slow reads.
func DeleteLocalRepo(parent context.Context, workspace, path, owner string, repo GHRepoInfo) error {
	ctx, cancel := context.WithTimeout(parent, branchReadTimeout)
	defer cancel()
	remove, validate := removeAll, validateWorkspacePath
	return changeBounded(parent, ctx, path, "deleting", func(begin func() bool) error {
		local, ok := GetLocalDirName(repo.Name)
		if !ok || repo.AmbiguousPath || GetGHRepoName(local) != repo.Name ||
			!filepath.IsLocal(local) || strings.EqualFold(local, ".git") ||
			path != filepath.Join(workspace, local) {
			return errors.New("refusing ambiguous archived repository path")
		}
		host, err := archiveHost(owner, repo)
		if err != nil {
			return err
		}
		if validationErr := validate(workspace); validationErr != nil {
			return validationErr
		}
		root, err := os.OpenRoot(workspace)
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		target, err := root.Lstat(local)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !target.IsDir() {
			return errors.New("expected a directory, not a link or file")
		}
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(entries, func(d fs.DirEntry) bool { return d.Name() == local }) {
			return errors.New("checkout name differs on disk")
		}
		if checkoutErr := checkCheckout(ctx, root, local, target, host, owner, repo.Name); checkoutErr != nil {
			return checkoutErr
		}
		// Anchor removal to the workspace handle and recheck the leaf after
		// the slower Git reads. There is no atomic compare-and-remove syscall.
		current, err := root.Lstat(local)
		if err != nil || !current.IsDir() || !os.SameFile(target, current) {
			return errors.New("checkout changed during validation")
		}
		if !begin() {
			return errChangeNotStarted
		}
		return remove(root, local)
	})
}

// Tests can block this read to exercise cancellation before the first write.
var validateWorkspacePath = func(workspace string) error {
	if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace {
		return errors.New("expected an absolute, clean workspace path")
	}
	for dir := workspace; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("workspace path contains a link or non-directory, use its real path")
		}
		if _, gitErr := os.Lstat(filepath.Join(dir, ".git")); gitErr == nil {
			return fmt.Errorf("workspace is inside a Git checkout at %s, choose a workspace outside it", dir)
		} else if !errors.Is(gitErr, fs.ErrNotExist) {
			return fmt.Errorf("check for enclosing checkout: %w", gitErr)
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

var archiveURL = regexp.MustCompile(`^https://([a-zA-Z0-9.-]+)/([a-zA-Z0-9_-]+)/([a-zA-Z0-9_.-]+)$`)

func archiveHost(owner string, repo GHRepoInfo) (string, error) {
	parts := archiveURL.FindStringSubmatch(repo.URL)
	if !repo.IsArchived || len(parts) != 4 || !strings.EqualFold(parts[2], owner) || parts[3] != repo.Name ||
		strings.HasSuffix(strings.ToLower(repo.Name), ".git") ||
		strings.HasPrefix(parts[1], ".") || strings.HasSuffix(parts[1], ".") || strings.Contains(parts[1], "..") {
		return "", errors.New("cannot verify archived repository identity")
	}
	return parts[1], nil
}

func checkCheckout(ctx context.Context, root *os.Root, local string, target fs.FileInfo, host, owner, name string) error {
	checkout, err := root.OpenRoot(local)
	if err != nil {
		return err
	}
	defer func() { _ = checkout.Close() }()
	meta, err := checkout.Lstat(".git")
	if err != nil || !meta.IsDir() {
		return errors.New("expected a standalone checkout with its own .git directory")
	}
	if treeErr := checkCheckoutTree(ctx, checkout); treeErr != nil {
		return treeErr
	}

	// Don't let an inherited GIT_DIR, GIT_WORK_TREE or command-line config
	// redirect these reads. Keep ordinary config so URL rewrites are visible.
	path := filepath.Join(root.Name(), local)
	read := func(args ...string) (string, error) {
		cmd := proc.Command(ctx, "git", append([]string{"-C", path}, args...)...)
		cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
			key, _, _ := strings.Cut(v, "=")
			key = strings.ToUpper(key)
			return strings.HasPrefix(key, "GIT_") && key != "GIT_CONFIG_NOSYSTEM"
		})
		out, readErr := outputCmd(cmd)
		return string(out), readErr
	}
	out, err := read("rev-parse", "--path-format=absolute", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	paths := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if err != nil || len(paths) != 3 {
		return errors.New("could not verify checkout root")
	}
	for i, expected := range []fs.FileInfo{target, meta, meta} {
		actual, statErr := os.Stat(filepath.FromSlash(paths[i]))
		if statErr != nil || !os.SameFile(actual, expected) {
			return errors.New("git reported a different checkout or metadata directory")
		}
	}

	return checkOrigin(read, host, owner, name)
}

func checkOrigin(read func(...string) (string, error), host, owner, name string) error {
	// Match complete URLs only. A remote may have multiple fetch or push
	// URLs, credentials or embedded newlines. Never print its contents.
	matches := func(value string) bool {
		if strings.IndexFunc(value, func(r rune) bool { return r > 127 }) >= 0 {
			return false
		}
		value = strings.TrimSuffix(value, "/")
		for _, prefix := range []string{"https://" + host + "/", "git@" + host + ":", "ssh://git@" + host + "/"} {
			want := prefix + owner + "/" + name
			if strings.EqualFold(value, want) || strings.EqualFold(value, want+".git") {
				return true
			}
		}
		return false
	}
	raw, err := read("config", "--local", "--no-includes", "-z", "--get-all", "remote.origin.url")
	if err != nil || !matches(strings.TrimSuffix(raw, "\x00")) {
		return errors.New("missing, ambiguous or mismatched local origin")
	}
	fetch, err := read("remote", "get-url", "--all", "origin")
	if err != nil || !matches(strings.TrimSuffix(fetch, "\n")) {
		return errors.New("cannot verify origin fetch URL")
	}
	push, err := read("remote", "get-url", "--push", "--all", "origin")
	if err != nil || !matches(strings.TrimSuffix(push, "\n")) {
		return errors.New("cannot verify origin push URL")
	}
	return nil
}

func checkCheckoutTree(ctx context.Context, checkout *os.Root) error {
	// WalkDir treats ordinary worktree links as leaves. A link in Git's
	// own metadata, however, could supply another repository's identity.
	return fs.WalkDir(checkout.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path != ".git" && strings.EqualFold(d.Name(), ".git") {
			return errors.New("checkout contains another Git checkout")
		}
		if strings.HasPrefix(path, ".git/") {
			if d.Type()&fs.ModeSymlink != 0 || strings.EqualFold(path, ".git/commondir") ||
				strings.EqualFold(path, ".git/worktrees") || strings.EqualFold(path, ".git/modules") {
				return errors.New("linked Git metadata, worktrees or submodules found")
			}
			return nil
		}
		if d.Name() == "HEAD" && d.Type().IsRegular() {
			for _, sub := range []string{"objects", "refs"} {
				info, statErr := checkout.Lstat(filepath.Join(filepath.Dir(path), sub))
				if errors.Is(statErr, fs.ErrNotExist) {
					return nil
				}
				if statErr != nil {
					return statErr
				}
				if !info.IsDir() {
					return nil
				}
			}
			return fmt.Errorf("possible nested bare repository at %s", filepath.Dir(path))
		}
		return nil
	})
}
