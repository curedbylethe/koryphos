# Changelog

## [Unreleased]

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
