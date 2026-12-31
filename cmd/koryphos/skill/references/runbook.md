# Operate a local run

## Start work

From a Git checkout with a commit, give the writer a separate worktree. Use an absolute path for the brief. See the [implementation brief](implementation-brief.md).
Before previewing routes, use `koryphos profiles list -details` to inspect
configured profile guidance and effort restrictions without running probes.
See [economical execution](economical-execution.md) for profile selection
and verification ownership.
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

For category routing, first use `koryphos profiles route -category implementation -tree ../parser`.
On the actual start preview, pass the intended brief, category, worktree and
any replacement flags. Inspect the ordered candidates, decisions, effective
settings and `route.preview_token`. Pass that value with `-route-token` on
the matching live start. Refresh the preview if the decision changes.
Use `-profile` to select one profile and disable automatic substitution.
Set an explicit `-pane` outside cmux. For dependent tasks, use `-after`
and check that the accepted revisions are in the next worker's base.

## Watch a run

```sh
koryphos run events parser-run
koryphos run wait parser-run -any -timeout 60s
```

Read `items` for current actions, `events` for committed changes and
`hints` for the next action. Pass `-since CURSOR` after processing a batch.
If `has_more` is true, read the next page with `koryphos run events parser-run -since CURSOR`.
On `reset: true`, rebuild the action list from the current items, read
`reset_reason`, and save the returned cursor. After manager replacement,
use the same state home and cmux instance. Use `resume` and resume reading
from the saved cursor or bootstrap from current items.

Run wait returns 0 for a batch, 124 with the current envelope at a deadline,
130 on interruption, and 1 on CLI error. Attention can appear in a
successful batch. Use `worker wait` for a single task. On worker exit 3 or
124, read the saved task and diagnostic. On command execution failure,
read the result.

## Reassess pending work

When a completed investigation, implementation, review or experiment changes
an assumption, identify the pending tasks that depended on it. Narrow,
consolidate, reorder or defer those tasks as the evidence warrants. Keep
the objective and acceptance criteria, record consequential decisions and
ask the user about material changes to the outcome or authorization.
See [evidence-driven replanning](economical-execution.md#reassess-pending-work-when-evidence-changes).

## Recover a routing stop

Read the saved route decisions and predecessor evidence. Policy can skip
confirmed preflight unavailability or retry or fall back after verified
pre-delivery startup failure. Rate-limit fallback requires stopped and
reconciled execution, verified unchanged quota scope, and an elapsed
cooldown attested with `-cooldown-until`. Keep permissions and account
scope intact. If inherited Codex continuity is unverified or the binding
changed, confirm the intended account and refresh the preview.

Use a new bounded brief for confirmed defect or review escalation. Start
with `-replaces`, the policy-approved `-phase remediation` or
`-phase review`, `-cause confirmed_defect` or `-cause review_escalation`,
and `-because` with recorded evidence. Keep `-reviews` for a review
transition. After interruption, use `resume` and `status` to check the
predecessor and any claimed successor. Reconcile a claim in place.
Uncertain delivery blocks replay. Use `-reconcile-delivery` only with
evidence that resolves an unresolved routed brief.

## Continue a native session

Start fresh by default. For Codex or Claude Code, use
`worker start RUN NEW -resume-from [RUN/]TASK` with the matching worktree
and settings. Verify a quiescent reported or retired predecessor, a saved
session receipt, the same worktree identity, branch, checkpoint, role and
account. Use a brief distinct across the lineage after trimming outer
whitespace. The lineage allows two continuations and a 30-minute idle
limit. Preview the actual start and inspect `session.mode` and its reason.

If follow-up fixes are likely, keep the worker's revision unchanged until
remediation completes or the eligible successor takes over at that
checkpoint. This preserves the revision check for continuation. Review
acceptance still requires a clean, published commit.

A reported Codex task can still hold its native session. Close the prior
session and wait for process exit. Koryphos checks other recorded holders
across runs. Without a recorded process identity, only an explicitly missing
terminal clears the lock check; a legacy terminal reporting `exited` stays
unverifiable. For `session_missing`, check the receipt,
predecessor state and live holders. If the lock is live or unverifiable,
`-fallback-fresh` can start a separate conversation before any uncertain
delivery. Review work always starts fresh. `review_isolation` rejects
reuse even with fallback. Keep native IDs and raw receipts private.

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
with measured command durations. Read `first_pass_acceptance` with its
denominator, unknown and excluded counts. An initial candidate needs a
conclusive full disposition before remediation or another candidate to
count. Review `attribution` for recorded outcomes and retries. All five
interactive harnesses leave attempt tokens, cached tokens and cost
unavailable. Profile account quota describes account capacity. Keep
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

Use the original state home and cmux instance. If a sibling ledger is
unreadable, use the bounded diagnostic to identify it and restore a valid
private snapshot or repair access. Review budgets, routing and session
checks can depend on sibling evidence. For each uncertain task, verify the terminal, worker and Git checkout against the ledger. If the terminal ID is missing, resume binds a single match by name, worktree and harness. Verify the recovered identity and pending state before sending the original brief. Keep reservations until you can account for the worker.

For a lost terminal, check whether the recorded process is still alive. If a brief was submitted but has yet to start, retire refuses at the prompt. Check that the worker is not working, close the tab and wait for the process to exit. The first retire can fail because the process lives for several more seconds after tab closure. If the terminal is gone and process identity is absent, independently verify the worker stopped before using `-confirm-stopped` with retire.

Inspect HEAD, the diff and untracked files before replacing a worker. Koryphos tracks only the harness process, so also check that no background command of the old worker still writes to the worktree. Use the [handoff template](handoff.md). Retire the old task, then start a new one with `-replaces` in the same worktree. Skip retirement for a reported task. Keep `-reviews` when you replace a reviewer. Use the new task ID in all later commands.

```sh
koryphos worker retire parser-run parser -reason "replace stopped worker"
koryphos worker start parser-run parser-new -replaces parser -tree ../parser -brief "$HOME/briefs/handoff.md"
```

## Record a response and review

```sh
koryphos worker result parser-run parser
```

Result waits up to five seconds for a response after a finished Codex or
Claude Code turn. Use inspect for OpenCode and OpenCode Native screen text.
For Antigravity, inspect the screen or check the native conversation.
Verify the result, full commit and clean Git state before reporting.

```sh
reviewed_sha=$(git -C ../parser rev-parse --verify HEAD) &&
  koryphos worker report parser-run parser -revision "$reviewed_sha"
```

Report can use a checked file via `-file`. After a verified exit, use
`koryphos worker report RUN TASK -file FILE -confirm-stopped` for work the
manager checked after an unfinished turn. This preserves uncertain delivery.

After the report, start the reviewer in the same worktree with read-only access. `-reviews` links it to the task.

```sh
koryphos worker start parser-run parser-review -reviews parser -tree ../parser \
  -sandbox read-only -fresh-session -review-scope full -candidate "$reviewed_sha" \
  -brief "$HOME/briefs/review.md"
```

Wait for the reviewer, inspect its result and record its report. Reuse
the objective's existing rounds and decisions. See the [review brief](review-brief.md).
Read the rounds, override reasons and accepted commit under `objectives`
in status. Verify the report before accepting an exact commit.

```sh
koryphos worker review parser-run parser -revision "$reviewed_sha" \
  -decision accept -reviewer parser-review -scope full -op-id demo-full-accept
```

With confirmed blockers, record `changes-requested` with `-finding`
for each confirmed finding. Use `inconclusive` or `escalate` when the
evidence or decision requires it, and `exception` with `-rule` and
`-reason` for an authorized exception. An operation ID replays the same
payload only. To record a later targeted decision, publish the corrected
candidate, charge the next round to the same objective and use a new
operation ID. Keep acceptance drift visible in `status`.
