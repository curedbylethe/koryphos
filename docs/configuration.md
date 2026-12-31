# Configuration and compatibility

## Compatibility

Koryphos supervises local, interactive workers in cmux Nightly on macOS. The
ordinary cmux 0.65 CLI uses a different protocol. Koryphos looks for the Nightly
CLI at `/Applications/cmux NIGHTLY.app/Contents/Resources/bin/cmux`. Set
`CMUX_TUI_CLI` to the absolute path of your Nightly CLI if it lives elsewhere.
The cmux build must support `terminal list --agents` and identify the harness
you intend to use. If the socket is denied, use a local terminal authorized for
automation. Koryphos needs Git with `git show-ref --exists`.

Install the worker executable on `PATH` and set up its login or provider. The
installed harness and account determine model availability.

| Harness | Profile value | Executable | Final response |
| --- | --- | --- | --- |
| Codex | `codex` | `codex` | Stored by Koryphos through Codex's `notify` setting. |
| Claude Code | `claude` | `claude` | Stored by Koryphos through a Claude Code Stop hook. |
| OpenCode | `opencode` | `opencode` | Read the terminal and save a report from a file. |
| OpenCode Native | `opencode-native` | `opencode-native` | Read the terminal and save a report from a file. |
| Antigravity | `antigravity` | `agy` | Read the terminal or conversation and save a report from a file. |

Worker profiles use interactive mode. See
[response handling](operations.md#read-and-report-a-response) for capture limits.
For an older saved run, preserve its state directory and keep the matching CLI
available for recovery. Tasks saved before the CLI recorded a start sequence
can have less reliable completion evidence. [Read the state](operations.md#read-the-state).

## Install with Go

To install only the CLI, run this command with Go 1.24 or newer on macOS.

```sh
go install github.com/curedbylethe/koryphos/cmd/koryphos@latest
```

To install a local revision instead, run `go install ./cmd/koryphos` from the
Koryphos repository root. If your shell cannot find `koryphos`, add the Go
binary directory to your `PATH` for this session.

```sh
gobin=$(go env GOBIN)
export PATH="${gobin:-$(go env GOPATH)/bin}:$PATH"
koryphos version
koryphos doctor
```

If Gatekeeper blocks a downloaded macOS archive, install with Go or
[Homebrew](../README.md#install).

## Install the manager skill

The [README install blocks](../README.md#install) install one shared skill and
link it into Claude Code. If you installed only the CLI, run both steps.
If you already have the shared skill, skip to step 2.

**1. Install the shared skill for Codex and [OpenCode](https://opencode.ai/docs/skills/#discovery)**

```sh
koryphos skill install "$HOME/.agents/skills/koryphos"
```

**2. Link the shared skill into Claude Code**

```sh
mkdir -p "$HOME/.claude/skills" &&
  ln -s "$HOME/.agents/skills/koryphos" "$HOME/.claude/skills/"
```

If `~/.claude/skills/koryphos` already exists, the link command leaves it
untouched. Restart the manager session to discover the skill.

The [manager skill runbook](../cmd/koryphos/skill/references/runbook.md) gives
the manager a supervision procedure and links to the brief and handoff templates.

## Choose a profile

Run `koryphos init` in a Git checkout to create `.koryphos.toml` at its root.
If the file already exists, edit it in place. See [example.toml](../example.toml)
for named profiles. Use `koryphos profiles list` to see the available names.

| Scope | Path |
| --- | --- |
| User | `$XDG_CONFIG_HOME/koryphos/config.toml`, normally `~/.config/koryphos/config.toml` |
| Project | `.koryphos.toml` in the Git checkout |

For a start in another worktree of the same repository, Koryphos uses project
settings from the manager's checkout. If the manager is outside the run's
repository, it uses the target worktree's project settings.

Koryphos merges settings by field. In increasing order of priority, it applies
built-in defaults, user settings, project settings, invocation flags such as
`-effort`, then worker flags such as `-worker-effort`. Within each file, the
named profile overrides top-level `placement` and `concurrency`. Omit a key to
inherit it. Put flags after the run and task IDs.

| Key | Values and defaults |
| --- | --- |
| `harness` | Defaults to `codex`. Use the profile values in the compatibility table. |
| `mode` | `interactive` for all workers. |
| `model` | Optional for Codex, Claude Code and the OpenCode harnesses. Required for Antigravity. For OpenCode and OpenCode Native, use a `provider/model` reference, optionally with a `#variant` suffix. |
| `effort` | Codex accepts `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `ultra`. Claude Code accepts `low`, `medium`, `high`, `xhigh`, `max`. The chosen model can restrict these values. For the OpenCode harnesses, `effort` names the model variant, requires `model`, and must match any `#variant` in `model`; the harness rejects an unavailable variant at launch. |
| `speed` | Codex only. Omit to use the Codex tier setting. `normal` selects the default tier, and `fast` requires support from the model and account. |
| `sandbox` | Use the values in the permissions table. |
| `placement` | `tab` by default, or `right` or `down` for a split. |
| `concurrency` | Positive integer, default 4. A run uses the resolved default profile's value unless you set `-limit N` at creation. A worker profile can lower admission for that start. |
| `account` | Codex only. Select an alias from the user file's `[accounts]` table, which maps names to absolute Codex home directories. |
| `native_profile` | Codex only. Selects a profile from the harness's configuration. |
| `skill`, `workflow` | Optional identifiers included with the brief. Put native skill invocations at the start of the brief. |

In TOML, `account`, `native_profile` and `[accounts]` belong in the user
file. Keep credentials out of configuration, command arguments, briefs and
reports. Set absolute paths for `XDG_CONFIG_HOME` and `XDG_STATE_HOME` if you
override them.

Koryphos opens tabs and splits without taking focus. It uses the current cmux
pane by default. From outside cmux, pass `-pane pane_ID` using the full ID from
the Nightly CLI.

## Select a profile by category

If a 0.1.1 manager still uses the shared user file, wait until you retire
it before adding `[categories]`. Version 0.1.1 rejects that table during
profile resolution, even when it uses a separate state directory.

Add a `[categories]` table to the **user** file. Project files cannot set
category mappings. Each value names an existing profile. For example, with
the profiles from [example.toml](../example.toml), use the following mapping.

```toml
[categories]
exploration = "researcher"
mechanical = "engineer"
implementation = "engineer"
review = "reviewer"
research = "researcher"
documentation = "engineer"
```

These six names are the supported categories. You can omit any mapping.
An unmapped category selects `default`. An explicit `-profile`, including
`-profile default`, takes precedence. An unknown category or selected
profile stops the launch. The normal settings and permission checks still
apply. A category does not constrain what the selected profile can do.

With a run and a brief from the [CLI example](examples.md#start-a-read-only-worker),
preview the choice before launching a worker.

```sh
koryphos worker start demo inspect -brief "$brief" -category review -dry-run
```

Check `category`, `profile`, `harness` and `sandbox`. The saved worker
settings include the category and profile when you use `-category`.
Use `-reviews TASK` to charge a review to an objective. Selecting the review
category alone does not link a review.

## Permissions

Review project settings, executable paths and requested skills before launching.
The worker harness enforces its own permissions.

| Harness | Project file `sandbox` | User file and CLI `sandbox` | Default if unset |
| --- | --- | --- | --- |
| Codex | `workspace-write`, `read-only` | `workspace-write`, `read-only` | `workspace-write`, which uses `--approve-for-me` |
| Claude Code | `default`, `plan` | `default`, `acceptEdits`, `plan`, `dontAsk` | Native permission mode |
| OpenCode and OpenCode Native | `workspace-write`, `read-only`, `default` | `workspace-write`, `read-only`, `default` | Native permissions |
| Antigravity | `plan` | `plan` | `plan` |

When an OpenCode profile sets `model`, `effort`, `read-only`, or
`workspace-write`, Koryphos launches that worker standalone with a per-worker
agent configuration and state directory instead of through the shared
background service. Your global OpenCode configuration still loads underneath,
but this worker's agent, model, and permission rules take precedence for the
worker. `read-only` denies every tool except reading, searching, and web fetch
and search. `workspace-write` allows editing and shell use inside the workspace
and denies the file tools outside it. OpenCode executes shell commands with
your own permissions, so the sandbox does not confine shell commands to the
workspace. A profile that sets none of these keeps the native launch and
permissions. These rules were verified against OpenCode 2.7.0 and OpenCode
Native 0.1.0-preview.10: instructed to create a file with any tool, including
code execution, a read-only worker could not write; a workspace-write worker
wrote inside the workspace and was denied file writes outside it; a model
variant the harness does not offer failed at launch.

A project profile cannot change a user profile's explicit `read-only` or
`plan` setting. For a Claude Code profile with `sandbox = "workspace-write"`
in the project file, use `default` or `plan`. The diagnostic lists only these
two modes. A valid CLI sandbox flag overrides this project value.

## Check a profile

From the checkout, run a profile check for the name you intend to use. This
example uses `reviewer` from the sample configuration.

```sh
koryphos doctor -profile reviewer
```

Read the transport and profile checks. A check marked `unverified` needs
confirmation in the harness if it matters for your task. From an existing run,
use `worker start` with `-dry-run` and your intended flags to resolve settings,
check the brief, Git checkout and executable, and preview inherited fields.
Dry-run needs no cmux pane and does not reserve a slot or check login or model
availability.

## Configure Antigravity

Install Antigravity CLI (`agy`) and sign in with an account that can use the
model. Start with `neon` in [example.toml](../example.toml). Use `agy models`
to find an exact model ID from your account. The sample ID requests Gemini Neon
with Extra reasoning. Choose reasoning through the model ID.
[Antigravity model reference](https://antigravity.google/docs/models/#gemini-neon)

Use `koryphos doctor -profile neon` to check the executable, sign-in status and
model catalog. Use the same Antigravity account and environment in the manager
and worker. A live start needs the exact model ID in the catalog before it
reserves a slot.

Use a separate Git worktree for each concurrent Antigravity worker. Plan mode can
transition to edits after approval, so Koryphos reserves its worktree exclusively.
Keep the worker in plan mode for research and handle authentication, trust and
permission prompts yourself. See [run operations](operations.md) for sending
after a startup dialog, waiting, following up and recovering a lost terminal.
