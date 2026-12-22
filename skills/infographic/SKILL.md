---
name: infographic
description: Use in omp for every card, infographic or dashboard, and any picture past about 15 lines of ASCII, and for /infographic. Renders HTML to a PNG shown inline, from a light status card to a dense dashboard of a branch, PR stack, initiative or incident - architecture, bugs fixed, verification, performance before/after, next steps.
argument-hint: "[<branch | pr | initiative | topic>]"
---
Draw the work as one ops dashboard and show it inline in the omp stream. Concise and dense:
every block carries a fact, a status or an id Q can act on. Read-only for the repo: gather,
draw, render, change nothing else.

## Scope

- No argument: the current branch against its base (`git merge-base HEAD origin/main`, else
  `master`), plus its PR if one is open.
- A branch, PR number or URL: that work. Several: one dashboard, the stack in merge order.
- A word or phrase: the initiative it names. Find its branches, PRs, deploys, docs and past
  sessions (memory search), and confirm which belong before drawing.

## Gather

Read the diff, commits, PR bodies, CI, deploy state (`kubectl`, pods, images), and every
benchmark, profile, `top` or test output the work produced. Every number on the dashboard is one
you read in an artifact. A figure you lack reads `not measured`, never a guess. Names, shas, PR
numbers and envs appear exactly as Q knows them. Dense work (40+ facts, or three or more of
architecture, findings, verification, performance and next steps) aims for 60-150 facts. Lighter
work uses the same template with the header and only the one or two panels it has facts for.

## Build

HTML and CSS do the layout, so you place content, not coordinates. Copy
[`template.html`](template.html) to `$TMPDIR/infographic/<slug>.html`, keep its `<style>`
untouched, and replace the body with the work's facts using its classes:

| Block | Classes | Holds |
|---|---|---|
| Header | `header h1 .pill .meta .kpis .kpi .need` | verdict title + status pill; one mono line of ids (PR, sha, branch, env, image, test counts) in `<b>`; 3-5 KPI tiles, the last one what needs Q |
| Topology | `.topo .grp .svc .new .kill .next .arrow .cols2` | groups per node or cluster titled with its hardware, a card per service with its state; `.new` for added, `.kill` for to-remove, `.next` for planned; protocol under each arrow |
| Findings | `.find` with `--c` | numbered bugs or decisions: bold title, result pill right, 1-2 lines with `<code>` and the fixing sha as `<code class="a">` |
| Matrix | `table` | one row per service or check: mono name, transport or owner, status `.pill`, `<s>before</s> → after`, errors |
| Bars | `.bars .bar .v .legend` | before (`--bad`) over after (`--ok`) per item, width as % of the max, value and delta right; legend names both sources |
| Next | `.steps .step` with `--c` | ordered step cards, owner and when top right, 2 lines each |

Arrange panels in `.row` grids (`grid-template-columns` per row, two or three panels a row); the
panel header `.ph` carries the title left and its source or scope right. Drop any block the work
has no facts for; never pad one. Colors mean one thing everywhere: `ok` done or after, `a`
ids and focus, `warn` needs Q or partial, `bad` broken, before or to-kill, `vi` planned or
exempt, `mu` untouched. Card titles ≤ 6 words, details ≤ 2 lines. No `<script>`, event handlers,
iframes or remote URLs; the renderer rejects them.

## Render and read back

```
bun <this skill's dir>/render.ts $TMPDIR/infographic/<slug>.html
```

It renders at 1600px wide, 2× scale, full height, scripts off and network blocked, and writes
the `.png` beside the HTML. It also saves a copy for Q as
`~/Downloads/Infographics/<session name> - <h1 without its pill>.png`; a render with the same
headline replaces it, so keep the headline while you fix the layout. Read the PNG. Fix any wrapped
title, overflowing cell, empty half panel or misaligned row in the HTML, then render again.

## Reply

1. Line 1: the verdict or the call Q must make.
2. The picture inline, alone on its line: `<img src="<absolute png path>" alt="<verdict>">`.
3. ≤ 3 sentences on what the picture cannot show, then one line naming what needs Q.

Outside omp, skip the PNG and draw the same blocks in ASCII per skill `diagrams`.

$ARGUMENTS
