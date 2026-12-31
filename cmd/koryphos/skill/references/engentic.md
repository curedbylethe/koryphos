# Use Engentic with Koryphos

Verify that the worker has the intended engineering workflow. Assign who
owns implementation, independent review, remediation and publishing.

Fill in the [implementation brief](implementation-brief.md) with the base
revision, route and session mode. Assign worker and manager checks before
dispatch. Name the evidence the reviewer will use and keep Engentic's
mandatory integration and release gates. Verify the writer's checks and
publish the clean revision with `worker report -revision`.

Start the independent reviewer in a fresh session. Pass the
[review brief](review-brief.md) with the candidate, scope, round and earlier
dispositions. Supply the manager's applicable gate results for the exact
candidate revision. For a read-only reviewer, request the report as a final
message. Tests and report tools can require writes even when code is read-only.

Classify findings and record the disposition before remediation. Group
related findings and give the writer the confirmed blockers, evidence,
regression coverage, earlier decisions and any agreed rule change. Choose
the remediation path and check scope using [economical execution](economical-execution.md).
Review the corrected candidate with targeted scope. Keep the same budget
when a worker changes. After one full review and up to two targeted reviews,
keep unresolved blockers open and escalate, simplify or narrow scope.
Record a reason for an extra round. Use the [handoff](handoff.md) to carry
revision, routing, session and disposition evidence to the next manager.
When evidence changes pending work, record consequential choices in the
existing Engentic decision log and update the affected tasks in the plan.
