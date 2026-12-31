# Handoff template

- Run ID, task ID, objective and predecessor
- Absolute worktree root, repository identity, branch, starting commit and current HEAD
- Changed and untracked files, including staged work
- Last worker instruction, delivery and turn state, or command task state
- Terminal and proof of exit or retirement, when applicable
- Stored response, report or command result and what the manager verified
- Command cleanup evidence, artifact references and any stale dependencies
- Completed checks, remaining work and blockers
- Review rounds used, earlier decisions and accepted commit, if any
- Next safe action and any permission the next manager needs

Keep the same worktree for a replacement writer. Preserve uncommitted changes
and verify that the old reservation was released. If worker submission is
uncertain, preserve the brief and reconcile delivery before any new instruction. Keep an unresolved command's reservation until
the command and its descendants are verified stopped. Record the recovery
reason and require fresh authorization and a new task ID for any new
execution. Share only the private evidence the next manager needs.
