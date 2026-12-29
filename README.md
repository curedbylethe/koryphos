# Koryphos

Koryphos lets you or a coding agent supervise local workers in visible cmux
terminals on macOS. It saves briefs, delivery state, reports and review decisions
so another manager can take over a run.

## Install

You need macOS, Git with `git show-ref --exists`, and cmux Nightly running with
local automation access. Install and sign in to a worker CLI on your `PATH`.
The quickstart uses Codex. See [Compatibility](docs/configuration.md#compatibility)
for other harnesses and the cmux Nightly CLI path.

### Go

With Go 1.24 or newer, install the first release once the `v0.1.0` tag is public.

```sh
go install github.com/curedbylethe/koryphos/cmd/koryphos@v0.1.0
```

From an existing checkout, run `go install ./cmd/koryphos` at the repository root
to install that revision. If the shell cannot find the command, add the Go
binary directory to your `PATH` for this session.

```sh
gobin=$(go env GOBIN)
export PATH="${gobin:-$(go env GOPATH)/bin}:$PATH"
koryphos version
koryphos doctor
```

### Homebrew

Once the [Homebrew tap](https://github.com/curedbylethe/homebrew-tap) publishes the formula for v0.1.0, run

```sh
brew install curedbylethe/tap/koryphos
koryphos version
koryphos doctor
```

The formula builds from source with Go when no bottle is available.
The macOS archives on GitHub are not notarized. If Gatekeeper blocks a
downloaded binary, use Homebrew or Go.

## Start a read-only worker

Open a local cmux terminal in a trusted Git checkout with a commit and a
`README.md`. This example assumes the built-in Codex profile. Use
[koryphos doctor](docs/configuration.md#check-a-profile) if profile settings or
login need checking. A run groups worker tasks in one repository. Choose a new
run ID if `demo` is already in use. The brief file contains the instruction
that Koryphos sends to the worker. Keep the file until the brief is delivered.

```sh
brief=$(mktemp)
printf '%s\n' 'Read README.md and summarize the setup. Leave all files unchanged.' > "$brief"
koryphos run create demo -limit 1
koryphos worker start demo reader -brief "$brief" -sandbox read-only -dry-run
```

Check that the preview reports `codex` and `read-only`, then launch.

```sh
koryphos worker start demo reader -brief "$brief" -sandbox read-only
```

A successful start submits the brief. If start needs attention or times out,
check [the saved state](docs/operations.md#read-the-state) before continuing. If
start succeeds, wait for the turn to finish and read its response.

```sh
koryphos worker wait demo reader &&
koryphos worker result demo reader
```

If wait needs attention or times out, use the same state guide. After checking
the response, run `koryphos worker report demo reader` to save it as the report
and free the slot and worktree reservation. Close the idle worker tab when you
are done with it.

## Next steps

- [Install the manager skill and configure worker profiles](docs/configuration.md).
- [Supervise a change and review it in a separate worker](docs/examples.md).
- [Read run state, take over a run, and recover a worker](docs/operations.md).
- [Check a local build](docs/verification.md).
- Run `koryphos --help` for the command list or `koryphos worker start --help` for launch flags.

## Credits and license

Thanks to [@Phoenix0531-sudo](https://github.com/curedbylethe/koryphos/pull/23)
for preserving cmux diagnostics when a launch returns no terminal identity.

Koryphos uses the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) and
[dependency notices](docs/LICENSES-AND-ATTRIBUTION.md).
