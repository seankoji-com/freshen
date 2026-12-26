# Move from Fleety to Freshen

The runner engine comes from `seankoji-com/zsh-macos-docker-fleety` at `c776e7b`. Freshen runs it directly. You can remove the zsh plugin from your shell configuration once all callers and scheduled jobs use Freshen.

## Check the host first

1. Run `freshen fleet --help` to check that your binary includes the runner engine. Run `freshen fleet config` and verify the organization, counts and budget.
2. Run `freshen fleet status` on the Mac. Compare local containers and launchd services with the registrations on screen **3** in `freshen -owner YOUR_ORG`. Freshen reads the local targets only for the matching owner. Docker runners register as `mbp-linux-<name>` and native runners as `mbp-macos-<name>`. Names identify expected slots, not physical hosts.
3. Replace the command prefix `fleety` with `freshen fleet` in scripts. For a temporary interactive shortcut after unloading the plugin, use `alias fleety='freshen fleet'`. Upgrade Freshen itself in place of the old `fleety build` step.

Keep the same user and XDG directories. Configuration, OAuth session, locks and generated Compose file stay under `$XDG_CONFIG_HOME/zsh-macos-docker-fleety` (normally `~/.config/zsh-macos-docker-fleety`). Keep the session file private. The dashboard uses GitHub CLI credentials separately. Its owner flag does not change the fleet configuration.

## Manage a pool

For a new host, install Docker with Compose and Gum for prompts. Run `freshen fleet setup` with a GitHub OAuth client ID that supports device login. Use `freshen fleet login` to renew access. Only run trusted workflows. Runner containers mount the Docker socket and can reach host files.

| Command | Effect |
|---|---|
| `freshen fleet` | Prompt for both counts and reconcile |
| `freshen fleet 3 1` | Set exactly three Docker runners and one native macOS runner |
| `freshen fleet config set MAX_COUNT_TOTAL=8` | Change the shared budget, which defaults to ten |
| `freshen fleet supervise` | Replace single-use Docker runners as containers exit |
| `freshen fleet refresh` | Check once for Docker runners that need replacement |

**Always specify both counts when scaling.** One count sets the native pool to zero. Zero removes runners. Never scale to zero to migrate. Freshen saves the new counts before draining. Busy jobs get 30 minutes per pool by default. Use `--drain-timeout=1h` to extend the wait. On timeout or failed busy lookup, inspect the remaining runners and retry the same counts. The explicit `--force` option can interrupt jobs.

## Runner names

Registered names follow `<host>-<os>-<name>`. Containers, volumes, runner directories, launchd labels, labels and candidate policy keys keep the slot names (`mbp-alpha`, `mac-alpha`).

A runner registered under its slot name still counts as that slot. A Docker runner takes the new name when its container exits and is replaced. A native runner is long-lived and keeps its old name until you tear it down and provision it again.

After upgrading, restart the supervisor. The running process is still the old binary and keeps registering old names. The scheduled refresh picks up the new binary on its next run.

```sh
launchctl kickstart -k "gui/$(id -u)/com.fleety.supervise"
```

Once a new name is registered, an older Freshen or Fleety does not recognize it as the slot's runner. It can recreate or tear down a busy container. To roll back, wait until no runner is busy, install the old version and restart the supervisor. Do not change counts or `IMAGE` with the old version until every runner is registered under its old name again. Remove any offline `mbp-linux-*` rows left in GitHub.

## Workspace repair before each job

A Docker runner's work volume outlives the runner. Before each job, the job-start hook empties that job's workspace if its checkout has no valid `HEAD`, or is sparse, partial or has skip-worktree files. The next `actions/checkout` then clones again. A workflow that asks for a sparse or partial checkout therefore starts from a fresh clone each time.

The hook logs `removing sparse or partial checkout before this job` with the reason. It fails the job only if it finds such a checkout and cannot remove its `.git`. Other hook problems warn and let the job continue. This hook replaces any job-started hook set by the image. Container contract mode does not use it.

## Switch scheduled jobs on macOS

Run the generator as your login user without sudo. Choose a new directory inside a folder you control. Use Homebrew’s stable executable link so the jobs keep working after upgrades.

```sh
python3 scripts/fleet-launchd.py /opt/homebrew/bin/freshen ./fleet-agents
plutil -lint fleet-agents/com.fleety.supervise.plist
plutil -lint fleet-agents/com.fleety.refresh.plist
```

The generator leaves launchd untouched. Review the Docker search path, XDG directories and log paths. It retains the two existing labels, a KeepAlive supervisor and a 60-second refresh. Preserve any custom interval. Back up existing plists and the old wrapper first.

During a maintenance window, unload both old agents before replacing their plists in `~/Library/LaunchAgents`. Load the replacement supervisor and refresh agent under the same login. Both start immediately and can provision runners. Check `~/Library/Logs/fleety-supervise.log`, `~/Library/Logs/fleety-refresh.log` and `freshen fleet status`. To roll back, unload both replacements, restore the saved plists and wrapper, then reload the original agents.

## Read the queue

Freshen compares all requested labels case-insensitively for queued jobs that explicitly request `self-hosted`. The comparison covers the visible organization inventory (up to 100 runners). Custom-label-only jobs still appear in Actions. A missing registration can be transient while a single-use runner restarts. Check local status before changing capacity.
