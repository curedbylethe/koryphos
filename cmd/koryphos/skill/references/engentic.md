# Use Engentic with Koryphos

Verify that the worker has the intended engineering workflow. Assign who
owns implementation, independent review, remediation and publishing.

Fill in the [implementation brief](implementation-brief.md) with the base
revision, route and session mode. Verify the writer's checks and publish
the clean revision with `worker report -revision`.

Start the independent reviewer in a fresh session. Pass the
[review brief](review-brief.md) with the candidate, scope, round and earlier
dispositions. For a read-only reviewer, supply the manager's gate results
and request the report as a final message. Tests and report tools can
require writes even when code is read-only.

Classify findings and record the disposition before remediation. Give the
writer the confirmed blockers, evidence and any agreed rule change.
Review the corrected candidate with targeted scope. Keep the same budget
when a worker changes. After one full review and up to two targeted reviews,
keep unresolved blockers open and escalate, simplify or narrow scope.
Record a reason for an extra round. Use the [handoff](handoff.md) to carry
revision, routing, session and disposition evidence to the next manager.
