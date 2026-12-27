package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/seankoji-com/freshen/pkg/jobs"
	"github.com/seankoji-com/freshen/pkg/proc"
)

// unfinishedWork describes something the user has to finish in a checkout
// before freshen may change it: an operation stopped halfway, or files still
// in conflict. Syncing would abort it (rebase --abort), or clear the conflict
// (add -A) and report success; publishing would commit the conflict markers.
type unfinishedWork struct {
	status  string // short status, e.g. "Rebase Pending"
	problem string // completes "'repo' ..."
	next    string // what to do about it, without a final full stop
}

// readUnfinishedWork returns the unfinished work in a checkout, or nil when
// there is none, under one branchReadTimeout deadline. A failed read is an
// error, never "none".
func readUnfinishedWork(ctx context.Context, path string) (*unfinishedWork, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()

	files, err := conflictedFiles(ctx, path)
	if err != nil {
		return nil, err
	}
	pending := func(name, finish, undo string) *unfinishedWork {
		work := &unfinishedWork{
			status:  strings.ToUpper(name[:1]) + name[1:] + " Pending",
			problem: "has an unfinished " + name,
			next:    "Finish it with " + finish,
		}
		if len(files) > 0 {
			work.problem += " with conflicts in " + fileList(files)
			work.next = "When each file is right, run git add on it, then " + finish
		}
		work.next += ". Or go back with " + undo + ", which drops what you have resolved so far. Do one of these"
		return work
	}

	merging, err := readRefExists(ctx, path, "MERGE_HEAD")
	if err != nil {
		return nil, err
	}
	if merging {
		return pending("merge", "git commit", "git merge --abort"), nil
	}
	// Git keeps a rebase or git am in progress as a directory. Look for these
	// before the refs: a stopped rebase can leave CHERRY_PICK_HEAD as well.
	// git am does not record which files failed to apply.
	for _, op := range []struct{ marker, name, finish, undo string }{
		{"rebase-merge", "rebase", "git rebase --continue", "git rebase --abort"},
		{"rebase-apply/applying", "patch series", "git add on each file you fixed, then git am --continue", "git am --abort"},
		{"rebase-apply", "rebase", "git rebase --continue", "git rebase --abort"},
	} {
		found, readErr := gitDirHas(ctx, path, op.marker)
		if readErr != nil {
			return nil, readErr
		}
		if found {
			return pending(op.name, op.finish, op.undo), nil
		}
	}
	for _, op := range []struct{ ref, name string }{
		{"CHERRY_PICK_HEAD", "cherry-pick"},
		{"REVERT_HEAD", "revert"},
	} {
		found, readErr := readRefExists(ctx, path, op.ref)
		if readErr != nil {
			return nil, readErr
		}
		if found {
			return pending(op.name, "git "+op.name+" --continue", "git "+op.name+" --abort"), nil
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	next := "Edit the marked lines, run git add on each file"
	if sha := keptStash(ctx, path); sha != "" {
		next = fmt.Sprintf("An earlier copy of your changes is in stash %s (git stash list). %s", shortSHA(sha), next)
	}
	return &unfinishedWork{"Conflict", "still has conflicts in " + fileList(files), next}, nil
}

// readRefExists reports whether a pseudo-ref such as MERGE_HEAD exists. It
// has its own branchReadTimeout deadline and returns an error when git fails
// for any reason other than the ref being absent.
func readRefExists(ctx context.Context, path, ref string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	_, err := runner.Run(ctx, "git", "-C", path, "rev-parse", "-q", "--verify", ref)
	if err == nil {
		return true, nil
	}
	// rev-parse -q --verify exits 1, silently, for a ref that does not exist.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	return false, err
}

// gitDirHas reports whether name exists in the checkout's own Git directory,
// which for a linked worktree is not .git.
func gitDirHas(ctx context.Context, path, name string) (bool, error) {
	out, err := runner.Run(ctx, "git", "-C", path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, err
	}
	dir := strings.TrimRight(string(out), "\r\n")
	if dir == "" {
		return false, errors.New("git printed no Git directory")
	}
	_, err = statBounded(ctx, filepath.Join(dir, filepath.FromSlash(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// conflictedFiles lists the files Git records as unmerged.
func conflictedFiles(ctx context.Context, path string) ([]string, error) {
	out, err := runner.Run(ctx, "git", "-C", path, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	var files []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			files = append(files, jobs.SanitizeTerminal(name))
		}
	}
	return files, nil
}

// keptStash returns the newest stash entry an earlier sync left behind: its
// own auto-stash, or the one git keeps when rebase --autostash cannot
// re-apply it. It only adds a hint, so a failed read counts as none.
func keptStash(ctx context.Context, path string) string {
	entries, err := stashEntries(ctx, path)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if strings.Contains(e.subject, ": freshen auto-stash ") || e.subject == "autostash" {
			return e.sha
		}
	}
	return ""
}

// fileList names up to three files, so one line stays readable.
func fileList(files []string) string {
	const shown = 3
	if len(files) <= shown {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(files[:shown], ", "), len(files)-shown)
}

// pullFailed ends a sync whose pull failed on a clean checkout. A pull that
// stopped on a conflict leaves its merge open for the user to finish.
func (s *syncSession) pullFailed(branch, output string) {
	// A fresh context: the pull may have failed because the sync's ended.
	ctx, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
	defer cancel()
	if files, err := conflictedFiles(ctx, s.item.Path); err == nil && len(files) > 0 {
		s.finish(StatusError, "Merge Pending", "󰅙 Your commits on '%s' clash with GitHub's in %s. The merge is open and nothing is lost: edit the marked lines, run git add on each file, then git commit. Or go back with git merge --abort.", branch, fileList(files))
		return
	}
	s.finish(StatusError, "Pull Error", "󰅙 git pull error: %s", output)
}

// rebaseFailed ends a sync whose rebase failed, after undoing it. The sync
// refused to start with a rebase already in progress, so one found here is
// its own. Git's own output is shown only when it does not advise continuing
// a rebase that no longer exists.
func (s *syncSession) rebaseFailed(branch, target, output string) {
	// A fresh context, so a mid-rebase state isn't left behind even if the
	// sync itself was cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
	defer cancel()
	path := s.item.Path
	files, filesErr := conflictedFiles(ctx, path)

	started, err := gitDirHas(ctx, path, "rebase-merge")
	if err == nil && !started {
		started, err = gitDirHas(ctx, path, "rebase-apply")
	}
	if started || err != nil {
		if out, abortErr := combinedCmd(proc.Command(ctx, "git", "-C", path, "rebase", "--abort")); abortErr != nil {
			s.finish(StatusRebaseConflict, "Conflict", "󰅙 Rebasing '%s' onto '%s' failed and could not be undone (%v %s). Run git status before relying on the tree; git rebase --abort goes back.", branch, target, abortErr, strings.TrimSpace(string(out)))
			return
		}
	}
	if filesErr == nil && len(files) > 0 {
		s.finish(StatusRebaseConflict, "Conflict", "󰅙 '%s' clashes with '%s' in %s, so freshen undid the rebase: your commits and uncommitted changes are back, and no rebase is in progress. To resolve it yourself, run git rebase --autostash %s.", branch, target, fileList(files), target)
		return
	}
	s.finish(StatusError, "Rebase Error", "󰅙 Could not rebase '%s' onto '%s'; no rebase is in progress. Git said: %s", branch, target, strings.TrimSpace(output))
}
