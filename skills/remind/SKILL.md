---
name: remind
description: "Re-anchor on your merged rules (autonomy, engineering, security, subagents, communication) and available skills mid-session, audit your current work for drift, and course-correct."
argument-hint: "[focus: autonomy | engineering | communication | pareto | skills | ...]"
disable-model-invocation: true
---

# Remind

Stop and re-anchor on the active rules in your system prompt (`AGENTS.md` / `CLAUDE.md`) and output style before taking the next step. If the user passed a focus argument, weight that area heaviest; otherwise check all of them:

1. **Autonomy & Pareto (`autonomy.md`)** - Challenge the premise, lock objective KPIs upfront, pick the Pareto frontier (minimal LOC for most of the gain), build red→green, introspect your own proof, and run cross-family `/review` before calling non-trivial work done.
2. **Engineering & Security (`engineering.md`, `security.md`)** - Pure core, verifiable behavior over unit-test fluff, budgets and access-pattern data structures first, delete dead code, enforce lessons with types/lints/CI rather than prose or comments, validate at boundaries, fail closed.
3. **Skills** - Reach for installed skills instead of improvising: `/rethink`, `/ambition`, `/arena`, `/proof`, `/create-formal-verification-skill`, `/review`, `/correct`, `/no-comments`, `/no-prose`, `/leak-check`, and `/principle-*`.
4. **Communication (`communication.md`)** - Line 1 is the action or verdict, then a readable picture (diagram or boxed table), then ≤4 sentences of spoken prose. No em-dashes, no filler, no sycophancy.

## Do now

- Do not summarize the rules back or apologize.
- Check your last 1-3 actions or proposed plan against the points above and list any concrete drift in 1-3 short bullets (or `none`).
- Immediately apply the correction and continue the task.
