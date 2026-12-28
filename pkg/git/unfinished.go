package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// there is none. Each read has its own branchReadTimeout deadline: they are
// many, and starting git is slow on some machines. A failed read is an error,
// never "none".
func readUnfinishedWork(ctx context.Context, path string) (*unfinishedWork, error) {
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
	amFinish := "git am --continue"
	if len(files) == 0 {
		amFinish = "git add on each file you fixed, then " + amFinish
	}
	for _, op := range []struct{ marker, name, finish, undo string }{
		{"rebase-merge", "rebase", "git rebase --continue", "git rebase --abort"},
		{"rebase-apply/applying", "patch series", amFinish, "git am --abort"},
		{"rebase-apply", "rebase", "git rebase --continue", "git rebase --abort"},
	} {
		found, readErr := gitDirHas(ctx, path, op.marker)
		if readErr != nil {
			return nil, readErr
		}
		if !found {
			continue
		}
		if op.name == "rebase" {
			// A rebase killed while starting leaves a directory that neither
			// --continue nor --abort can read, perhaps with the user's changes.
			usable, headErr := gitDirHas(ctx, path, op.marker+"/head-name")
			if headErr != nil {
				return nil, headErr
			}
			if !usable {
				return &unfinishedWork{"Rebase Pending", "has the remains of an interrupted rebase", "Clear them with git rebase --quit, look in git stash list for changes the rebase had set aside"}, nil
			}
		}
		return pending(op.name, op.finish, op.undo), nil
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
	// Between the commits of a series neither ref exists, only the to-do list.
	name, err := sequencerOperation(ctx, path)
	if err != nil {
		return nil, err
	}
	if name != "" {
		return pending(name, "git "+name+" --continue", "git "+name+" --abort"), nil
	}
	if len(files) == 0 {
		return nil, nil
	}
	next := "Edit the marked lines, run git add on each file"
	if sha := keptStash(ctx, path, files); sha != "" {
		next = fmt.Sprintf("An earlier sync kept a copy of changes to the same files in stash %s (git stash list). %s", shortSHA(sha), next)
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

// gitDir is the checkout's own Git directory, which for a linked worktree is
// not .git. The read has its own branchReadTimeout deadline.
func gitDir(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	out, err := runner.Run(ctx, "git", "-C", path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	dir := strings.TrimRight(string(out), "\r\n")
	if dir == "" {
		return "", errors.New("git printed no Git directory")
	}
	return dir, nil
}

// gitDirHas reports whether name exists in the checkout's Git directory.
func gitDirHas(ctx context.Context, path, name string) (bool, error) {
	dir, err := gitDir(ctx, path)
	if err != nil {
		return false, err
	}
	_, err = statWithin(ctx, filepath.Join(dir, filepath.FromSlash(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// sequencerOperation names the cherry-pick or revert of several commits that
// is still under way, or "" when there is none.
func sequencerOperation(ctx context.Context, path string) (string, error) {
	found, err := gitDirHas(ctx, path, "sequencer/todo")
	if err != nil || !found {
		return "", err
	}
	dir, err := gitDir(ctx, path)
	if err != nil {
		return "", err
	}
	todo, err := os.ReadFile(filepath.Join(dir, "sequencer", "todo"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(string(todo)), "revert") {
		return "revert", nil
	}
	return "cherry-pick", nil
}

// conflictedFiles lists the files Git records as unmerged.
func conflictedFiles(ctx context.Context, path string) ([]string, error) {
	return gitFiles(ctx, path, "diff", "--name-only", "--diff-filter=U", "-z")
}

// gitFiles runs a git command that prints NUL-separated file names, under its
// own branchReadTimeout deadline.
func gitFiles(ctx context.Context, path string, args ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	out, err := runner.Run(ctx, "git", append([]string{"-C", path}, args...)...)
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

// keptStash returns the newest stash entry with one of files that an earlier
// sync left behind: its own auto-stash, or the one git keeps when rebase
// --autostash cannot re-apply it. It only adds a hint, so a failed read
// counts as none, and all its reads share one branchReadTimeout deadline.
func keptStash(ctx context.Context, path string, files []string) string {
	ctx, cancel := context.WithTimeout(ctx, branchReadTimeout)
	defer cancel()
	entries, err := stashEntries(ctx, path)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !strings.Contains(e.subject, ": freshen auto-stash ") && e.subject != "autostash" {
			continue
		}
		stashed, showErr := gitFiles(ctx, path, "stash", "show", "--name-only", "-z", e.sha)
		if showErr == nil && slices.ContainsFunc(stashed, func(name string) bool { return slices.Contains(files, name) }) {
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

// refuseUnfinished ends the sync if the checkout has unfinished work, or if
// that cannot be told, and reports whether it did.
func (s *syncSession) refuseUnfinished(ctx context.Context) bool {
	work, err := readUnfinishedWork(ctx, s.item.Path)
	if err != nil {
		s.finish(StatusError, "Read Err", "󰅙 Could not check '%s' for unfinished work (%s); nothing was changed.", s.item.Path, readFailure(err))
		return true
	}
	if work == nil {
		return false
	}
	if dirty, dirtyErr := readDirty(ctx, s.item.Path); dirtyErr == nil {
		s.item.HasUnstagedChanges = dirty
	}
	s.finish(StatusError, work.status, "󰅙 '%s' %s. %s, then sync again; nothing was changed.", s.item.Name, work.problem, work.next)
	return true
}

// englishGit is a git command whose messages are not translated, for the
// commands whose output decides what happens next.
func englishGit(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := proc.Command(ctx, "git", append([]string{"-C", path}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd
}

// foundOneInProgress reports that git declined to pull or rebase because the
// user already had a merge or rebase under way. Its exit status cannot tell:
// a rebase that git started and that then died also exits 128.
func foundOneInProgress(output string) bool {
	return strings.Contains(output, "there is already a rebase-") ||
		strings.Contains(output, "You have not concluded your merge") ||
		strings.Contains(output, "is not possible because you have unmerged files")
}

// startedMerge reports whether the merge in progress is the one a failed pull
// started: git did not decline, and it merges the commit that pull fetched.
func startedMerge(ctx context.Context, path, output string) bool {
	if foundOneInProgress(output) {
		return false
	}
	merging, mergeErr := runner.Run(ctx, "git", "-C", path, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	fetched, fetchErr := runner.Run(ctx, "git", "-C", path, "rev-parse", "-q", "--verify", "FETCH_HEAD")
	return mergeErr == nil && fetchErr == nil && bytes.Equal(merging, fetched)
}

// withoutAdvice is git's output without its suggestions for continuing, which
// no longer apply once freshen has undone the operation.
func withoutAdvice(output string) string {
	var kept []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.HasPrefix(line, "hint:") || strings.Contains(line, "--continue") || strings.Contains(line, "git commit") ||
			strings.Contains(line, "commit the result") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// pullFailed ends a sync whose pull failed on a clean checkout. A pull that
// stopped on a conflict leaves its merge open for the user to finish.
func (s *syncSession) pullFailed(pullErr error, branch, output string) {
	// A fresh context: the pull may have failed because the sync's ended.
	ctx, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
	defer cancel()
	if startedMerge(ctx, s.item.Path, output) {
		if files, err := conflictedFiles(ctx, s.item.Path); err == nil && len(files) > 0 {
			s.finish(StatusError, "Merge Pending", "󰅙 Your commits on '%s' clash with GitHub's in %s. The merge is open and nothing is lost: edit the marked lines, run git add on each file, then git commit. Or go back with git merge --abort.", branch, fileList(files))
			return
		}
	} else if foundOneInProgress(output) && s.refuseUnfinished(ctx) {
		return
	}
	if strings.TrimSpace(output) == "" {
		output = pullErr.Error()
	}
	s.finish(StatusError, "Pull Error", "󰅙 git pull error: %s", output)
}

// rebaseFailed ends a sync whose rebase failed, after undoing whatever part of
// it git had started. A rebase the user already had in progress is left alone.
func (s *syncSession) rebaseFailed(branch, target, output string) {
	// A fresh context, so a mid-rebase state isn't left behind even if the
	// sync itself was cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), CleanupTimeout)
	defer cancel()
	if foundOneInProgress(output) && s.refuseUnfinished(ctx) {
		return
	}
	path := s.item.Path
	files, filesErr := conflictedFiles(ctx, path)

	started, err := gitDirHas(ctx, path, "rebase-merge")
	if err == nil && !started {
		started, err = gitDirHas(ctx, path, "rebase-apply")
	}
	if err == nil && !started {
		s.finish(StatusError, "Rebase Error", "󰅙 Git could not start rebasing '%s' onto '%s', so no rebase is in progress. Git said: %s", branch, target, strings.TrimSpace(output))
		return
	}
	if out, abortErr := combinedCmd(proc.Command(ctx, "git", "-C", path, "rebase", "--abort")); abortErr != nil {
		s.finish(StatusRebaseConflict, "Conflict", "󰅙 Rebasing '%s' onto '%s' failed and could not be undone (%v %s). Run git status before relying on the tree. Git said: %s", branch, target, abortErr, strings.TrimSpace(string(out)), strings.TrimSpace(output))
		return
	}
	if filesErr == nil && len(files) > 0 {
		s.finish(StatusRebaseConflict, "Conflict", "󰅙 '%s' clashes with '%s' in %s, so freshen undid the rebase: your commits and uncommitted changes are back, and no rebase is in progress. To resolve it yourself, run git rebase --autostash %s.", branch, target, fileList(files), target)
		return
	}
	s.finish(StatusError, "Rebase Error", "󰅙 Rebasing '%s' onto '%s' stopped, so freshen undid it: your commits and uncommitted changes are back, and no rebase is in progress. Git said: %s", branch, target, withoutAdvice(output))
}
