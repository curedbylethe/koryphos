# Koryphos

Koryphos lets your coding agent delegate tasks to other agents in visible cmux
terminals. You can watch each worker, check its answer, and pick up the run
later with a different agent.

## Install

### macOS (Apple silicon and Intel)

Start cmux Nightly with local automation enabled. You need Git with
`git show-ref --exists` support. This example uses Codex CLI as both the
manager and the worker. Install `codex` on your `PATH` and sign in.

Run one block in a cmux terminal to install Koryphos and the manager skill
for Codex, OpenCode, and Claude Code. Claude Code uses a symlink to the
shared skill. If you already installed the skill, [add just the Claude Code link](docs/configuration.md#install-the-manager-skill).

**Homebrew**

```sh
brew install curedbylethe/tap/koryphos &&
  "$(brew --prefix curedbylethe/tap/koryphos)/bin/koryphos" skill install "$HOME/.agents/skills/koryphos" &&
  mkdir -p "$HOME/.claude/skills" &&
    ln -s "$HOME/.agents/skills/koryphos" "$HOME/.claude/skills/"
```

**Go 1.24 or newer**

```sh
go install github.com/curedbylethe/koryphos/cmd/koryphos@latest &&
  gobin=$(go env GOBIN) &&
  "${gobin:-$(go env GOPATH)/bin}/koryphos" skill install "$HOME/.agents/skills/koryphos" &&
  mkdir -p "$HOME/.claude/skills" &&
    ln -s "$HOME/.agents/skills/koryphos" "$HOME/.claude/skills/"
```

If your shell cannot find `koryphos`, [add Go’s binary directory to your PATH](docs/configuration.md#install-with-go).

Next, [set up the standard engineering tools](docs/engineering.md).
Preview the changes before applying them. Headroom changes where model
requests go.

### Linux and Windows

Koryphos requires cmux Nightly on macOS. It does not support Linux or Windows.

## Configure your workers

Open a trusted Git project on a branch with at least one commit and a
`README.md`. Create or edit `.koryphos.toml` at the project root.

```toml
[profiles.reader]
harness = "codex"
sandbox = "read-only"
placement = "right"
```

The `reader` profile opens a read-only Codex worker in a pane on the right.
If you also use Claude Code, you can add a second profile to the same file.

```toml
[profiles.reviewer]
harness = "claude"
sandbox = "plan"
placement = "tab"
```

OpenCode and OpenCode Native workers also accept per-worker `model`,
`effort`, and `sandbox` settings:

```toml
[profiles.oc-reviewer]
harness = "opencode-native"
model = "opencode-go/deepseek-v4.1-flash"
effort = "max"
sandbox = "read-only"
```

See [permissions](docs/configuration.md#permissions) for how Koryphos applies
these settings and where OpenCode's enforcement stops.

From the project root, check the `reader` profile.

```sh
koryphos doctor -profile reader
```

Look for `ok` on the executable and login checks. The model, effort, and speed
can show `unverified` when Codex supplies the defaults.
See [profile checks](docs/configuration.md#check-a-profile) for details.

## Try the skill in Codex

Start a new Codex session in the same project. Paste this into Codex.

```text
$koryphos Start one worker with the reader profile. Ask it to list the
setup steps in README.md. Compare those steps with the project files
and flag any missing prerequisites. Leave all project files unchanged.
```

Watch the worker in the right pane. Answer any trust or permission prompts
there. The manager should return the setup steps and flag any gaps.

## Learn more

- [Configure profiles, permissions, and other agents](docs/configuration.md)
- [Select a profile by category](docs/configuration.md#select-a-profile-by-category)
- [Inspect attempt evidence](docs/operations.md#inspect-attempt-evidence)
- [Run a worker from the CLI](docs/examples.md#start-a-read-only-worker)
- [Supervise a change and review it](docs/examples.md#supervise-a-change-and-review-it)
- [Resume a run or recover a worker](docs/operations.md)
- [Check a local build](docs/verification.md)

## License

Koryphos uses the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) and
[dependency notices](docs/LICENSES-AND-ATTRIBUTION.md).
