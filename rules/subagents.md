# Subagents

Delegate substantial discovery, parallel implementation slices and independent reviews so the main
thread stays focused on architecture, judgment and synthesis (`/principle-guard-the-context-window`).

## Standalone brief

A subagent sees none of this conversation, so every kickoff stands alone:

```
GOAL     one sentence: the done state
CONTEXT  file:line pointers and facts, never pasted file bodies
SCOPE    exact files/worktree it may touch (read-only unless editing)
RETURN   verdict first, findings with file:line, strict word cap
DONE     concrete check that proves it (command, test, or question answered)
```

## Routing & isolation

- **Roles.** Scouts (`scout`, `explore`) for read-only discovery and summaries; general subagents
  for scoped code changes; the lead owns architecture, final review, and everything Q reads.
- **Hand off bulk reading.** Log, metric and data parsing, multi-file discovery, long command
  readouts and summaries go to a subagent that returns the answer: it runs on the cheap tier, and
  the raw output never enters the main context.
- **Hand off PR upkeep.** Once a branch is committed, one `shepherd` per PR pushes it, opens the draft,
  watches CI and reads failed logs, then reports once. The lead never polls CI or PR status itself:
  each look re-reads its whole context. Fixes, merges, deploys and replies stay with the lead.
- **Split by difficulty.** The router prices a whole brief by its hardest part, and sends ordinary code to
  the cheap tier. Keep security, money or stored-data code, deploys and open design in their own `task`,
  and give everything around them (tests, UI, docs, tooling, plain features) separate ones with a listed
  check. A handful of reads or one small edit stays inline: the handoff costs more than the work.
- **Parallelize cleanly.** Fan out independent slices in one batch with disjoint file or worktree
  ownership (`/principle-separate-before-serializing-shared-state`). Sequence only true
  dependencies; give shared edits a single integration owner.
- **Fresh by default.** Send fix rounds, retries and follow-ups to a fresh subagent carrying the
  original brief, later directives, and the prior report/branch rather than dragging stale context.
- **End idle agents.** An agent idle past its 1-hour cache rewrites its whole context on the next
  message: a 600K teammate costs about $5 on Opus to read one line. When a subagent or teammate
  finishes and nothing for it is due within the hour, shut it down; new work goes to a fresh one
  carrying the brief, the prior report and the branch. Panes driven through `hc` are full sessions:
  the cache warmer keeps them warm, then compacts them after about 3½ idle hours.
- **Protect the context & clock.** Ask for conclusions, not file dumps (every returned token is
  re-read on later lead turns). Subagents run fast checks scoped to their files only; the lead runs
  full builds and integration suites once at the join.
