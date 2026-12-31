# Implementation brief template

- Objective and task ID
- Absolute worktree root, local branch, exact starting commit and expected Git status
- Route category, phase, selected profile and expected permissions
- Fresh or continued session, predecessor task reference and checkpoint if applicable
- Required deliverables and acceptance criteria
- Inputs and dependency commits
- Files this worker owns and work assigned elsewhere
- Trusted inputs, approved tools and permissions, and actions that need a decision
- Any explicitly authorized local command argv, checkout, timeout and expected evidence
- Worker-owned checks, evidence to return and candidate revision to report
- Manager-owned checks, evidence for the reviewer, and mandatory or deferred gates
- Conditions that invalidate evidence, including revision, dirty checkout, environment and dependency changes
- For remediation, consolidated finding IDs and evidence, shared root causes, earlier decisions and rejected findings, and expected regression coverage
- Commit policy and who owns review and publishing

Request a final message with the outcome, commit, check results, remaining
work and decisions needed. If blocked, ask for the exact blocker and the
work already saved. Include staged, unstaged and untracked work if present. For a required command check,
name who owns execution and acceptance. Give the worker the manager's saved
evidence when the manager runs the check. Keep secrets out of the brief.
