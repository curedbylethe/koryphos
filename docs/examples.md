# Supervise a change and review it

This example gives a Codex worker a separate worktree for a documentation change,
then asks a read-only worker to review the exact commit. Run the commands from a
trusted project checkout in cmux. Use the built-in Codex profile and choose
unused run, branch and worktree names.

## Give the writer a worktree

```sh
git worktree add -b docs/setup-notes ../setup-notes HEAD
brief=$(mktemp)
cat > "$brief" <<'BRIEF'
Add a short local setup troubleshooting section to README.md. Check the
documented commands against the project. Limit edits to README.md and make
a local commit. Report the commit SHA, checks you ran, and any limits.
BRIEF
koryphos run create setup-notes -limit 1
koryphos worker start setup-notes writer -tree ../setup-notes -brief "$brief" -dry-run
```

Check that the preview resolves to Codex with `workspace-write`. Then launch.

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
before accepting a revision. When you have verified the work, run
`koryphos worker report setup-notes writer`.

## Review and accept the exact commit

Read the writer's submitted commit and compare it to the worktree HEAD before
sending the reviewer the SHA.

```sh
reviewed_sha=$(git -C ../setup-notes rev-parse HEAD)
review_brief=$(mktemp)
printf 'Review commit %s. Verify the setup steps against the repository. Report any reproducible issue with a file reference. Leave files unchanged.\n' "$reviewed_sha" > "$review_brief"
koryphos worker start setup-notes reviewer -reviews writer -tree ../setup-notes -sandbox read-only -brief "$review_brief"
```

After successful delivery, wait for the reviewer, inspect its answer and record
its report.

```sh
koryphos worker wait setup-notes reviewer -timeout 2m &&
koryphos worker result setup-notes reviewer
```

After checking the review response, run `koryphos worker report setup-notes reviewer`.
If the revision passes review and your own checks, record the acceptance.

```sh
koryphos worker review setup-notes writer -revision "$reviewed_sha"
koryphos status setup-notes
```

Check the accepted commit under `objectives`. For findings that require changes,
see [bounded reviews](operations.md#run-bounded-reviews). If another task depends
on this change, use `-after writer` and prepare its worktree from a base that
contains the accepted commit.
