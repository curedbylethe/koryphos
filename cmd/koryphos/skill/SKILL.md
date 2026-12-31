---
name: koryphos
description: Supervise local coding workers in cmux and authorized verification commands. Use to verify work, manage reviews or recover a Koryphos run.
---

# Manage a run

1. Confirm the outcome, evidence, budget and permissions. Review the trusted repository and inputs.
2. Give each task a stable ID and each writer a separate worktree. Record dependencies, exact base commits and resource holders.
3. Inspect profiles with `koryphos profiles list -details` and check readiness with `koryphos doctor -profile NAME`. Use `guidance` as advisory user preference data. If `guidance_applicability_uncertain` is true, base model and effort choices on other evidence. Respect enforced effort bounds, routing and permissions. Preview with `koryphos profiles route` and `worker start -dry-run`. Require the reviewed route with `-route-token`.
4. Before dispatch, assign worker and manager checks, exact-revision evidence for independent review, and mandatory integration and release gates. Start within capacity. The run has one separate command slot. Get explicit authorization for the whole command argv and use a dedicated clean, attached worktree.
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

Choose a bounded direct fix, eligible continuation, batched remediation,
fresh worker or escalation based on context, risk and verification cost.
Use a fresh independent reviewer whenever required. At completed work
boundaries, reassess pending tasks when evidence invalidates an assumption.
Load [economical execution](references/economical-execution.md) for these decisions.

Keep session IDs, briefs, responses, terminal text, argv and artifacts
private. Use analytics for saved evidence and coverage. Account quota
describes account capacity. Attempt usage and cost remain unknown.

Use the [runbook](references/runbook.md), [implementation brief](references/implementation-brief.md),
[review brief](references/review-brief.md) and [handoff](references/handoff.md).
For Engentic, see the [workflow reference](references/engentic.md).
