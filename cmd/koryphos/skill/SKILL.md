---
name: koryphos
description: Supervise local coding workers in cmux and authorized verification commands. Use to verify work, manage reviews or recover a Koryphos run.
---

# Manage a run

1. Confirm the outcome, evidence, budget and permissions. Review the trusted repository and inputs.
2. Give each task a stable ID and each writer a separate worktree. Record dependencies, exact base commits and resource holders.
3. Check profiles with `koryphos doctor`. Preview ordered candidates with `profiles route` and the actual start with `worker start -dry-run`. Require the reviewed route with `-route-token`.
4. Start ready tasks within capacity. The run has worker slots and one separate command slot. Get explicit authorization for a native command's whole argument vector and use its own clean, attached worktree.
5. Use `run events` and `run wait` to supervise the run. Save the last processed cursor. Use `resume` to reconcile uncertain state. A person handles trust and permission dialogs.
6. Read the stored response and verify the artifact, full diff, Git revision and checks. Publish a clean candidate with `worker report -revision`. Inspect command evidence with `result` and explicitly accept a current, successful check with `command accept`.
7. Keep each independent review fresh. Record the candidate, scope, findings and explicit `worker review -decision`. Use one full review and up to two targeted reviews per objective, including replacements.
8. Report evidence, remaining blockers, run ID and worktrees. Leave publishing and merging to explicit authorization.

Workers start fresh by default. Before `-resume-from`, verify the predecessor
and use a distinct brief. Close prior Codex session holders and wait for
process exit before reusing the conversation. Check the preview and use
`-fallback-fresh` only when a separate conversation is acceptable.

Read saved state and diagnostics after a failure. Send an original brief
only when delivery is verified pending. Reconcile a claimed successor in
place. For an unresolved command, verify that execution and descendants
stopped before recovery. New execution needs fresh authorization and a new
task ID.

Keep session IDs, briefs, responses, terminal text, argv and artifacts
private. Use analytics for saved evidence and coverage. Account quota
describes account capacity. Attempt usage and cost remain unknown.

Use the [runbook](references/runbook.md), [implementation brief](references/implementation-brief.md),
[review brief](references/review-brief.md) and [handoff](references/handoff.md).
For Engentic, see the [workflow reference](references/engentic.md).
