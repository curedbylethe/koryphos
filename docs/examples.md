# CLI examples

## Start a read-only worker

Run `koryphos --help` for the command list or `koryphos worker start --help`
for launch flags.

Open a local cmux terminal in a trusted Git checkout on a branch with a commit and a
`README.md`. This example assumes the built-in Codex profile. Use
[koryphos doctor](configuration.md#check-a-profile) if profile settings or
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
check [the saved state](operations.md#read-the-state) before continuing. If
start succeeds, wait for the turn to finish and read its response.

```sh
koryphos worker wait demo reader &&
koryphos worker result demo reader
```

If wait needs attention or times out, use the same state guide. After checking
the response, run `koryphos worker report demo reader` to save it as the report
and free the slot and worktree reservation. Close the idle worker tab when you
are done with it.

## Preview a route and wait across a run

Use the `demo` run and `$brief` from the read-only example before launching
`reader`. This example uses `jq` to read the token and cursor.

```sh
koryphos profiles route -category documentation -tree . -sandbox read-only
```

Check the selected profile, effective sandbox and route decisions.
Use the same inputs to launch after checking the start preview.

```sh
preview=$(koryphos worker start demo reader -category documentation -tree . \
  -sandbox read-only -brief "$brief" -dry-run)
printf '%s\n' "$preview"
```

```sh
token=$(printf '%s\n' "$preview" | jq -er '.route.preview_token') &&
  koryphos worker start demo reader -category documentation -tree . \
    -sandbox read-only -brief "$brief" -route-token "$token"
```

To observe the next change, read the current actions and then pass the
checkpoint to wait. If the current items already call for action, handle
them before waiting for a change.

```sh
page=$(koryphos run events demo)
printf '%s\n' "$page"
cursor=$(printf '%s\n' "$page" | jq -er '.cursor') &&
  koryphos run wait demo -any -since "$cursor" -timeout 2m
```

See [run-wide supervision](operations.md#supervise-a-run) for paging,
resets and exit codes.

## Continue a Codex session

Use the original `demo reader` from [the read-only example](#start-a-read-only-worker).
Verify its response, report it and close the idle worker's terminal.
Wait for the Codex process to exit. Continue within 30 minutes from the
same unchanged worktree and with the original profile settings.

```sh
next_brief=$(mktemp)
printf '%s\n' 'List prerequisites for the setup steps. Cite repository files and leave them unchanged.' > "$next_brief"
koryphos worker start demo reader-next -tree . -sandbox read-only \
  -resume-from reader -brief "$next_brief" -dry-run
```

If `session.mode` is `resumed`, launch with the same flags and omit
`-dry-run`. To allow a separate fresh session if reuse becomes ineligible,
preview and launch with `-fallback-fresh`.

```sh
koryphos worker start demo reader-next -tree . -sandbox read-only \
  -resume-from reader -fallback-fresh -brief "$next_brief" -dry-run
```

Inspect the mode and reason. If you approve that plan, omit `-dry-run`
and keep the same flags. Use one launch for the new task ID. Refer to
[session recovery](operations.md#continue-a-native-session) if reuse fails.

## Run a local verification command

Use a build that lists `command` and `analytics` in `koryphos -h`. From the
root of a trusted Git checkout, choose a commit with a parent whose patch
you want to check. This example uses `HEAD` and compares it with its first
parent. It creates a clean, attached worktree and a new run. Keep the
[state directory](operations.md#keep-the-run-ledger-private) outside the
execution worktree.

```sh
revision=$(/usr/bin/git rev-parse --verify HEAD) &&
  parent=$(/usr/bin/git rev-parse --verify HEAD^1) &&
  scratch=$(mktemp -d "${TMPDIR:-/tmp}/koryphos-check.XXXXXXXX") &&
  scratch=$(cd "$scratch" && pwd -P) &&
  run=${scratch##*/} &&
  tree="$scratch/worktree" &&
  /usr/bin/git worktree add -b "$run" "$tree" "$revision" &&
  koryphos run create "$run" -limit 1
```

If setup fails, stop. After setup succeeds, review the program, arguments
and newly created worktree before passing `-authorize`.
This authorizes one execution of the specified argument vector. The
program runs with your local permissions. See
[command requirements](operations.md#prepare-a-local-command) for the trust
boundary and checkout restrictions.

```sh
koryphos command run "$run" whitespace -tree "$tree" -revision "$revision" \
  -timeout 10s -authorize -- /usr/bin/git diff --check "$parent" "$revision"
```

On exit 0, `outcome.state` is `completed`. Check the result and follow the
available `stdout` and `stderr` artifact references. An empty file can have
no stream summary. A missing reference means the file evidence is unavailable.
On any failure, use [command recovery](operations.md#recover-a-command)
before continuing.
When you have verified the successful check and the worktree remains at
the same clean revision, accept it.

```sh
koryphos result "$run" whitespace
koryphos command accept "$run" whitespace -revision "$revision"
koryphos analytics "$run"
```

Acceptance sets `outcome.state` to `reviewed` and records `revision.accepted`.
Keep the checkout and branch in place while another task relies on the
accepted result. When the run no longer needs current acceptance, verify the
worktree is clean before removing it with Git. Keep the saved run as evidence.
See [analytics interpretation](operations.md#interpret-run-analytics).

## Supervise a change and review it

This example gives a Codex worker a separate worktree for a documentation change,
then asks a read-only worker to review the exact commit. Run the commands from a
trusted project checkout in cmux. Use the built-in Codex profile and choose
unused run, branch and worktree names.

### Give the writer a worktree

```sh
revision=$(git rev-parse --verify HEAD) &&
  git worktree add -b docs/setup-notes ../setup-notes "$revision" &&
  brief=$(mktemp) &&
  cat > "$brief" <<'BRIEF' &&
Add a short local setup troubleshooting section to README.md. Check the
documented commands against the project. Limit edits to README.md and make
a local commit. Report the commit SHA, checks you ran, and any limits.
BRIEF
  koryphos run create setup-notes -limit 1 &&
  koryphos worker start setup-notes writer -tree ../setup-notes -brief "$brief" -dry-run &&
  git -C ../setup-notes rev-parse --show-toplevel HEAD &&
  git -C ../setup-notes branch --show-current
```

If any command fails, stop and resolve the failure before launching. Check
that the preview resolves to Codex with `workspace-write` and confirm that
Git shows the new `../setup-notes` worktree, branch `docs/setup-notes` and
commit `$revision`. Only then run the launch block.

```sh
koryphos worker start setup-notes writer -tree ../setup-notes -brief "$brief"
```

After successful delivery, wait for the turn and read the stored answer.

```sh
koryphos worker wait setup-notes writer -timeout 2m &&
koryphos worker result setup-notes writer
```

If start or wait needs attention, or the timeout expires, use
[the state guide](operations.md#read-the-state). Check the worker's diff, status
and checks before saving the report. Reporting frees the worktree reservation
so a reviewer can use it.

```sh
git -C ../setup-notes status --short
git diff HEAD...docs/setup-notes
```

The diff compares the worker branch with its merge base in the manager
checkout. If the worker left changes uncommitted, inspect them separately
before accepting a revision. A candidate requires a clean checkout.

### Review and accept the exact commit

Read the writer's submitted commit and compare it to the worktree HEAD before
sending the reviewer the SHA.

```sh
reviewed_sha=$(git -C ../setup-notes rev-parse HEAD)
koryphos worker report setup-notes writer -revision "$reviewed_sha"
```

After the report succeeds, launch the independent reviewer.

```sh
review_brief=$(mktemp)
printf 'Review commit %s. Verify the setup steps against the repository. Report any reproducible issue with a file reference. Leave files unchanged.\n' "$reviewed_sha" > "$review_brief"
koryphos worker start setup-notes reviewer -reviews writer -tree ../setup-notes \
  -sandbox read-only -fresh-session -review-scope full -candidate "$reviewed_sha" \
  -brief "$review_brief"
```

After successful delivery, wait for the reviewer, inspect its answer and record
its report.

```sh
koryphos worker wait setup-notes reviewer -timeout 2m &&
koryphos worker result setup-notes reviewer
```

After checking the review response, run `koryphos worker report setup-notes reviewer`.
Choose one disposition for this full review. If the report and your own
checks confirm a defect, use a finding ID from your reviewed evidence.
This example assumes you confirmed a missing setup prerequisite.

```sh
koryphos worker review setup-notes writer -revision "$reviewed_sha" \
  -decision changes-requested -reviewer reviewer -scope full \
  -finding missing-prerequisite -reason "Setup omits a required prerequisite" \
  -op-id demo-full-changes
```

If the revision passes instead, record acceptance.

```sh
koryphos worker review setup-notes writer -revision "$reviewed_sha" \
  -decision accept -reviewer reviewer -scope full -op-id demo-full-accept
koryphos status setup-notes
```

Check the accepted commit under `objectives`. For remediation, publish a
new candidate before its targeted review. See
[bounded reviews](operations.md#run-bounded-reviews). If another task depends
on this change, use `-after writer` and prepare its worktree from a base that
contains the accepted commit.
