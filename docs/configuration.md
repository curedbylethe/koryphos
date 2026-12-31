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
| `minimum_effort` | Optional inclusive lower bound for `codex` and `claude`. Set it in the user file. |
| `maximum_effort` | Optional inclusive upper bound for `codex` and `claude`. Set it in the user file. |
| `guidance` | Optional advisory preferences for any harness. Set a non-empty single-line or multiline string in the user file. Koryphos rejects values over 4096 bytes or with disallowed control characters. |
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

### Set model-aware guidance and effort bounds

Set `minimum_effort`, `maximum_effort` and `guidance` under
`[profiles.<name>]` in the user file. Koryphos rejects these keys in project
`.koryphos.toml` and provides no CLI override flags for them.

Koryphos enforces bounds in the order shown for `effort` above, from lowest
to highest, and rejects a minimum above the maximum. With either bound set,
set an explicit effective `effort` in the profile or pass `-effort` or
`-worker-effort` on launch. Koryphos rejects inherited harness effort and
any effective value outside the bounds. Model overrides still use the selected
profile's bounds. Koryphos checks those bounds against the effective harness.
For `opencode`, `opencode-native` and `antigravity`, use advisory guidance.
Koryphos rejects bounds for those harnesses because they have no defined effort
ordering.

Write `guidance` as preference data for choosing a profile and effort.
Keep credentials, account paths, and other sensitive data out of `guidance`.
Koryphos never executes it, treats it as authorization, injects it into a
worker brief or harness arguments, or lets it override enforced settings.
Guidance applies to the model and harness named in the user profile. A model
without a named harness uses the default harness. Guidance without a model is
model-independent. Guidance without either setting is generic across harnesses.

If a project setting or CLI flag changes the effective model or harness
outside that scope, the JSON settings include
`guidance_applicability_uncertain: true`. In that case, use other evidence to
choose a model or reduce effort. Changing effort alone does not set the flag.

The following user-file example shows illustrative user preferences for
work on a familiar package.

```toml
[profiles.engineer]
harness = "codex"
effort = "medium"
minimum_effort = "low"
maximum_effort = "high"
guidance = "Use for bounded changes in familiar packages with clear acceptance criteria."
```

`koryphos profiles list` returns the JSON array of profile names. Use
`koryphos profiles list -details` for compact JSON summaries of all profiles.
Add `-tree DIR` to select the project worktree. The summaries include
`settings`, `sources`, `inherited`, `effort_policy` and `guidance_advisory`.
Check `validation_error` when a profile needs launch-time flags. This
inspection runs no probes and omits account home paths.

The `effort_policy` object shows `enforced`, `ordered_levels`,
`minimum_effort` and `maximum_effort`. Profile checks and previews also
expose `minimum_effort`, `maximum_effort`, `guidance`, `effort_policy`
and `guidance_advisory`. Use `koryphos doctor -profile NAME`,
`koryphos profiles route` or `worker start` with `-dry-run` as appropriate.
Changing guidance, its applicability, or either bound changes
`route.preview_token`. Refresh and review the preview before starting with
`-route-token`.

## Select a profile by category

If a 0.1.1 manager still uses the shared user file, wait until you retire
it before adding `[categories]`. Version 0.1.1 rejects that table during
profile resolution, even when it uses a separate state directory.

Add `[categories]` to the user file, normally
`$HOME/.config/koryphos/config.toml`. When no global, category or phase
routing policy applies, a string keeps v0.2.0 single-profile selection,
including the legacy merge of user and project settings for the selected
profile. An applicable routing policy activates routed resolution even for
a string mapping and enforces trusted user-profile restrictions. A nonempty
array opts into routing in the listed order.

| Category value | Example | Resolution |
| --- | --- | --- |
| Profile name | `documentation = "engineer"` | Select one profile. |
| Profile array | `implementation = ["engineer", "oc-engineer"]` | Consider candidates in order, subject to policy and continuity checks. |
| Omitted | | Use `default` unless routing supplies a candidate list. |

The supported categories are `exploration`, `mechanical`, `implementation`,
`review`, `research` and `documentation`. The user file must define profiles
in routed lists, except for the built-in `default`.

### Set routing policy

Use `[routing]` for defaults, `[routing.<category>]` for a category and
`[routing.<category>.remediation]` or `[routing.<category>.review]` for its
phase overrides. The initial phase uses the category policy. For remediation
and review, Koryphos applies the phase profile mapping, if present, then the
shared phase table (`[routing.remediation]` or `[routing.review]`), then the
category's phase override. `[routing.review]` also serves as the policy for
the review category. Remediation has no category mapping of its own.

| Key | Values | Default |
| --- | --- | --- |
| `profiles` | Nonempty ordered array of unique user profile names. | Category mapping, global routing list if unmapped, or `["default"]`. |
| `max_attempts` | Positive integer launch budget. | `1` |
| `on_unavailable` | `stop`, `fallback` | `stop` |
| `on_startup_failure` | `stop`, `retry`, `fallback` | `stop` |
| `on_rate_limit` | `stop`, `fallback` | `stop` |
| `on_defect` | `stop`, `escalate` | `stop` |
| `on_review_escalation` | `stop`, `escalate` | `stop` |
| `escalate_to` | A supported category or `remediation`. | Omit to keep the category and enter the requested phase. |

Category mappings override the global candidate list. Category policy can
override the mapping. A phase clears the category's escalation target. It
also stops the inherited escalation that led to that phase unless the phase
specifies a destination or sets that outcome again.

Koryphos rejects unknown routing keys, categories and routed profiles,
duplicate profile names in a list, escalation self-edges and cycles. See
[example.toml](../example.toml) for user-file examples.

### Resolve launch settings

1. An explicit `-profile`, including `-profile default`, takes precedence and disables automatic substitution.
2. Otherwise, `-category` and the effective phase policy select the candidate list.
3. For each profile, Koryphos overlays user and project settings, then CLI launch flags, then `-worker-*` flags.
4. For routed launches, Koryphos checks the effective permissions and account against the trusted settings. Substitutions and phase changes also check continuity with the preceding settings.

Project `.koryphos.toml` rejects `[categories]` and `[routing]`. With routing,
it also rejects changes to a selected user profile's harness, model, effort,
speed, sandbox, mode, skill or workflow. Accounts and native profiles remain
user-only in configuration files. See [routing stops](operations.md#recover-a-routing-stop)
for evidence requirements and limits on substitution.

### Preview a route

```sh
koryphos profiles route -category documentation -tree .
koryphos worker start demo inspect -brief "$brief" -category documentation -dry-run
```

Use a run and absolute brief path from the [CLI example](examples.md#start-a-read-only-worker)
for the second command. Inspect `route.selected_profile`, `route.decisions`,
the effective settings and inherited fields. An eligible preview includes
`route.preview_token`. Pass it to start as `-route-token` with the same
worktree and routing inputs. Use the start preview for a replacement or a
session continuation. Use `profiles route -phase remediation` or
`-phase review` to inspect phase policy before preparing that start. A changed route requires a new preview.

Koryphos freezes a verifiable inherited Codex home binding in the routed
launch record and rechecks it before launch. The token binds the route
decision, including the resolved account home, without exposing the home.
A successful preview leaves login, human approval and session delivery to
live checks. Dry-run opens no terminal and reserves no slot.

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

Read the transport and profile checks. Confirm any relevant `unverified`
check in the harness. Profile checks return an `account_quota` object
alongside `checks`, with `scope: "account_quota"`.

| Probe result | `account_quota.status` |
| --- | --- |
| Antigravity returns recognized quota data from `agy --no-server usage --json`. | `ok` |
| The executable is missing, the harness has no supported probe, or Antigravity reports unsupported authentication or account. | `unavailable` |
| The Antigravity probe fails or returns an unrecognized payload. | `unverified` |

Read quota as account capacity. Attempt tokens, cached tokens and cost
require attempt-level evidence. For static setup evidence, see the
[engineering check](engineering.md#check-the-target). From an existing run,
use `worker start` with `-dry-run` and your intended flags to resolve settings,
check the brief, Git checkout and executable, and preview inherited fields.
Dry-run needs no cmux pane and reserves no slot. Login stays with the
harness. Routed preflight can check an explicitly selected Antigravity model.

## Native session support

| Harness | Cross-task session affinity |
| --- | --- |
| `codex` | Supported via `codex resume <SESSION_ID>`. Koryphos checks that the predecessor process and any other recorded Codex holders have exited. Without process identity, only an explicitly missing terminal clears the check; a legacy terminal reporting `exited` stays unverifiable. |
| `claude` | Supported via `claude --resume <SESSION_ID>`. |
| `opencode` | `harness_unsupported` |
| `opencode-native` | `harness_unsupported` |
| `antigravity` | `harness_unsupported` |

An unsupported harness or a live or unverifiable Codex session blocks
reuse. An eligible `-fallback-fresh` starts a separate native session.
See [session continuation](operations.md#continue-a-native-session) for
the full eligibility and recovery procedure.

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
