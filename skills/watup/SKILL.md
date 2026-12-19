---
name: watup
description: Catch Q up since their last message - done, left, and what needs them.
---
Catch Q up on everything since their last message to you. They have been away and hold none of the
context. Use the i-have-adhd style: picture first, words as captions. This turn is read-only:
gather and report, change nothing.

"Their last message" is the last one Q wrote before `/watup`. Notifications and subagent results
are not Q's messages. Name every PR, branch and agent the way Q knows it, never by a label you
invented during the work. Write each line the way you would say it out loud, true when read
alone: what changed for Q, not how you did it.

1. **Line 1:** the one thing that needs Q now, or "Nothing needs you." if nothing does. If nothing
   happened and nothing waits on Q, say so and stop.
2. **Infographic:** a dense catch-up (40+ facts, or three or more of architecture, bugs fixed,
   verification, performance, next steps) gets the skill `infographic` dashboard as one inline
   PNG under line 1; sections 3-5 then keep only what the picture cannot show. A lighter one
   gets one inline ` ```svg ` card (skill `diagrams`, Infographics): the headline win or
   failure, a progress bar over the whole task, and one card per item, colored by status (done,
   doing, open, failed, needs Q). Either replaces the ASCII progress bar and task list. Outside
   omp, draw the bar `██████░░░░ N/M` and the task list with status glyphs (`✓ ◐ ○ ✗ ⚠ ⏸`).
3. **Done:** what now works, concretely. Name commands to try, files changed (tree with
   `+ ~ -`), PRs, verdicts. Show failures and skips too, ahead of the wins. Skip steps that
   changed nothing. Embed the screenshots and videos the work produced inline, not as links; a
   visible change with none says "No screenshot yet" and what changed on screen. Never draw a
   screen you did not capture or a number you did not measure.
4. **Left:** what is still open, in order, with a real time estimate each.
5. **Needs Q:** every decision or action only Q can take: a choice, an approval, an irreversible
   step, access you lack. Include any still waiting from before Q's last message. Work you can do
   yourself is Left, not Needs Q. Never invent one to fill the section. For each one:
   - the question in one line
   - the context Q needs to answer it without scrolling back (a diagram if it has a shape)
   - the options with one-line trade-offs, recommendation first
   - what happens if Q does nothing

   Items that share one call, such as a set of PRs awaiting merge, get the question and
   recommendation once, then one line per item, riskiest first, each with its risk. Write
   "unknown" for a fact the call needs that you lack.

Gather facts before writing: the conversation since Q's last message, `git status` / `git log`,
open background tasks, `.pod/*/ledger.tsv` and `follow-ups.tsv` if a pod is running. Check the
current state of each PR, CI run and agent the chat touched; say which are still running and which
you could not check. Report only what you verified; mark anything inferred as inferred.

$ARGUMENTS
