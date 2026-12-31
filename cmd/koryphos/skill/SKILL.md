---
name: koryphos
description: Supervise local coding workers in cmux and authorized verification commands. Use to verify work, manage reviews or recover a Koryphos run.
---

# Manage a run

1. Confirm the outcome, evidence, budget and permissions. Review the trusted repository and inputs. For workers, run `koryphos doctor`, check the profile and inspect a dry run before launch.
2. Give each task a stable ID and each writer a separate worktree. Record dependencies, exact base commits and resource holders. A native command needs its own clean, attached worktree and explicit authorization for the whole argument vector.
3. Start ready tasks within capacity. The run limit controls worker slots. Each run also has one command slot, with exclusive worktree ownership in the state home. A person answers worker trust and permission dialogs.
4. Verify the artifact, full diff, Git revision and checks. Read the stored worker response before recording a report. Review the exact commit before accepting it. Inspect native command evidence with `result` and explicitly accept a successful check with `command accept` when its evidence is current.
5. Give each objective one full review and up to two targeted reviews. Decide findings before remediation. Change the rule when a second finding has the same root cause. A used budget and a successful command both leave the acceptance decision with the manager.
6. Report the evidence, remaining blockers, run ID and worktrees. Leave publishing and merging to explicit authorization.

Read the diagnostic and saved state after a failure. Exit 1 indicates a CLI error,
3 indicates worker attention or command execution failure, 124 indicates a
deadline and 130 indicates interrupted command execution. With worker exits
3 and 124, read the saved task. With a recorded command failure, read the result.
Send the original worker brief only with verified pending delivery. For an
unresolved command, verify that execution and descendants stopped before
recovering its reservation. Any new command execution needs fresh authorization
and an unused task ID.

Keep briefs, responses, terminal text, argv and output artifacts private.
Run analytics summarizes saved timing and coverage. Usage and cost remain unknown.

Use the [runbook](references/runbook.md), [implementation brief](references/implementation-brief.md), [review brief](references/review-brief.md) and [handoff](references/handoff.md). For Engentic, see the [workflow reference](references/engentic.md).
