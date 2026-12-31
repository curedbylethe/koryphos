# Koryphos

Koryphos helps coding agents and their operators supervise local workers in
visible cmux terminals. A run records worker attempts, local verification
commands and the revisions a manager accepts.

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

Koryphos supports macOS. See [configuration and compatibility](docs/configuration.md)
for other worker harnesses and [engineering tools](docs/engineering.md) for
the standard engineering environment.

## Try a worker in Codex

Open a trusted Git checkout on a branch with a commit and a `README.md`.
From the checkout in cmux, run `koryphos doctor -profile default` and check
the executable and login results. See [profile checks](docs/configuration.md#check-a-profile)
for entries marked `unverified`.

Start a new Codex session in that checkout and paste this instruction.

```text
$koryphos Start one read-only Codex worker. Ask it to summarize the setup
steps in README.md. Check its answer against the project files and report
any gaps. Leave project files unchanged.
```

Watch the worker in cmux and handle any trust or permission prompts there.

## Next steps

- [Run a worker from the CLI](docs/examples.md#start-a-read-only-worker)
- [Run and accept a local Git check](docs/examples.md#run-a-local-verification-command)
  with a build that lists `command` in `koryphos -h`
- [Configure deterministic routing](docs/configuration.md#select-a-profile-by-category)
- [Wait across a run](docs/operations.md#supervise-a-run) and [continue a session by choice](docs/operations.md#continue-a-native-session)
- [Record review dispositions](docs/operations.md#record-review-dispositions)
- [Check account quota](docs/configuration.md#check-a-profile) and [inspect engineering setup](docs/engineering.md#check-the-target) with read-only checks
- [Check a local build](docs/verification.md)

## License

Koryphos uses the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) and
[dependency notices](docs/LICENSES-AND-ATTRIBUTION.md).
