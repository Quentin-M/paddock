---
name: infographic
description: Draw one dense inline SVG dashboard of the work on the current branch, a set of branches or PRs, or an initiative - architecture, bugs fixed, verification, performance before/after, next steps. Use for /infographic.
argument-hint: "[<branch | pr | initiative | topic>]"
disable-model-invocation: true
---
Draw the work as one ops-dashboard infographic, inline in the omp stream as a ` ```svg ` fence.
Concise and dense: every pixel carries a fact, a status or an id Q can act on. This turn is
read-only: gather and draw, change nothing.

## Scope

- No argument: the current branch against its base (`git merge-base HEAD origin/main`, else
  `master`), plus its PR if one is open.
- A branch, PR number or URL: that work. Several: one dashboard, the stack in merge order.
- A word or phrase: the initiative it names. Find its branches, PRs, deploys, docs and past
  sessions (memory search), and confirm which belong before drawing.

## Gather

Read the diff, commits, PR bodies, CI, deploy state (`kubectl`, pods, images), and every
benchmark, profile, `top` or test output the work produced. Every number on the dashboard is one
you read in an artifact. A figure you lack is drawn as `not measured`, never guessed. Names, shas,
PR numbers and env names appear exactly as Q knows them.

## Layout

Start from [`kit.svg`](kit.svg): read it, copy its components and spacing, and extend the
canvas. One dashboard, `viewBox` width 1200-1600, height as the panels need. A grid of
rounded panels, 20-24px gutters, each panel one idea:

| Panel | Holds |
|---|---|
| Header | verdict as the title (26-28px), a status pill beside it, one mono meta line of ids under it (PR, sha, branch, env, image, test counts) with ids in `--accent` |
| KPI tiles | 3-5 tiles top right: big number (24px) colored by meaning, small-caps label under it; the last tile is what needs Q, in `--warning` |
| Topology | the architecture the work touches: nested group boxes per node or cluster with a caption naming its hardware, a card per service, solid border for live, dashed for planned or to-kill, `+` and `--success` tint for new, `--error` dashed for removed; labeled arrows on the data path |
| Findings | bugs caught or decisions made, one card each: left color stripe, numbered bold title, a 2-line explanation with code in mono, the fixing sha in `--accent`, a result pill top right |
| Matrix | one row per service or check: mono name, transport or owner, status pill colored by state, `before → after` with the old value struck through in `--error` |
| Bars | paired horizontal bars per item, before in `--error` above after in `--success`, values right-aligned with the delta, a legend naming both sources, the tool and units in the panel meta |
| Next | step cards left to right, each with its owner and when in the top right, 2 lines of what to do |

Drop any panel the work has no facts for. Each panel header is small caps in `--accent`
(12px, letter-spacing 1.5) with a mono meta note right-aligned in `--muted`: the source, tool or
scope of that panel.

## Style

- Colors only via theme vars: `--fg --muted --border --surface --accent --success --warning
  --error`, series `--c1`…`--c6`. Tints are the same var with `fill-opacity` .08-.14. No hex, no
  background rect.
- Status colors mean one thing everywhere: `--success` done or after, `--accent` focus or ids,
  `--warning` needs Q or partial, `--error` broken, before or to-kill, `--muted` untouched.
- Sans for prose and titles; `ui-monospace` for names, shas, paths, numbers. Body 12-13px,
  labels 10-11px, never below 10.
- Labels sit on the thing they name; ≤ 6 words in a card title, ≤ 2 lines of detail.
- Static only: no `script`, animation, `foreignObject` or external `href`.

## Read it back

Before sending, save the SVG to a temp file and run `preview.sh <file>` from this skill's
directory (it sits next to this file); read the PNG. Fix any text that overflows its card, overlaps another, or sits off its grid, then
re-render. Send only the ` ```svg ` fence, then a ≤ 3-sentence caption with what the picture
cannot show, then one line naming what needs Q.

Outside omp, draw the same panels in ASCII per skill `diagrams`.

$ARGUMENTS
