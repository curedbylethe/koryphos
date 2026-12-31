# Set up the engineering tools

Use this procedure on macOS after [installing Koryphos](../README.md#install).
The engineering check requires Koryphos v0.2.0 or a build that includes
`doctor -engineering`. Run `koryphos doctor -h` and look for `-engineering`
before continuing.

Keep cmux Nightly and the stable manager available while testing an upgrade.
Finish active runs with the binary that created them. Older binaries can
discard newer fields when they rewrite a ledger.

## Check the target

Install [Engentic](https://github.com/curedbylethe/Engentic#readme) and
[Tokless](https://github.com/HoangP8/tokless/releases) from their upstream
distributions. Check release provenance before running either binary.
Record the versions you use. This example uses Engentic 1.1.0 and Tokless
1.0.21. Check flags again on upgrade. Pinning the CLI alone does not pin the
tools it downloads.

```sh
engentic --version
tokless --version
koryphos doctor -engineering
```

The engineering check reads local configuration and checks executable
availability. `detected` describes local evidence. `missing` means the check
could not find the expected item. `unsupported` identifies an integration
the provider does not offer. `unverified` needs a separate check. Inspect
each entry even when the command succeeds. A config entry cannot prove a
service works or that a worker loaded it.

For Codex, select the intended account home with `CODEX_HOME` before each
check. Compare the preview with that account's paths and back up the
affected files. Check each home separately. Shared rules and binaries can
affect more than one account. Stop if the preview targets another home.

## Preview and apply

Start in a trusted, empty directory. Engentic owns the workflow, rules and
skills. Its 1.1.0 `--with-tools` selection covers RTK, ProjectMem,
Context-Mode and CodeGraph. Use Tokless directly for the full selection.
This example targets Codex.

```sh
engentic install --only codex --dry-run
tokless --agents codex --add --no-project --no-self-update --no-autostart \
  --tools rtk,projectmem,context-mode,codegraph,caveman,ponytail,principles,headroom \
  --dry-run
```

Review both previews. `--add` keeps unrelated tools wired. `--no-project`
skips repository setup. `--no-self-update` keeps the current Tokless CLI.
A preview can still produce local probe logs.

**Headroom changes network routing.** Applying the selection can start a
local proxy and send provider requests through it. `--no-autostart` controls
login startup only. Check existing routes, proxy settings, account login,
credential handling and local ports first. If you cannot approve the route,
stop before applying it and record the missing capability. Never put API
keys in command arguments, briefs or reports.

After approval, repeat the Engentic command with `--apply` in place of
`--dry-run`. Preview Tokless again against the resulting configuration.
Only after approving the proxy and tool changes, repeat the Tokless command
without `--dry-run`. Restart the harness and check the new session.

```sh
engentic doctor
tokless doctor
tokless proxy status
koryphos doctor -engineering
```

## Check harness coverage

| Worker | Engentic target | Tokless target and limits |
| --- | --- | --- |
| Codex | `codex` | `codex`. Check hooks and MCP servers in each home. |
| Claude Code | `claude-code` | `claude`. Check hooks, permissions and MCP servers. |
| OpenCode | `opencode` | Check the installed version and configuration directory. Tokless distinguishes `opencode` and `opencode2`. Context-Mode uses a plugin. |
| OpenCode Native | No separate target | Shared settings do not prove Native loaded them. Verify in the running harness. |
| Antigravity | `antigravity` | Engentic core and separate Tokless `antigravity` support depend on version. Verify provider support before applying. |

Keep verification evidence outside compressed answers. RTK can filter
shell output, Context-Mode can return excerpts and Headroom can compress
model input. Read the exit status, original artifacts and Git revision.
Principles, Ponytail and Caveman guide work and writing. Keep acceptance
criteria, exact errors, permissions and independent reviews intact.

Check the CodeGraph root and index freshness in each linked worktree.
Confirm ProjectMem identifies the intended project before recording a
finding. A shared repository history does not prove identical checkout
contents. If a tool reports a database version mismatch, use the original
files and logs until the tool and database versions agree.

## Upgrade, repair or remove

Save the previous binaries and configuration first. Finish or pause workers
before upgrading. Keep the state directory private and make a backup while
no process is writing to it. Version 0.2.0 reads older snapshots without
inventing missing times. A 0.1.1 manager can reject a ledger that contains
a completed command when it scans other runs. Keep new command runs out
of a state directory that an older manager still uses.

For a trial, set `XDG_STATE_HOME` to a separate absolute directory in a
dedicated terminal. Keep it set for the entire trial. Use separate worktrees
because ownership checks and review budgets cannot span state directories.
Never move an active objective between them.

Defer `[categories]` in the shared user configuration until every 0.1.1
manager that uses it is retired. Changing `XDG_STATE_HOME` alone leaves
both CLIs reading the same user configuration.

Upgrade the CLI through the original package manager or repeat the
[Go installation](configuration.md#install-with-go). Check `koryphos version`
and `koryphos doctor -h`. The skill installer refuses an existing directory.
Extract the new skill separately and compare it with your installed copy.

```sh
preview=$(mktemp -d)
koryphos skill install "$preview/koryphos"
diff -ru "$HOME/.agents/skills/koryphos" "$preview/koryphos"
```

A diff exit code of 1 means the copies differ. Back up your existing skill,
preserve local edits when applying the changes and restart the manager
session. Keep existing harness links pointed at the shared skill.

If you roll back to 0.1.1, restore its saved user configuration before
starting the older CLI. Use its original state directory.

For the engineering tools, preview an upgrade
with the same targets, compare changes and rerun the checks. After partial
setup, identify which provider failed and rerun its preview before applying
a repair. Compare unrelated settings with the backup. Verify the intended
provider route after a restart.

Engentic manages its own rules and links through `engentic uninstall`.
Tokless owns tool wiring. Check the target before using `tokless disable`.
Its `--uninstall` flag can remove installed tools used by other accounts.
Restore and verify provider routes before stopping a shared proxy.
Removing Koryphos does not undo either provider's changes.
