---
name: infographic
description: Draw inline SVG infographics of the work on the current branch, a set of branches or PRs, or an initiative - architecture, before/after, performance. Use for /infographic.
argument-hint: "[<branch | pr | initiative | topic>]"
disable-model-invocation: true
---
Explain a body of work to Q in pictures, inline in the omp stream as ` ```svg ` fences. Follow
skill `diagrams`, section Infographics, for size, theme colors, status colors and the static-only
rule. This turn is read-only: gather and draw, change nothing.

## Scope

- No argument: the current branch against its base (`git merge-base HEAD origin/main`, else
  `master`), plus its PR if one is open.
- A branch, PR number or URL: that work. Several: draw them as one stack, in merge order.
- A word or phrase: the initiative it names. Find its branches, PRs, docs under `docs/` and past
  sessions (memory search), then confirm which ones belong before drawing.

## Gather

Read the diff, commit messages, PR bodies, CI state, and any benchmark, profile or test output the
work produced. Every number on a slide is one you read in an artifact, with its source in the
caption. Never draw a screen you did not capture or a number you did not measure; a figure you
lack is drawn as "not measured", never guessed.

## Draw

One sentence first: what Q should leave knowing. Then 2-5 infographics, one idea each, in this
order, skipping any the work does not have:

| Infographic | Shows |
|---|---|
| Headline card | the verdict in one line, progress bar, one card per branch or PR colored by status (done, in review, CI failing, needs Q) |
| Architecture | the components the work touches as cards, the changed ones in `--accent`, new ones marked `+`, removed ones struck in `--muted`; arrows for the data path, heavy for the hot path |
| Before / after | two panels side by side on the same layout, so the eye sees only what moved |
| Performance | horizontal bars, before vs after per metric, numbers right-aligned with units, delta in `--success` or `--error` |
| Stack / timeline | PRs or milestones left to right, merged, open and planned by status color |

Keep one visual vocabulary across the set: the same card means the same component and the same
color means the same status on every picture. Labels stay ≤ 6 words; detail goes in a caption of
≤ 2 sentences under each picture, saying only what the picture cannot.

Before sending, check each fence is valid SVG (balanced tags, a `viewBox`, no hex colors), every
label fits its card at 14px (about 8px per character), and nothing overlaps.

Outside omp, draw the same set in ASCII per skill `diagrams`.

$ARGUMENTS
