# Review brief template

## For every round

- Objective, producer task, worktree, base revision and exact candidate ID or SHA
- Full or targeted scope, round number and objective budget used
- Route category, phase, profile and permissions for the fresh reviewer
- Reviewer task, disposition to record after verification, and evidence references
- Acceptance criteria and behavior that must hold
- Threat model and named sources of input in scope, such as a caller, file or service
- Earlier findings, the manager's decisions and their reasons
- Gate results from the manager for this commit, evidence gaps and permitted checks
- Whether to return a final message or write a report file

A read-only reviewer gets the manager's gate results and returns the report
as its final message. Use trustworthy manager-owned verification evidence
for the exact candidate revision. Investigate specific gaps and give a
reason for any identical comprehensive rerun. For a local command gate, include the exact revision,
outcome, relevant artifact evidence and any capture limits. The manager
checks freshness and accepts the command separately from the review verdict.
Reads through external tools may require network or cache permissions.

## Full review

Check the whole change against the criteria and in-scope inputs. Report the result for each criterion. Identify any missing evidence.

## Targeted review

Provide the confirmed findings, the remediation diff and the affected
behavior. Verify those fixes and check for plausible regressions. Apply
the same criteria and carry forward earlier decisions, including rejected
findings. Reopen rejected findings only on new evidence or changed
assumptions. Escalate persistent disagreements instead of repeating
equivalent review rounds.

## Findings and decisions

Give each finding a location, observed effect and proposed class. Use these classes.

- **Blocking** means work must change before acceptance. Include a reproduction, a broken contract or a specific failure argument. Name the source that can produce the input.
- **Follow-up** means valid work for later. Give it a clear next action.
- **Suggestion** means an optional improvement.
- **Rejected** means the manager declined the finding. Record the reason.
- **Already resolved** means existing work addressed it. Point to the evidence.
- **Outside scope** means the criteria or input sources exclude it. Name the boundary.

The manager decides on each finding before remediation. When a second finding has the same root cause, change the rule behind both findings. The objective gets one full review and up to two targeted reviews. A used budget never approves work. Keep unresolved blockers at changes required. Simplify, narrow scope or escalate, and record a reason for any extra round.
