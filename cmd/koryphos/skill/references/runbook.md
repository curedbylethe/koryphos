# Operate a local run

## Start work

From a Git checkout with a commit, give the writer a separate worktree. Use an absolute path for the brief. See the [implementation brief](implementation-brief.md).
Choose an unused run ID, branch name and worktree path.

```sh
revision=$(git rev-parse --verify HEAD) &&
  git worktree add -b feat/parser ../parser "$revision" &&
  koryphos run create parser-run -limit 2 &&
  koryphos worker start parser-run parser -brief "$HOME/briefs/parser.md" -tree ../parser -dry-run &&
  git -C ../parser rev-parse --show-toplevel HEAD &&
  git -C ../parser branch --show-current
```

If any command fails, stop and resolve the failure before launching. After
the preview succeeds, check the worker settings and confirm that Git shows
the new `../parser` worktree, branch `feat/parser` and commit `$revision`.
Only then run the launch block.

```sh
koryphos worker start parser-run parser -brief "$HOME/briefs/parser.md" -tree ../parser
```

After a successful start, wait for the worker.

```sh
koryphos worker wait parser-run parser -timeout 60s
```

Choose the profile with `-profile`. Set an explicit `-pane` when running outside cmux. Start independent tasks in parallel only within capacity and with separate writer worktrees. Wait for dependent tasks to be accepted and check their commits are in the next worker's base. Use `-after` to record the dependencies. OpenCode and OpenCode Native profiles accept per-worker `model`, `effort`, and `sandbox`; Koryphos applies them through the harness's own configuration, and a requested model variant the harness does not offer fails at launch instead of falling back silently.

## Run a local check

Use a CLI that lists `command` in `koryphos -h`. From a trusted repository,
create or select a run and prepare a dedicated worktree on a local branch.
Confirm it is clean at the exact revision in that run's repository. In this
example `RUN` is the run ID, `DIR` is the absolute worktree root and `SHA`
is the full commit ID. Use an unused task ID and replace `PARENT` with the
full ID of the parent commit to check against.

```sh
koryphos command run RUN whitespace -tree DIR -revision SHA -timeout 10s \
  -authorize -- /usr/bin/git diff --check PARENT SHA
```

Review the executable, arguments and repository before authorizing execution. Koryphos passes the argv directly, with stdin closed
to input, a system `PATH`, `LC_ALL=C`, and private `HOME` and `TMPDIR`.
The program has the local user's permissions. Keep credentials out of argv
and artifacts.

Keep the command worktree free of all worker reservations, including readers.
A run has one command slot in addition to its worker slots. Check `result`
for child status, cleanup, Git evidence and private stream references.
Inspect the capture counts and truncation flags when present. An empty
stream artifact can have no summary. Use the available artifact references
to check the files. A missing reference leaves that stream's file evidence
unavailable. Each stream retains up to 1 MiB. A zero child exit can still
be followed by a failed checkout check. Preserve any changes for inspection.

After verifying a completed check and its current clean revision, use
`koryphos command accept RUN whitespace -revision SHA`. A dependent task
can use `-after whitespace` while that acceptance remains current. Keep the
worktree identity, branch, revision and accepted dependencies intact. Use
`status` and the diagnostic to investigate stale evidence.

An unresolved command retains its reservation. Check the supervisor, any
recorded process group and descendants. Only after independently verifying
they stopped, run `koryphos command recover RUN whitespace -confirm-stopped -reason "how I verified exit"`.
Recovery records failure and releases the reservation without signalling
processes. Preserve the reservation if exit is unknown. Use a new task ID
and explicit authorization for any new execution.

`koryphos analytics RUN` reads saved timing and coverage without reconciling
the run. Check missing and invalid samples before comparing worker estimates
with measured command durations. An unavailable value is unknown. Keep
the matching CLI for active runs and isolate newer command ledgers from
older binaries.

## Read the state

Use `koryphos worker inspect parser-run parser` to check the terminal. Retry a pending brief with send, the original brief file and no attempt flag. If submission is uncertain, reconcile the worker without replaying the brief. If delivery is submitted and the turn is `not_started`, check the terminal. Never resend. For a running turn, wait again. When Codex has a queued question, inspect the terminal and have a person answer it there. Then wait for the same turn.

For a new instruction, check that the previous brief was submitted and the turn is over. When the worker is idle, use the next attempt number and a text that differs from the earlier briefs.

```sh
koryphos worker send parser-run parser -next 2 -brief "$HOME/briefs/fix.md"
```

## Recover a run or worker

```sh
koryphos resume parser-run
koryphos status parser-run
```

Use the original state home and cmux instance. For each uncertain task, verify the terminal, worker and Git checkout against the ledger. If the terminal ID is missing, resume binds a single match by name, worktree and harness. Verify the recovered identity and pending state before sending the original brief. Keep reservations until you can account for the worker.

For a lost terminal, check whether the recorded process is still alive. If a brief was submitted but has yet to start, retire refuses at the prompt. Check that the worker is not working, close the tab and wait for the process to exit. The first retire can fail because the process lives for several more seconds after tab closure. If the terminal is gone and process identity is absent, independently verify the worker stopped before using `-confirm-stopped` with retire.

Inspect HEAD, the diff and untracked files before replacing a worker. Koryphos tracks only the harness process, so also check that no background command of the old worker still writes to the worktree. Use the [handoff template](handoff.md). Retire the old task, then start a new one with `-replaces` in the same worktree. Skip retirement for a reported task. Keep `-reviews` when you replace a reviewer. Use the new task ID in all later commands.

```sh
koryphos worker retire parser-run parser -reason "replace stopped worker"
koryphos worker start parser-run parser-new -replaces parser -tree ../parser -brief "$HOME/briefs/handoff.md"
```

## Record a response and review

```sh
koryphos worker result parser-run parser
koryphos worker report parser-run parser
```

Result waits up to five seconds for a response after a finished Codex or Claude Code turn. Use inspect for OpenCode and OpenCode Native screen text. For Antigravity, inspect the screen or check the native conversation. Verify the result against the actual work. Report can use a checked file via `-file`. After a verified exit, use `koryphos worker report RUN TASK -file FILE -confirm-stopped` for work the manager checked after an unfinished turn.

After the report, start the reviewer in the same worktree with read-only access. `-reviews` links it to the task.

```sh
koryphos worker start parser-run parser-review -reviews parser -tree ../parser -sandbox read-only -brief "$HOME/briefs/review.md"
```

Reuse the objective's existing rounds and decisions. See the [review brief](review-brief.md). Read the rounds, override reasons and accepted commit under `objectives` in status. Verify the report before accepting an exact commit.

```sh
koryphos worker review parser-run parser -revision "$reviewed_sha"
```
