# Run operations

## Read the state

Read the exit code with the saved task state, delivery (`terminal.dispatch`) and turn (`terminal.turn`). Exit codes 3 and 124 from worker commands include the task as JSON on stdout and the reason and next step on stderr. A dash means the column does not decide the action.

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

Resume checks Git and cmux without launching workers or sending briefs. For each uncertain task, compare the ledger to its terminal, harness and checkout. Check workspace, pane, tab, terminal, worker name and worktree. If the run saved no terminal ID, locate the worker by name and checkout. Keep its reservation until you can account for the worker. Use the state table after reconciliation.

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
4. If there is no recorded terminal or the terminal is gone and the ledger has no process identity, verify the worker stopped yourself. Then record that confirmation with `koryphos worker retire RUN TASK -reason "verified worker stopped" -confirm-stopped`. If you cannot verify that it stopped, keep its reservation and use a separate worktree for any replacement.

Retire also accepts a verified exit, a recorded process that is gone, or a verified idle prompt or startup dialog with a pending brief or a turn that is over. Retire leaves the terminal and process alone. Koryphos tracks only the harness process. A command that the worker started in the background can outlive it and keep writing, so check for such processes before a new writer uses the worktree. After retiring a live worker, leave its prompt unused.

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

Codex response capture replaces the worker's `notify` setting and is subject to the operating system's argument size limit. Claude Code runs the receiver alongside its Stop hooks. For OpenCode, use inspect to read the screen. Screen text can be cut. Keep it and the stored responses private.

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

## Profiles and permissions

Use `koryphos init` in a Git checkout to create `.koryphos.toml`. See [example.toml](../example.toml). Use `koryphos profiles list` for profile names and `koryphos doctor -profile NAME` to check a profile. User settings live in `$XDG_CONFIG_HOME/koryphos/config.toml`, normally `~/.config/koryphos/config.toml`. Settings merge by field. Highest priority first, use worker flags such as `-worker-effort`, invocation flags such as `-effort`, project settings, user settings and defaults. Flags follow positionals. A profile overrides top-level placement and concurrency in the same file.

The default profile starts interactive Codex in a tab. Use `-placement right` or `-placement down` for a split and `-pane pane_ID` for a specific local pane. Use the full ID from the cmux Nightly CLI. Use an explicit pane outside cmux. Commands preserve focus. A run defaults to four slots. Use `koryphos run create RUN -limit N` to set the ceiling. Lower profile concurrency can further restrict admission.

In the user file, map Codex account aliases to absolute Codex home directories under `[accounts]`. Select an alias with the profile's `account` setting or the `-account` flag. Use `native_profile` to select a Codex profile. Keep credentials out of profiles, command arguments, briefs and reports. Check the resolved settings with `-dry-run` before launch. The installed model catalog and subscription determine availability.

Review local settings, executable paths and requested skills before launching. The harness enforces its own sandbox. For Codex set `sandbox = "read-only"` for read-only work. The default `workspace-write` uses `--approve-for-me`. Claude Code uses its own permission modes. Put native skill invocations at the start of the brief.

Koryphos uses the local cmux Nightly CLI. Secondary harness control requires cmux to recognize the harness and report its identity. If the socket is denied, use an authorized local terminal with automation access. If an account reaches its limit, preserve the work and wait for quota or get permission to switch accounts.

### Run Antigravity research workers

Install Antigravity CLI (`agy`) and sign in with an account that can use the model. Use a cmux Nightly build that reports `antigravity` terminal status. Add this profile to your configuration.

```toml
[profiles.neon]
harness = "antigravity"
model = "gemini-4-neon-xhigh"
mode = "interactive"
sandbox = "plan"
placement = "tab"
concurrency = 6
```

This ID selects Gemini Neon with Extra reasoning. Find other exact IDs with `agy models`. Choose the reasoning level in the model ID. Antigravity profiles accept interactive mode and the `plan` sandbox, which is also the default. Account aliases, native profiles, effort overrides, speed and exec mode are unavailable. [Antigravity model reference](https://antigravity.google/docs/models/#gemini-neon)

Run `koryphos doctor -profile neon` to check the executable, sign-in status and current model catalog. Use the same Antigravity account and environment in the manager and cmux worker. A live start requires the exact model ID in the catalog before it reserves a slot. Dry-run checks settings and the executable without querying the account or launching.

Create separate Git worktrees and use `koryphos run create RUN -limit 6`. For each worker, pass `-profile neon -tree TREE` to `worker start`. Koryphos reserves each worktree exclusively because Antigravity plan mode can transition to edits after approval. Keep the worker in plan mode for research and handle authentication, trust and permission prompts yourself. After a startup dialog clears, use `worker send` with the original brief only if delivery is still `pending`.

Use `worker wait` to check completion through cmux and `resume RUN` to reconcile existing terminals without relaunching them. For a follow-up, use `worker send -next N` with a new brief. Leave each worker prompt to Koryphos between turns so that its status sequence belongs to the tracked brief.

Read the answer in the Antigravity terminal or conversation, verify it and save it with `worker report RUN TASK -file FILE`. `worker inspect` shows the current screen and may cut off earlier text. Antigravity does not provide a stored response through `worker result`. If a terminal is lost, follow the lost-terminal procedure. Use Antigravity's native conversation history to recover the answer if available. Koryphos cannot attach a new terminal to the old task.

## Keep the run ledger private

The ledger and briefs live in `$XDG_STATE_HOME/koryphos/RUN` or `~/.local/state/koryphos/RUN`. Keep them outside the checkout. The ledger records the Git repository, worktrees, task state, brief paths, terminal identity, report and reviewed commit. Keep old run directories while their objectives are open so review rounds remain visible. Leave the ledger files to Koryphos. Preserve orphan files after a crash until the run is reconciled.
