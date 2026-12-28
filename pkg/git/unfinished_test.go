package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newUpstreamFixture is a syncFixture whose origin is an ordinary checkout, so
// upstream changes are committed there directly and nothing is pushed.
func newUpstreamFixture(t *testing.T) *syncFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.autocrlf")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream")
	f := &syncFixture{t: t, origin: upstream, peer: upstream, work: filepath.Join(root, "work")}
	runGit(t, root, "init", "-b", "main", upstream)
	configureClone(t, upstream)
	f.commit(upstream, "tracked.txt", "base\n", "initial")
	runGit(t, root, "clone", upstream, f.work)
	configureClone(t, f.work)
	return f
}

// clash makes the work clone's branch and origin/main change tracked.txt
// differently, and fetches so the clash is known locally.
func (f *syncFixture) clash() {
	f.t.Helper()
	f.commit(f.work, "tracked.txt", "local commit\n", "local change")
	f.commit(f.peer, "tracked.txt", "upstream commit\n", "upstream change")
	runGit(f.t, f.work, "fetch", "origin")
}

func (f *syncFixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.work, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func stopsOnConflict(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("git %v succeeded, want a conflict:\n%s", args, out)
	}
}

func lastLog(item *RepoItem) string {
	if len(item.Logs) == 0 {
		return ""
	}
	return item.Logs[len(item.Logs)-1]
}

func wantLog(t *testing.T, item *RepoItem, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if last := lastLog(item); !strings.Contains(last, part) {
			t.Errorf("final log lacks %q: %q", part, last)
		}
	}
}

// Before this guard, a sync ran its own rebase in a repository the user was
// already rebasing, failed, and aborted the user's rebase, taking the
// resolution they had typed with it.
func TestSyncAndPublishLeaveUnfinishedWorkAlone(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		start        func(f *syncFixture)
	}{
		{"merge", "Merge Pending", func(f *syncFixture) {
			stopsOnConflict(f.t, f.work, "merge", "origin/main")
		}},
		{"rebase", "Rebase Pending", func(f *syncFixture) {
			stopsOnConflict(f.t, f.work, "rebase", "origin/main")
		}},
		{"rebase with the apply backend", "Rebase Pending", func(f *syncFixture) {
			stopsOnConflict(f.t, f.work, "rebase", "--apply", "origin/main")
		}},
		{"git am", "Patch series Pending", func(f *syncFixture) {
			patch := runGit(f.t, f.peer, "format-patch", "-1", "--stdout")
			path := filepath.Join(f.t.TempDir(), "change.patch")
			if err := os.WriteFile(path, []byte(patch+"\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			stopsOnConflict(f.t, f.work, "am", path)
		}},
		{"cherry-pick", "Cherry-pick Pending", func(f *syncFixture) {
			stopsOnConflict(f.t, f.work, "cherry-pick", "origin/main")
		}},
		{"revert", "Revert Pending", func(f *syncFixture) {
			f.commit(f.work, "tracked.txt", "newer\n", "newer change")
			stopsOnConflict(f.t, f.work, "revert", "HEAD~1")
		}},
		{"cherry-pick series between commits", "Cherry-pick Pending", func(f *syncFixture) {
			f.commit(f.peer, "second.txt", "second\n", "second upstream change")
			runGit(f.t, f.work, "fetch", "origin")
			stopsOnConflict(f.t, f.work, "cherry-pick", "origin/main~1", "origin/main")
			f.write("tracked.txt", "resolved\n")
			runGit(f.t, f.work, "add", "tracked.txt")
			runGit(f.t, f.work, "commit", "-m", "first pick resolved")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withFakeGHDefaultBranch(t, func(string) (string, error) { return "main", nil })
			f := newUpstreamFixture(t)
			runGit(t, f.work, "checkout", "-b", "feature")
			f.clash()
			tc.start(f)
			f.write("tracked.txt", "my careful resolution\n")
			head := runGit(t, f.work, "rev-parse", "HEAD")
			before := runGit(t, f.work, "status")

			for _, safeOnly := range []bool{false, true} {
				item := f.sync(safeOnly)
				if item.Status != StatusError || item.StatusMsg != tc.status {
					t.Fatalf("status = %s/%s, want ERROR/%s; logs:\n%s", item.Status, item.StatusMsg, tc.status, strings.Join(item.Logs, "\n"))
				}
				wantLog(t, item, "has an unfinished ", "--abort, which drops", "nothing was changed")
				switch tc.name {
				case "git am":
					wantLog(t, item, "git add on each file you fixed, then git am --continue")
				case "cherry-pick series between commits":
					wantLog(t, item, "git cherry-pick --continue")
				default:
					wantLog(t, item, "with conflicts in tracked.txt", "git add")
				}
				if !item.HasUnstagedChanges {
					t.Error("the unfinished work is not shown as local changes")
				}
			}

			err := CommitPushPRAndSwitchDefault(context.Background(), &RepoItem{Name: "work", Path: f.work, DefaultBranch: "main"})
			if err == nil || !strings.Contains(err.Error(), "nothing was committed or pushed") {
				t.Errorf("publish error = %v, want a refusal", err)
			}

			if got := f.readWork("tracked.txt"); got != "my careful resolution\n" {
				t.Errorf("the user's resolution was changed to %q", got)
			}
			if got := runGit(t, f.work, "rev-parse", "HEAD"); got != head {
				t.Errorf("HEAD moved to %s, want %s", got, head)
			}
			if after := runGit(t, f.work, "status"); after != before {
				t.Errorf("status changed\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if n := f.stashCount(); n != 0 {
				t.Errorf("sync stashed %d entries", n)
			}
		})
	}
}

// The pull request lookup and the fetch take time. A rebase the user starts
// meanwhile, and the resolution they type, are theirs.
func TestSyncLeavesARebaseStartedMeanwhileAlone(t *testing.T) {
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.clash()
	f.write("wip.txt", "uncommitted\n")
	started := false
	item := &RepoItem{Name: "work", Path: f.work}
	SyncRepository(context.Background(), item, func(r *RepoItem) {
		if started || !strings.Contains(lastLog(r), "Executing git fetch and git rebase") {
			return
		}
		started = true
		stopsOnConflict(t, f.work, "rebase", "origin/main")
		f.write("tracked.txt", "my careful resolution\n")
	}, false)

	if !started || item.StatusMsg != "Rebase Pending" {
		t.Fatalf("started %v, status = %s/%s, want Rebase Pending; logs:\n%s", started, item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	if got := f.readWork("tracked.txt"); got != "my careful resolution\n" {
		t.Errorf("the user's resolution was changed to %q", got)
	}
}

// Even a rebase that starts after the last check is not aborted: git refuses
// to start freshen's, so the one in progress cannot be freshen's.
func TestRebaseGitRefusedToStartIsNotAborted(t *testing.T) {
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.clash()
	stopsOnConflict(t, f.work, "rebase", "origin/main")
	f.write("tracked.txt", "my careful resolution\n")
	// Translated messages must not hide the reason.
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	out, err := combinedCmd(englishGit(context.Background(), f.work, "rebase", "--autostash", "origin/main"))
	if err == nil || !foundOneInProgress(string(out)) {
		t.Fatalf("second rebase: %v, not recognised as already in progress:\n%s", err, out)
	}

	s := &syncSession{item: &RepoItem{Name: "work", Path: f.work}}
	s.rebaseFailed("feature", "origin/main", string(out))

	if s.item.StatusMsg != "Rebase Pending" {
		t.Errorf("status = %s/%s, want Rebase Pending", s.item.Status, s.item.StatusMsg)
	}
	if got := f.readWork("tracked.txt"); got != "my careful resolution\n" {
		t.Errorf("the user's resolution was changed to %q", got)
	}
}

// A rebase can stop partway with no file in conflict: here git re-applies a
// resolution it remembers and waits. It is still freshen's to undo, because
// the user's edit is set aside in it, and "--continue" is no longer advice.
func TestSyncUndoesItsRebaseThatStoppedWithoutConflicts(t *testing.T) {
	f := newUpstreamFixture(t)
	f.commit(f.work, "notes.txt", "committed\n", "notes")
	runGit(t, f.work, "checkout", "-b", "feature")
	f.clash()
	head := runGit(t, f.work, "rev-parse", "HEAD")
	runGit(t, f.work, "config", "rerere.enabled", "true")
	runGit(t, f.work, "config", "rerere.autoupdate", "true")
	stopsOnConflict(t, f.work, "rebase", "origin/main")
	f.write("tracked.txt", "remembered\n")
	runGit(t, f.work, "add", "tracked.txt")
	runGit(t, f.work, "-c", "core.editor=true", "rebase", "--continue")
	runGit(t, f.work, "reset", "--hard", head)
	f.write("notes.txt", "my edit\n")

	item := f.sync(false)

	if item.Status != StatusError || item.StatusMsg != "Rebase Error" {
		t.Fatalf("status = %s/%s, want ERROR/Rebase Error; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	wantLog(t, item, "freshen undid it", "no rebase is in progress")
	if strings.Contains(lastLog(item), "--continue") {
		t.Errorf("advises continuing a rebase that was undone: %q", lastLog(item))
	}
	if got := f.readWork("notes.txt"); got != "my edit\n" {
		t.Errorf("the uncommitted edit was not put back: %q", got)
	}
	if got := runGit(t, f.work, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want %s", got, head)
	}
	if work, err := readUnfinishedWork(context.Background(), f.work); err != nil || work != nil {
		t.Errorf("left unfinished work: %+v, %v", work, err)
	}
}

// Git can also stop before a rebase starts, with nothing to undo.
func TestSyncSaysWhenARebaseNeverStarted(t *testing.T) {
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.commit(f.work, "feature.txt", "feature\n", "feature work")
	f.commit(f.peer, "same.txt", "theirs\n", "upstream adds same.txt")
	f.write("same.txt", "mine, never committed\n")

	item := f.sync(false)

	if item.Status != StatusError || item.StatusMsg != "Rebase Error" {
		t.Fatalf("status = %s/%s, want ERROR/Rebase Error; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	wantLog(t, item, "same.txt", "no rebase is in progress")
	if strings.Contains(lastLog(item), "could not be undone") {
		t.Errorf("claims a failed undo: %q", lastLog(item))
	}
	if got := f.readWork("same.txt"); got != "mine, never committed\n" {
		t.Errorf("same.txt = %q", got)
	}
}

// Only a merge of the commit a pull fetched can be that pull's.
func TestStartedMergeIgnoresTheUsersMerge(t *testing.T) {
	ctx := context.Background()
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "other")
	f.commit(f.work, "tracked.txt", "other\n", "other change")
	runGit(t, f.work, "checkout", "main")
	f.clash()
	stopsOnConflict(t, f.work, "merge", "other")
	if startedMerge(ctx, f.work, "") {
		t.Error("the user's merge was taken for freshen's")
	}
	runGit(t, f.work, "merge", "--abort")
	stopsOnConflict(t, f.work, "pull", "--no-rebase", "origin", "main")
	if !startedMerge(ctx, f.work, "") {
		t.Error("the pull's own merge was not recognised")
	}
	if startedMerge(ctx, f.work, "error: You have not concluded your merge (MERGE_HEAD exists).") {
		t.Error("a merge git found in progress was taken for freshen's")
	}
}

// Neither --continue nor --abort can read a rebase killed while it started.
func TestSyncAdvisesQuittingAnInterruptedRebase(t *testing.T) {
	f := newUpstreamFixture(t)
	if err := os.Mkdir(filepath.Join(f.work, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}

	item := f.sync(false)

	if item.StatusMsg != "Rebase Pending" {
		t.Fatalf("status = %s/%s, want Rebase Pending; logs: %v", item.Status, item.StatusMsg, item.Logs)
	}
	wantLog(t, item, "git rebase --quit", "git stash list")
	runGit(t, f.work, "rebase", "--quit")
	if item = f.sync(false); item.Status != StatusUpToDate {
		t.Errorf("after the advice: %s/%s; logs: %v", item.Status, item.StatusMsg, item.Logs)
	}
}

// The user's own stash pop can conflict too. An unrelated entry an old sync
// left must not be presented as their changes.
func TestConflictHintNamesOnlyAStashOfTheSameFiles(t *testing.T) {
	f := newUpstreamFixture(t)
	f.write("other.txt", "old\n")
	runGit(t, f.work, "add", "other.txt")
	runGit(t, f.work, "stash", "push", "-m", "freshen auto-stash old")
	f.write("tracked.txt", "my edit\n")
	runGit(t, f.work, "stash", "push", "-m", "my work")
	f.commit(f.work, "tracked.txt", "newer\n", "newer")
	stopsOnConflict(t, f.work, "stash", "pop")

	item := f.sync(false)

	if item.StatusMsg != "Conflict" {
		t.Fatalf("status = %s/%s, want Conflict", item.Status, item.StatusMsg)
	}
	if strings.Contains(lastLog(item), "stash") {
		t.Errorf("log points at an unrelated stash: %q", lastLog(item))
	}
}

func TestWithoutAdvice(t *testing.T) {
	out := "error: could not apply 1234\nhint: run \"git rebase --continue\".\nNot committing merge; use 'git commit' to complete the merge.\nAutomatic merge failed; fix conflicts and then commit the result.\nhook said no\n"
	if got := withoutAdvice(out); got != "error: could not apply 1234\nhook said no" {
		t.Errorf("withoutAdvice = %q", got)
	}
}

// A linked worktree keeps its rebase outside the directory's own .git.
func TestSyncSeesUnfinishedRebaseInLinkedWorktree(t *testing.T) {
	f := newUpstreamFixture(t)
	f.clash()
	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, f.work, "worktree", "add", "-b", "feature", linked)
	stopsOnConflict(t, linked, "rebase", "origin/main")

	item := &RepoItem{Name: "linked", Path: linked}
	SyncRepository(context.Background(), item, nil, false)

	if item.StatusMsg != "Rebase Pending" {
		t.Fatalf("status = %s/%s, want Rebase Pending; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
}

// The second sync used to stage the conflict markers, pull, and report
// success, so the conflict disappeared from freshen and from git status.
func TestSyncKeepsReportingAConflictUntilItIsResolved(t *testing.T) {
	f := newUpstreamFixture(t)
	f.commit(f.peer, "tracked.txt", "upstream\n", "upstream edit")
	f.write("tracked.txt", "my edit\n")

	first := f.sync(false)
	if first.Status != StatusError || first.StatusMsg != "Conflict" {
		t.Fatalf("first sync = %s/%s, want ERROR/Conflict; logs:\n%s", first.Status, first.StatusMsg, strings.Join(first.Logs, "\n"))
	}
	stash := runGit(t, f.work, "rev-parse", "stash@{0}")
	wantLog(t, first, "tracked.txt", "git add", stash)
	marked := f.readWork("tracked.txt")

	second := f.sync(false)
	if second.Status != StatusError || second.StatusMsg != "Conflict" {
		t.Fatalf("second sync = %s/%s, want ERROR/Conflict; logs:\n%s", second.Status, second.StatusMsg, strings.Join(second.Logs, "\n"))
	}
	wantLog(t, second, "tracked.txt", "git add", shortSHA(stash), "nothing was changed")
	if got := f.readWork("tracked.txt"); got != marked {
		t.Errorf("tracked.txt changed from %q to %q", marked, got)
	}
	if got := runGit(t, f.work, "diff", "--name-only", "--diff-filter=U"); got != "tracked.txt" {
		t.Errorf("git no longer records the conflict: %q", got)
	}

	// Following the advice clears it, and the user's old stash stays.
	f.write("tracked.txt", "upstream and my edit\n")
	runGit(t, f.work, "add", "tracked.txt")
	third := f.sync(false)
	if third.Status != StatusStashedApplied {
		t.Fatalf("after resolving = %s/%s, want STASHED_APPLIED; logs:\n%s", third.Status, third.StatusMsg, strings.Join(third.Logs, "\n"))
	}
	if got := f.readWork("tracked.txt"); got != "upstream and my edit\n" {
		t.Errorf("resolved file = %q", got)
	}
	if n := f.stashCount(); n != 1 {
		t.Errorf("stash entries = %d, want the first sync's kept copy", n)
	}
}

func TestPublishRefusesConflictMarkers(t *testing.T) {
	withFakeGHDefaultBranch(t, func(string) (string, error) { return "main", nil })
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.commit(f.peer, "tracked.txt", "upstream\n", "upstream edit")
	f.write("tracked.txt", "my edit\n")
	if item := f.sync(false); item.Status != StatusRebaseConflict {
		t.Fatalf("sync = %s/%s, want a conflict", item.Status, item.StatusMsg)
	}
	head := runGit(t, f.work, "rev-parse", "HEAD")
	item := &RepoItem{Name: "work", Path: f.work, DefaultBranch: "main"}

	err := CommitPushPRAndSwitchDefault(context.Background(), item)

	if err == nil || !strings.Contains(err.Error(), "still has conflicts in tracked.txt") {
		t.Fatalf("publish error = %v, want the conflict named", err)
	}
	wantLog(t, item, "tracked.txt", "git add", "nothing was committed or pushed")
	if got := runGit(t, f.work, "rev-parse", "HEAD"); got != head {
		t.Error("the conflict markers were committed")
	}
}

// Git's advice to run rebase --continue is wrong once freshen has undone the
// rebase, so the log must say what is true instead.
func TestSyncUndoesItsOwnConflictedRebaseAndSaysSo(t *testing.T) {
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.clash()
	f.write("wip.txt", "uncommitted\n")
	runGit(t, f.work, "add", "wip.txt")
	head := runGit(t, f.work, "rev-parse", "HEAD")

	item := f.sync(false)

	if item.Status != StatusRebaseConflict {
		t.Fatalf("status = %s/%s, want REBASE_CONFLICT; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	wantLog(t, item, "tracked.txt", "no rebase is in progress", "git rebase --autostash origin/main")
	if strings.Contains(strings.Join(item.Logs, "\n"), "rebase --continue") {
		t.Errorf("log advises continuing a rebase that was undone: %q", item.Logs)
	}
	if work, err := readUnfinishedWork(context.Background(), f.work); err != nil || work != nil {
		t.Errorf("left unfinished work: %+v, %v", work, err)
	}
	if got := runGit(t, f.work, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want %s", got, head)
	}
	if got := f.readWork("wip.txt"); got != "uncommitted\n" {
		t.Errorf("wip.txt = %q", got)
	}
}

// A rebase that never started is not a conflict.
func TestSyncReportsARebaseThatCouldNotStart(t *testing.T) {
	f := newUpstreamFixture(t)
	runGit(t, f.work, "checkout", "-b", "feature")
	f.write("tracked.txt", "my edit\n")
	runGit(t, f.work, "update-ref", "-d", "refs/remotes/origin/main")
	runGit(t, f.work, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))

	item := f.sync(false)

	if item.Status != StatusError || item.StatusMsg != "Rebase Error" {
		t.Fatalf("status = %s/%s, want ERROR/Rebase Error; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	if got := f.readWork("tracked.txt"); got != "my edit\n" {
		t.Errorf("tracked.txt = %q", got)
	}
}

// Commits on a clean default branch that clash with GitHub's leave the merge
// open. The log names the file and both ways out.
func TestSyncExplainsAMergeItLeavesOpen(t *testing.T) {
	f := newUpstreamFixture(t)
	f.clash()

	item := f.sync(false)

	if item.Status != StatusError || item.StatusMsg != "Merge Pending" {
		t.Fatalf("status = %s/%s, want ERROR/Merge Pending; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	wantLog(t, item, "tracked.txt", "git commit", "git merge --abort")
	if !mergeInProgress(context.Background(), f.work) {
		t.Error("the merge the log describes is not open")
	}
}

// With uncommitted work as well, the merge is undone, and the log must not
// repeat git's advice to finish it.
func TestSyncSaysWhenItUndidAMerge(t *testing.T) {
	f := newUpstreamFixture(t)
	f.clash()
	f.write("wip.txt", "uncommitted\n")

	item := f.sync(false)

	if item.Status != StatusError || item.StatusMsg != "Pull Error" {
		t.Fatalf("status = %s/%s, want ERROR/Pull Error; logs:\n%s", item.Status, item.StatusMsg, strings.Join(item.Logs, "\n"))
	}
	wantLog(t, item, "tracked.txt", "no merge is in progress", "git pull --no-rebase origin main")
	if mergeInProgress(context.Background(), f.work) {
		t.Error("a merge is in progress")
	}
	if got := f.readWork("wip.txt"); got != "uncommitted\n" {
		t.Errorf("wip.txt = %q", got)
	}
}

// If freshen cannot tell whether work is unfinished, it changes nothing.
func TestSyncStopsWhenItCannotCheckForUnfinishedWork(t *testing.T) {
	for _, arg := range []string{"MERGE_HEAD", "--absolute-git-dir", "CHERRY_PICK_HEAD", "REVERT_HEAD", "--diff-filter=U"} {
		t.Run(arg, func(t *testing.T) {
			f := newUpstreamFixture(t)
			f.commit(f.peer, "upstream.txt", "new\n", "upstream change")
			f.write("tracked.txt", "my edit\n")
			head := runGit(t, f.work, "rev-parse", "HEAD")
			runnerBlocksOn(t, true, hasArgs(arg))

			item := f.sync(false)

			if item.Status != StatusError || item.StatusMsg != "Read Err" {
				t.Fatalf("status = %s/%s, want ERROR/Read Err; logs: %v", item.Status, item.StatusMsg, item.Logs)
			}
			wantLog(t, item, "simulated read failure", "nothing was changed")
			if got := runGit(t, f.work, "rev-parse", "HEAD"); got != head || f.stashCount() != 0 {
				t.Errorf("sync acted anyway: HEAD %s, %d stashes", got, f.stashCount())
			}
		})
	}
}

// The check runs many short git commands. Where starting one is slow, as on
// Windows, together they can outlast a deadline that each keeps on its own.
func TestUnfinishedCheckGivesEachReadItsOwnDeadline(t *testing.T) {
	f := newUpstreamFixture(t)
	shortBranchReads(t)
	original := runner
	t.Cleanup(func() { runner = original })
	runs := 0
	runner = &contextFakeRunner{fn: func(ctx context.Context, name string, args []string) ([]byte, error) {
		runs++
		time.Sleep(branchReadTimeout / 4)
		return original.Run(context.WithoutCancel(ctx), name, args...)
	}}

	work, err := readUnfinishedWork(context.Background(), f.work)

	if err != nil || work != nil {
		t.Fatalf("clean checkout: %+v, %v", work, err)
	}
	if runs <= 4 {
		t.Fatalf("only %d git commands ran, too few to outlast one deadline", runs)
	}
}

// Windows gives a process killed at its deadline exit status 1, which is also
// how git says a ref does not exist. The two must not be confused.
func TestRunnerNeverPassesAKilledCommandOffAsAnAnswer(t *testing.T) {
	hang := []string{"sleep", "30"}
	if runtime.GOOS == "windows" {
		hang = []string{"ping", "-n", "30", "127.0.0.1"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := (&execRunner{}).Run(ctx, hang[0], hang[1:]...)

	var exitErr *exec.ExitError
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &exitErr) {
		t.Fatalf("killed command returned %v, want only the deadline", err)
	}
}

func TestFileList(t *testing.T) {
	for want, files := range map[string][]string{
		"a":                  {"a"},
		"a, b, c":            {"a", "b", "c"},
		"a, b, c and 2 more": {"a", "b", "c", "d", "e"},
	} {
		if got := fileList(files); got != want {
			t.Errorf("fileList(%v) = %q, want %q", files, got, want)
		}
	}
}
