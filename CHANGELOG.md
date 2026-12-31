# Changelog

## [Unreleased]

## [0.3.1] - 2026-12-31

No user-facing changes recorded.

## [0.3.0] - 2026-12-31

### Added

- - Add opt-in user-only `[routing]` policies, ordered `[categories]` profile arrays, `koryphos profiles route`, and `-route-token` launch previews with strict explicit-profile precedence, bounded escalation, permission and inherited Codex account-binding checks, and a 10-outcome escalation taxonomy. - Add opt-in `-resume-from [RUN/]TASK` and `-fallback-fresh` native session affinity for `codex` and `claude` (with capability-gated `harness_unsupported` for `opencode`, `opencode-native`, and `antigravity`), a two-continuation lineage limit, a 30-minute idle TTL, hard independent review isolation (`review_isolation`), private session ID redaction across CLI output and attribution prose, and cross-run Codex single-process conversation lock checks. - Add daemon-free `koryphos run events RUN [-since CURSOR] [-limit N]` and `koryphos run wait RUN [-any] [-since CURSOR] [-timeout DURATION]` with stable cursor paging, explicit reset reasons, compact redacted event envelopes, deterministic next-action hints, and exit codes `0`, `1`, `3`, `124`, and `130`. - Add explicit review dispositions (`worker report -revision`, `worker start`/`send -next`, `worker review -decision accept|changes-requested|inconclusive|escalate|exception`), idempotent operation replay, post-acceptance drift status, objective-level review budgets across replacements, `-confirm-stopped` delivery-uncertainty preservation, and `first_pass_acceptance` analytics. - Keep interactive attempt `tokens`, `cached_tokens`, and `cost` explicitly `"unavailable"` across all five interactive harnesses and separate read-only `account_quota` reporting in `koryphos doctor -profile`. - Extend `koryphos doctor -engineering -profile NAME` to inspect the profile-scoped Codex home, flag `AGENTS.override.md` shadowing, and explicitly report `runtime_probed: false` without activating Headroom or duplicating upstream installers. - Update the documentation, `example.toml`, and embedded manager skill references (keeping `SKILL.md` concise at 34 lines). ([#44](https://github.com/curedbylethe/koryphos/pull/44)) by @curedbylethe
- **Migration:** - Keep existing managers on their matching configuration while running alongside this build. Older managers cannot decode category profile arrays or `[routing]` tables; wait to add those keys to a shared user configuration until v0.1.1 and v0.2.0 managers using that file are retired. - For `codex`, close the prior session process before cross-task `-resume-from`, or pass `-fallback-fresh` to start a fresh conversation when the predecessor holds the session lock or cannot be verified. Closes #38 Closes #39 Closes #40 Closes #41 Closes #42 Closes #43

## [0.2.0] - 2026-12-31

### Added

- Run verification commands without an agent, inspect attempt results and timing, select profiles by category, and check the engineering setup. ([#36](https://github.com/curedbylethe/koryphos/pull/36)) by @curedbylethe
- **Migration:** Keep the original CLI available for active runs. Use the new CLI for runs with command tasks. Older versions can discard new evidence when saving a ledger. Isolate trial state and defer shared category settings until 0.1.1 managers are retired. [v020.eng.html](https://github.com/user-attachments/files/37034399/v020.eng.html)

## [0.1.1] - 2026-12-30

### Other Changes

- The README walks new users through macOS installation, shared manager skill setup, and a first read-only task. Both install examples link Claude Code to the same skill used by Codex and OpenCode. Detailed CLI examples and troubleshooting now live under `docs/`. ([#27](https://github.com/curedbylethe/koryphos/pull/27)) by @curedbylethe
- OpenCode and OpenCode Native are now first-class harnesses. Profiles for both can set `model`, `effort`, and `sandbox` per worker, so an engineer and an independent reviewer can run on different models with different permissions. Release preparation also moves to PR mode: the Release Prep workflow opens a reviewed pull request with the version and changelog changes, and merging it creates the tag for the existing Release workflow. ([#29](https://github.com/curedbylethe/koryphos/pull/29)) by @curedbylethe

## [0.1.0] - 2026-12-29

### Added

- support Antigravity CLI workers ([#25](https://github.com/curedbylethe/koryphos/pull/25)) by @curedbylethe

### Other Changes

- Initialize the local Go module for cmux orchestration (`5521194`) by Parsa
- License Koryphos under Apache 2.0 (`3fd442a`) by Parsa
- Koryphos lets a manager coordinate coding agents in visible local cmux Nightly terminals on macOS. This PR adds the Go CLI, named TOML profiles, a durable run ledger, an embedded manager skill, operational documentation and CI. ([#1](https://github.com/curedbylethe/koryphos/pull/1)) by @curedbylethe
- Show exact worker settings and check them without inference ([#10](https://github.com/curedbylethe/koryphos/pull/10)) by @curedbylethe
- Read harness states, track turns and honor wait deadlines ([#11](https://github.com/curedbylethe/koryphos/pull/11)) by @curedbylethe
- Give each worktree one writer and retire lost workers ([#12](https://github.com/curedbylethe/koryphos/pull/12)) by @curedbylethe
- Count review rounds for each objective ([#13](https://github.com/curedbylethe/koryphos/pull/13)) by @curedbylethe
- Store the complete final answer of each worker turn ([#14](https://github.com/curedbylethe/koryphos/pull/14)) by @curedbylethe
- Add command help and guidance for supervision, recovery and reviews ([#15](https://github.com/curedbylethe/koryphos/pull/15)) by @curedbylethe
- Show the cmux error when a launch returns no terminal identity ([#23](https://github.com/curedbylethe/koryphos/pull/23)) by @Phoenix0531-sudo
- Install and supervise local workers on macOS with a guided quickstart, examples and recovery instructions. The release workflow builds Apple Silicon and Intel archives, publishes checksums and proposes a Homebrew source formula update. ([#26](https://github.com/curedbylethe/koryphos/pull/26)) by @curedbylethe

### Notes

- Launch and supervise local cmux workers with named Codex, Claude Code, OpenCode and Antigravity CLI profiles.
- Check command flags and defaults with `-h` or `--help`. Check profiles before launch with doctor and dry runs.
- Resume saved runs, inspect delivery and turn state, and replace workers while keeping their worktrees.
- Read stored Codex and Claude Code responses by attempt and use them as task reports.
- Track review rounds, override reasons and accepted commits by objective across worker replacements.
- Install the manager skill with a runbook and templates for briefs, reviews and handoffs.
