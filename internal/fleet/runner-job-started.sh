#!/bin/bash
# This hook is advisory: runner hook failures otherwise abort the entire job.
set +e
set +u
set +o pipefail
warn() { printf '::warning::fleety: %s\n' "$1" >&2; }
trap 'status=$?; if (( status != 0 )); then warn "unexpected hook error (status $status); skipping repair"; fi; exit 0' EXIT

# JIT listeners are single-use, but their slot's work volume survives. A
# cancelled first fetch leaves an unborn HEAD and a partial pack for the next
# listener. Repair only that job's checkout, before actions/checkout starts.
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
timeout --kill-after=1s 5s git -c safe.directory="$workspace" -C "$workspace" rev-parse --verify --quiet 'HEAD^{commit}' >/dev/null 2>&1
status=$?
case "$status" in
  0) exit 0 ;;
  # --verify --quiet returns 1 for an unborn HEAD or a missing commit.
  1) ;;
  *) warn "HEAD check failed or timed out (status $status); skipping repair"; exit 0 ;;
esac

echo "fleety: removing incomplete checkout with no valid HEAD"
# Keep the workspace directory itself: the runner uses it as a working
# directory. find does not follow symlinks within it. Sibling repositories,
# the listener app, action downloads, and shared caches are untouched.
# Remove Git metadata first, under the same cleanup deadline. If deleting the
# remaining files times out, checkout must initialize a fresh repository.
# $1 is deliberately expanded by the bounded inner Bash, not this shell.
# shellcheck disable=SC2016
if ! timeout --kill-after=1s 10s bash -c '
  rm -rf -- "$1/.git" &&
    find "$1" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
' bash "$workspace"; then
  warn "checkout cleanup failed or timed out; leaving remaining files for checkout"
fi
exit 0
