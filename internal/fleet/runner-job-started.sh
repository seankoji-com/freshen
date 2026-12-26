#!/bin/bash
# This hook is advisory: runner hook failures otherwise abort the entire job.
# The one exception is a sparse or partial checkout that cannot be removed, as
# actions/checkout can report success on it with most files missing.
set +e
set +u
set +o pipefail
warn() { printf '::warning::fleety: %s\n' "$1" >&2; }
fail_job=0
trap 'status=$?; if (( fail_job )); then exit 1; fi; if (( status != 0 )); then warn "unexpected hook error (status $status); skipping repair"; fi; exit 0' EXIT

# JIT listeners are single-use, but their slot's work volume survives. A
# cancelled first fetch leaves an unborn HEAD and a partial pack for the next
# listener, and an earlier job can leave a sparse or partial checkout behind.
# Repair only that job's checkout, before actions/checkout starts.
if [[ -z "${FLEETY_SHARED_WORK_ROOT:-}" || -z "${GITHUB_WORKSPACE:-}" ]]; then
  warn "missing work root or workspace; skipping repair"
  exit 0
fi
if ! root="$(cd -- "$FLEETY_SHARED_WORK_ROOT" 2>/dev/null && pwd -P)"; then
  warn "cannot access work root; skipping repair"
  exit 0
fi
if ! workspace="$(cd -- "$GITHUB_WORKSPACE" 2>/dev/null && pwd -P)"; then
  warn "cannot access workspace; skipping repair"
  exit 0
fi
case "$workspace" in
  "$root"/*/*) ;;
  *) warn "refusing checkout repair outside a repository workspace"; exit 0 ;;
esac

if [[ ! -e "$workspace/.git" && ! -L "$workspace/.git" ]]; then
  exit 0
fi
if ! command -v timeout >/dev/null 2>&1; then
  warn "timeout is unavailable; skipping repair"
  exit 0
fi
if ! timeout --kill-after=1s 5s git --version >/dev/null 2>&1; then
  warn "git is unavailable, failed or timed out; skipping repair"
  exit 0
fi
git_ws=(timeout --kill-after=1s 5s git -c safe.directory="$workspace" -c core.fsmonitor=false -C "$workspace")

# Keep the workspace directory itself: the runner uses it as a working
# directory. find does not follow symlinks within it. Sibling repositories,
# the listener app, action downloads, and shared caches are untouched.
# Remove Git metadata first, under the same cleanup deadline. If deleting the
# remaining files times out, checkout must initialize a fresh repository.
remove_checkout() {
  # $1 is deliberately expanded by the bounded inner Bash, not this shell.
  # shellcheck disable=SC2016
  timeout --kill-after=1s 10s bash -c '
    rm -rf -- "$1/.git" &&
      find "$1" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
  ' bash "$workspace"
}

"${git_ws[@]}" rev-parse --verify --quiet 'HEAD^{commit}' >/dev/null 2>&1
status=$?
case "$status" in
  0) ;;
  # --verify --quiet returns 1 for an unborn HEAD or a missing commit.
  1)
    echo "fleety: removing incomplete checkout with no valid HEAD"
    if ! remove_checkout; then
      warn "checkout cleanup failed or timed out; leaving remaining files for checkout"
    fi
    exit 0
    ;;
  *) warn "HEAD check failed or timed out (status $status); skipping repair"; exit 0 ;;
esac

# A valid HEAD can still sit on a checkout with most files missing. Look for
# state that a fresh checkout recreates; a job that wants a sparse or partial
# checkout sets it up again. config.worktree and info/sparse-checkout are not
# signs by themselves: both can remain after sparse checkout is disabled.
reasons=""
add_reason() { reasons="${reasons:+$reasons, }$1"; }

# Read both scopes: a "false" in the worktree file can hide a "true" in the
# repository config until a later checkout turns the worktree file off.
for scope in --local --worktree; do
  value="$("${git_ws[@]}" config "$scope" --type=bool --get core.sparseCheckout 2>/dev/null)"
  status=$?
  if (( status > 1 )); then
    warn "sparse checkout config check failed or timed out (status $status)"
  elif [[ "$value" == true ]]; then
    add_reason "sparse checkout enabled"
    break
  fi
done

partial=0
settings="$("${git_ws[@]}" config --local --get-regexp '^(remote\..*\.(promisor|partialclonefilter)|extensions\.partialclone)$' 2>/dev/null)"
status=$?
case "$status" in
  0)
    while read -r key _; do
      # Let Git read the boolean: "off", "no" and "0" also mean false.
      if [[ "$key" == *.promisor ]]; then
        [[ "$("${git_ws[@]}" config --local --type=bool --get "$key" 2>/dev/null)" == false ]] && continue
      fi
      partial=1
    done <<<"$settings"
    ;;
  1) ;;
  *) warn "partial clone check failed or timed out (status $status)" ;;
esac
# Promisor packs outlive the settings if a job removes the remote.
for pack in "$workspace"/.git/objects/pack/*.promisor; do
  [[ -e "$pack" ]] && partial=1
done
(( partial )) && add_reason "partial clone"

# "S" marks a tracked file that was left out of the working tree.
"${git_ws[@]}" ls-files -t 2>/dev/null | grep '^S ' >/dev/null 2>&1
pipeline=("${PIPESTATUS[@]}")
if (( pipeline[1] == 0 )); then
  add_reason "skip-worktree entries"
elif (( pipeline[0] != 0 || pipeline[1] != 1 )); then
  warn "skip-worktree check failed or timed out (git ${pipeline[0]}, grep ${pipeline[1]})"
fi

[[ -n "$reasons" ]] || exit 0

warn "removing sparse or partial checkout before this job ($reasons)"
if ! remove_checkout; then
  if [[ -e "$workspace/.git" || -L "$workspace/.git" ]]; then
    printf '::error::fleety: could not remove a sparse or partial checkout (%s). Reset this runner work volume.\n' "$reasons" >&2
    # Read by the EXIT trap.
    # shellcheck disable=SC2034
    fail_job=1
    exit 1
  fi
  warn "checkout cleanup failed or timed out; leaving remaining files for checkout"
fi
exit 0
