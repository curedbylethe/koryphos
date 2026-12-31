# Run operations

## Read the state

For agent workers, read the exit code with the saved task state, delivery (`terminal.dispatch`) and turn (`terminal.turn`). Exit codes 3 and 124 from worker commands include the task as JSON on stdout and the reason and next step on stderr. A dash means the column does not decide the action. For native commands, see
[command outcomes](#read-a-command-outcome).

| Exit code | Task state | Delivery | Turn | What happened | Next step |
| --- | --- | --- | --- | --- | --- |
| 0 | — | — | — | The command completed. A live start or send returns after delivery. | Use wait to check turn completion. |
| 1 | — | — | — | A command failed. | Read the diagnostic. Check saved state before retrying an action. |
| — | `reserved` | — | — | The run reserved a slot before launch. | Use resume and locate the worker before starting a replacement. |
| 0 or 124 | `active` | `pending` | `not_started` | The brief has not been submitted. Exit 124 means the deadline passed. | Once the worker is ready, use send with the original brief and no attempt flag. |
| 3 | `blocked` | `pending` | `not_started` | A dialog blocked delivery. | Have a person answer it in the terminal. Check that delivery is still pending, then send the original brief. |
| 3 | `blocked` | `submitted` | — | A dialog stopped progress on the existing attempt. | Have a person answer it in the terminal, then use wait. |
| 3 or — | `uncertain` | often `sending` or `submitted` | possibly unknown | Submission or terminal evidence could not be verified. | Never resend while the attempt is uncertain. Use inspect and resume to reconcile it. A brief whose submission stays unconfirmed must never be sent again. |
| 124 | `active` | `submitted` | `not_started` | The brief may be in the input box or waiting to start. | Inspect the terminal. Never resend this brief. |
| 124 | `active` | `submitted` | `running` | The turn was still running at the deadline. | Use wait again. Never resend this brief. |
| 0 | `active` | `submitted` | `finished` | Wait confirmed a later completion record or a receipt for this attempt. A task started by an older version has no start point, so its completion record can belong to an earlier turn. | Read the stored response, verify the work and record a report. |
| 3 | `active` | `submitted` | `error` or `ended` | The harness reported an error or the turn ended without proof of completion. | Inspect the work before reporting or giving a new instruction. |
| 3 or — | `failed` | `stopped` or prior delivery | — | Launch failed or the terminal exited. | Inspect the work. Use the verified-exit procedure or retire before replacement. |
| — | `reported` | — | — | The ledger has a report. The slot and worktree are free, and the task takes no more follow-ups. | Verify the work and review the exact commit when ready to accept it. |
| — | `reviewed` | — | — | A manager accepted a commit. | Check that the acceptance is current before using it as a dependency. |
| — | `stale` | — | — | Git or dependency evidence changed. | Reconcile the repository and dependencies. Keep the saved evidence and use a verified base. |
| — | `retired` | — | — | The task released its reservation without a report. | Preserve its worktree and use a new task ID for a replacement. |

Start and send check readiness for up to 60 seconds. A harness with no ready record or dialog may still be starting. A pre-typing refusal from cmux can leave delivery `pending`. A submitted brief, a brief that may be in the input box, or a brief with uncertain submission must never be sent again. Running another command in parallel never makes a second send safe.

Trust and permission dialogs require a person in the worker terminal. Koryphos and the manager must never answer them on their own.

## Take over a run

Use the original state home and cmux instance. Run these commands in order.

```sh
koryphos resume RUN
koryphos status RUN
```

Resume checks Git and cmux without launching workers or sending briefs.
For each uncertain task, compare the ledger to its terminal, harness and
checkout. Check workspace, pane, tab, terminal, worker name and worktree.
Use the state table after reconciliation. If a launch has no saved terminal
ID, keep its reservation until you can account for the worker.

## Recover an unconfirmed launch

On macOS, Koryphos requires a verified volume path for the worker checkout
and for native command launch. If the filesystem cannot supply that path,
launch stops before the worker or command starts.

If cmux created a worker but the launch timed out, run `koryphos resume RUN`.
It looks for the exact generated worker name, worktree and harness. With one
match it saves the terminal identity and leaves the original brief pending.
After confirming the terminal is ready and delivery is still `pending`, run
`koryphos worker send RUN TASK -brief FILE` with the original file.

With zero or multiple matches the task stays `uncertain`. Read the diagnostic
and check cmux before taking further action. Resume keeps existing terminal
bindings and skips retired tasks. Git checks run outside the run lock.
Koryphos discards stale evidence if the task changes during a check.

## Interpret a wait result

When the final terminal query fails transiently, wait uses the last known
outcome. It returns 3 for a task that needs attention, 0 for a finished turn
and 124 for a pending brief or a turn still waiting to finish.

If you start another turn manually after a stored answer and interrupt it,
wait reports `ended` and exits 3 when it observes work followed by idle without
completion. The same applies if resume observed the work before wait saw idle.
The stored answer remains available. Viewing an idle worker alone preserves
`finished`. Check the worktree before reporting after manual activity.

## Replace a worker with uncommitted work

Check the old worker's HEAD, diff and untracked files. Save the last instruction, remaining checks and review status using the [handoff template](../cmd/koryphos/skill/references/handoff.md). Preserve the files and use the same worktree.

```sh
koryphos worker retire RUN OLD -reason "replace stopped worker"
koryphos worker start RUN NEW -replaces OLD -tree DIR -brief FILE
```

Wait for retirement before starting the replacement. A reported task is already released, so start its replacement directly. For a predecessor in another run in the same repository, pass `-replaces RUN/TASK`. The ledger records the predecessor's HEAD and changed and untracked paths. One writer owns a worktree across all runs in the state directory. Read-only Codex workers and Claude Code workers in plan mode can share a worktree with each other. Koryphos decides access from the configured sandbox. It cannot see files that a worker's tools write outside Git's view, such as ignored caches.

## Recover a lost terminal

1. Run resume and check for moved tabs, a changed repository identity or denied cmux access. A missing terminal alone gives no proof of exit.
2. If the worker has a submitted brief that has yet to start, retirement at the prompt is refused. Close its tab first. If submission is unconfirmed, inspect the terminal and the checkout first, because the worker may already be changing files. Let a working turn finish and save its result. Close the tab only when the worker is not working or a person decided to interrupt it. Verify that you have the right tab before closing it.
3. Try retire. After closing a cmux tab, the harness process can live for several more seconds. If retire says the recorded process is still alive, wait and try retire again.
4. If there is no recorded terminal or the terminal is gone and the ledger has no process identity, verify the worker stopped yourself. Then record that confirmation with `koryphos worker retire RUN TASK -reason "verified worker stopped" -confirm-stopped`. If you cannot verify that it stopped, keep its reservation. For urgent work, use a separate worktree and a new task if the run has capacity.

Retire also accepts a verified exit, a recorded process that is gone, or a verified idle prompt or startup dialog with a pending brief or a turn that is over. Retire leaves the terminal and process alone. Koryphos tracks only the harness process. A command that the worker started in the background can outlive it and keep writing, so check for such processes before a new writer uses the worktree. After retiring a live worker, leave its prompt unused. For a retired or reported predecessor, use the [replacement procedure](#replace-a-worker-with-uncommitted-work).

## Handle a queued question in Codex

Use `koryphos worker inspect RUN TASK` when the task is blocked with kind `question`. Check the worker terminal even if cmux's row still looks busy. Ask a person to answer the question in that terminal. Use `koryphos worker wait RUN TASK` to continue checking the same turn. Keep any follow-up for a new attempt once the worker is idle and the current turn is over.

## Send a follow-up

Confirm that delivery was `submitted`, the previous turn is over and the worker is idle. Check its work and write a new instruction. The text must differ from every earlier brief of the task. To continue after an interruption, say so in the new brief. Use the saved attempt number plus one. For example, after attempt one run this command.

```sh
koryphos worker send RUN TASK -next 2 -brief FILE
```

Use send without `-next` only for the original brief when its delivery is still `pending`.

## Read and report a response

```sh
koryphos worker result RUN TASK
koryphos worker report RUN TASK
```

Result reads the stored final response as JSON. Use `-attempt N` to read an earlier attempt. For a finished Codex or Claude Code turn, result waits up to five seconds for the current response to arrive. Responses can be read after closing the terminal. Check the work before using report to save the current response. Use `-file FILE` to save a report you wrote after checking the work.

After terminal closure, a plain report requires a finished turn. After a verified exit, check the work yourself and use `koryphos worker report RUN TASK -file FILE -confirm-stopped` even if the turn did not finish. Use the lost-terminal procedure if the terminal is missing and exit could not be verified.

Codex response capture replaces the worker's `notify` setting and is subject to the operating system's argument size limit. Claude Code runs the receiver alongside its Stop hooks. For OpenCode, OpenCode Native, and Antigravity, use inspect to read the current screen or read the answer in the terminal. Screen text can be cut. For a lost Antigravity terminal, check the native conversation history if available. Save a checked response with `worker report RUN TASK -file FILE`. Keep screen text and stored responses private.

## Inspect attempt evidence

```sh
koryphos result RUN TASK
koryphos result RUN TASK -attempt 1
```

The first command reads the current attempt. The second selects the first
attempt even after a follow-up. Both read saved evidence without waiting
for a terminal. The version 1 JSON separates observed state, timing,
revision and private artifact references from `reported_claims`. A worker
can report success before a manager verifies it. Check the reviewed SHA
and current checkout before using the work. For a command, inspect the
[execution evidence](#read-a-command-outcome) in the same result schema.

`timing` records first observations in UTC. An elapsed interval is absent
when an endpoint is missing or the clock moved backward. A late receipt
can arrive after terminal completion. Older snapshots may lack the profile,
follow-up revision or timing evidence. An unavailable token count or cost
does not mean zero. Use `worker result` for the worker's original answer.
Keep output private because claims and artifact paths may be sensitive.

## Prepare a local command

Use `command run` for one authorized local verification step. It runs in
the calling CLI in the foreground and needs no cmux pane or worker profile.
Review the repository, its local Git configuration, the executable and every
argument. Pass `-authorize` only with authorization for that exact invocation.
The CLI supplies the argument vector after `--` directly to an absolute
executable. Quote arguments in the calling shell to preserve spaces and
literal characters. The vector can contain up to 1,024 entries including
the program. Arguments must be UTF-8 without NUL and fit in 64 KiB including
one separator byte per entry. An explicitly invoked shell, script or subprocess
can execute further actions under your permissions.

The child starts with stdin closed to input and only
`PATH=/usr/bin:/bin:/usr/sbin:/sbin`, `LC_ALL=C`, and private `HOME` and
`TMPDIR` pointing to the same temporary directory. Use a command that
works without your usual profile, tools or login. The minimal environment
and dedicated checkout provide no filesystem or network confinement. Keep
secrets out of arguments and output.

Pass an absolute worktree root from the run's repository with an attached
local branch, a clean index and working tree, and the full lowercase
commit ID at HEAD. Set an execution timeout from `1ms` to `1h`. Setup and
finalization can extend the time before the CLI returns. If you pass
`-after`, each named task must be in the same run with current accepted
evidence. The requested revision must contain those accepted commits.

Each run has one command slot in addition to the worker slots controlled
by `run create -limit`. The command exclusively reserves its worktree,
including against read-only workers in other runs under the same state
home. Koryphos tracks the directory by device and inode as well as by path,
so aliases and moves can still conflict. Keep the directory, branch and
repository identity stable through execution, acceptance and dependent use.
Use a dedicated worktree and coordinate any processes outside the ledger.

## Read a command outcome

`command run` saves a reservation before launch. The task starts as
`uncertain` and becomes `active` when the supervisor records the process.
Use the diagnostic and `koryphos result RUN TASK` to inspect the saved
attempt. `status RUN` also shows the task and any recorded process ID.

| CLI exit | Meaning |
| --- | --- |
| 0 | Run completed successfully. The result still needs explicit acceptance. |
| 1 | CLI error, such as invalid input, refused admission or failure to save or read evidence. Check for an existing reservation. |
| 3 | Saved execution failure or unresolved execution. Inspect `outcome.state`, `command.failure_class` and `command.cleanup`. |
| 124 | Saved execution deadline failure. Check whether cleanup is confirmed. |
| 130 | Saved execution cancellation, such as an interrupt. Check whether cleanup is confirmed. |

For exits 3, 124 and 130 with saved evidence, stdout contains the result
JSON and stderr carries the diagnostic. Read the child exit status in
`command.exit_code` or the signal number in `command.signal` when present.
A child that exits 124 yields an execution failure (`exit`) and CLI exit 3.

The private run directory holds the authorized argv and captured streams.
Look for `stdout` and `stderr` references in `artifacts` in the result JSON.
When present, `command.stdout` and `command.stderr` summarize `bytes`,
`retained` and `truncated` for each stream. An empty artifact file can have
no stream summary. If a reference is missing, file evidence for that stream
is unavailable.
Each file retains up to the first 1 MiB. Byte counts describe the bytes
collected. A pipe that fails to close can leave capture incomplete. Inspect
the files privately before relying on output, especially when it is truncated.
The argv file is kept separately from the result.

A `completed` result requires child exit 0, confirmed cleanup and matching
clean `git_before` and `git_after` evidence. Once execution resolves as
`completed` or `failed`, the slot and worktree reservation are released.
To accept a completed check, inspect its evidence and run
`koryphos command accept RUN TASK -revision SHA` with the exact commit ID.
Acceptance rechecks worktree ownership, identity, clean Git state and
dependencies. A reviewed command can satisfy `-after` while that evidence
remains current. Reconciliation can mark the result and dependent evidence
stale. A failed or recovered command cannot be accepted.

Clean Git snapshots cover the state visible to Git at the probes. Ignored
files, transient changes and effects outside the worktree can escape that
evidence. Command acceptance records the verification result. The manager
still reviews the change under the [objective review rules](#run-bounded-reviews).

## Recover a command

1. Use the original state home. Read `status`, the diagnostic and the saved
   `result`. If a supervisor still owns the task, let it finish or interrupt
   the foreground invocation where authorized. The supervisor cleans up its
   process group and tries to drain both output pipes. Descendants can leave
   that group. A missing PID or an unavailable result leaves execution unknown.
2. For an unresolved reservation, independently verify that the command
   and all descendants have stopped. Then run
   `koryphos command recover RUN TASK -confirm-stopped -reason "how I verified exit"`.
   Recovery refuses an active supervisor lock or a recorded process group
   that still exists or cannot be verified. It records `failed` with
   `operator_confirmed` cleanup and releases the reservation. It sends
   no signals and restores no files. The supervisor attempts to remove its
   temporary environment after process and pipe cleanup. An interrupted or
   unresolved execution can leave that directory and orphan files behind.
   Preserve them until you have reconciled the run.
3. If you cannot verify exit, retain the reservation and preserve evidence.
   If a new check is needed after resolution, inspect and preserve any
   changed files, verify the intended clean checkout and dependencies, and
   authorize a new invocation with a new task ID. A saved task is never
   replayed. `resume` checks saved evidence but cannot recover an unresolved
   command reservation.

### Troubleshoot command evidence

- **Checkout refused.** Check the worktree root, attached branch, exact HEAD
  and staged, unstaged and unignored untracked files. Command probes also
  reject replacement refs, configured filters or promisor remotes, and
  submodule, skip-worktree or assume-unchanged index entries. On macOS,
  launch requires a verified volume path. Use a supported checkout and
  preserve the original evidence.
- **Slot or identity refused.** Check the holding task and its run. A legacy
  active worker without persistent directory identity in the same repository
  can block command admission. Resolve the holder through its own lifecycle.
  A different state home cannot account for reservations in the original one.
- **Zero child exit but failed command.** Check `git_after`, `failure_class`
  and cleanup. A dirty checkout or failed Git or dependency check can cause
  `postflight`. Artifact publication can also fail. Preserve the result and
  investigate before authorizing another check.
- **Acceptance or dependency refused.** Verify the current worktree, branch,
  revision, cleanliness and previously accepted dependencies. A removed or
  moved worktree or branch can invalidate the saved result. Use fresh,
  explicitly accepted evidence when the old result is stale.

## Interpret run analytics

Run `koryphos analytics RUN` to read one saved ledger snapshot as
`schema_version: 1` JSON. It reads no artifact contents and performs no
reconciliation. It exports the run ID and available profile and harness
identifiers, so review those identifiers before sharing the summary.

| Field | What it summarizes |
| --- | --- |
| `creation_to_last_update` | Wall time between the ledger's saved creation and update timestamps. |
| `workers.execution` | Estimated time from observed delivery to saved finished turn. If there is no completion observation, the first response receipt can supply the end. Delivery proved only by a receipt has no usable start. |
| `verification.execution` | Measured command elapsed time from the supervisor, including its process cleanup. It can include failed executions with recorded elapsed time. |
| `execution` | Combined worker estimates and measured command spans. |
| `workers` | Also includes `reservation_to_dispatch`, `dispatch_to_delivery`, `report_to_acceptance`, `turn_end_to_follow_up_reservation` and counts for `review_rounds_used`, `follow_ups` and `replacements`. |
| `verification` | Also includes `start_to_finalized` and `finalized_to_acceptance`. Finalization covers work after the measured execution. |
| `groups` | Worker summaries by recorded profile and harness. An omitted dimension is unknown. The current attempt can fall back to the saved terminal harness. The configured harness can also supply a fallback. |
| `worker_utilization` | Observed worker duration divided by available worker slot time. The denominator is the positive ledger window times `run_limit`, exposed as `available_slot_ms`. Command time is excluded. |

Read `samples`, `missing` and `invalid` alongside `sum_ms`. Missing timing
endpoints, including legacy gaps, reduce coverage. A reversed wall span
counts as invalid. `null` can indicate no usable samples or an unrepresentable
aggregate. Zero is a numeric summary of usable timing. Worker counts describe saved attempts
in this run. Use `status` for objective review budgets across runs.

Execution summaries label their `elapsed_basis` and `overlap_basis`.
`sum_ms` adds durations, `union_ms` counts overlapping time once and
`peak_concurrency` is the maximum number of overlapping observed intervals.
Overlap uses estimated half-open UTC wall intervals. Command intervals
project the measured elapsed time from the saved start timestamp. Estimates
depend on observation timing and the wall clock.

Read `worker_utilization.intervals_outside_window` before using
`observed_fraction`. The fraction is `null` when usable worker timing or a
positive denominator is unavailable, or a worker interval falls outside
the ledger window. Partial coverage and gaps between saved updates limit
comparisons. The fraction describes observed execution, with reservation time
and command capacity outside its scope.

`dependency_wait`, `first_pass_acceptance`, and `usage.tokens`,
`usage.cached_tokens` and `usage.cost` are `"unavailable"`. The snapshot
supports comparisons of observed timing and coverage. It cannot establish
total model use, cost, live load or a causal performance improvement.

## Run bounded reviews

Report the implementation first, so that its worktree is free for the reviewer. Start the reviewer in that worktree with read-only access.

```sh
koryphos worker start RUN REVIEWER -reviews TASK -tree DIR -sandbox read-only -brief FILE
```

Without `-tree` the reviewer starts in your present checkout. `-sandbox read-only` is for Codex. Use `-sandbox plan` for Claude Code. To replace a reviewer, add `-replaces OLD` and keep `-reviews TASK`. `-reviews` always names a task in the same run. If the implementation also moved to a new run, name its replacement there. Further work on a reported task needs a new task with `-replaces TASK`.

Give the reviewer the exact commit, acceptance criteria and in-scope sources of input. Use the [review brief](../cmd/koryphos/skill/references/review-brief.md) for the full review and targeted rounds.

The budget is one full review and up to two targeted reviews per objective. A replacement, new reviewer or new commit carries the same budget. Each reviewer start or follow-up uses a round. A reviewer that fails or retires without reporting frees its latest round. Use `koryphos status RUN` to read `objectives`, including rounds, any override reasons and the accepted commit. If `objectives_error` appears instead, another run in the state directory could not be read. Repair or restore that run before you rely on the rounds. If `current` is false, acceptance is out of date. Read `current_error` if Git could not verify it.

The manager decides on each finding before remediation. Give targeted reviewers the original findings, the fix diff, affected behavior, criteria and earlier decisions. If a second finding has the same root cause, change the rule behind both findings. If real blockers remain at the budget, keep the verdict at changes required. Simplify the change, narrow scope or escalate. Record a reason with `-over-budget` on a reviewer start or follow-up for any extra round.

Using the budget never approves work. Verify the report, Git state and full commit SHA before running `koryphos worker review RUN TASK -revision SHA`. Check uncommitted work separately. A moved reviewed branch can invalidate dependent evidence.

### Review in a read-only sandbox

Give the reviewer the manager's gate results for the exact commit. Ask it to inspect the diff and source and return its report as its final message. Tests that write caches and commands that write reports can fail in a read-only sandbox. Reads through external tools that need network access or a cache may ask for permission. Leave all permission dialogs to a person.

## Keep the run ledger private

The ledger and briefs live in `$XDG_STATE_HOME/koryphos/RUN` or `~/.local/state/koryphos/RUN`. Keep them outside the checkout. The ledger records the Git repository, worktrees, task state, brief paths, terminal identity, report and reviewed commit. Keep old run directories while their objectives are open so review rounds remain visible. Leave the ledger files to Koryphos. Preserve orphan files after a crash until the run is reconciled.

Use the matching CLI for active runs. Newer builds can read older snapshots
with missing evidence. Older binaries may discard newer fields or reject a
command ledger while scanning other runs. Follow the
[upgrade and state isolation procedure](engineering.md#upgrade-repair-or-remove)
before mixing versions.
