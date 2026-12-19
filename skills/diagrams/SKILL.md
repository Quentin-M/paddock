---
name: diagrams
description: Use when drawing a diagram, table, flow, sequence, state machine, chart or infographic in a reply or a file. Inline SVG infographics for omp, grid and spacing rules, the width-safe glyph kit, Nerd Font icons and worked examples.
---

# Drawing readable diagrams

A diagram fails when the eye cannot tell which label belongs to which thing. Separation and
alignment fix that; decoration does not.

| Rule | How |
|---|---|
| Grid first | Fix each node's column before drawing. Every `│ ▼ ▲ ┬ ┴` sits in the exact column of the glyph it hangs from. One glyph is one cell: count them. |
| Nodes in boxes | A name inside `╭─╮` reads as a thing, a bare word reads as a label. Pad one space inside; give a row of boxes one width. |
| One label, one place | A label sits on its arrow (`── POST /pay ─▶`), inside its box, or in the notes column. Never on a shared line under two nodes. |
| Gutters | ≥ 3 spaces between unrelated texts on a line. A blank row between bands of nodes. |
| Go vertical | Past 3 hops or with long labels, flow top-down, one node per row. Height is free; width stops at 80 (aim for 72). |
| Notes out of the drawing | Mark the spot with `¹ ² ³`, explain below the fence. Or keep short notes in a column 3+ spaces right of the boxes. |
| Split | One idea per diagram, ≤ 7 nodes. Two small diagrams with their own captions beat one dense one: "write path first, then read path". |
| Weight means something | `━ ┃` main path, `─ │` normal, `┄ ┆` async or optional, `✗` broken. One arrowhead family per diagram. |
| Tables | Draw them with box characters in a code fence: `┌ ┬ ┐ ├ ┼ ┤ └ ┴ ┘ │ ─`. Pad every cell to its column's widest cell plus one space each side, so each `│` stays in one column. A `├─┼─┤` divider sits between every two rows, header and body alike, so the eye sees where each row ends. Keep cells short; a cell that wraps stays inside its row's band. Never bare space-aligned columns, never a Markdown pipe table in chat: the eye cannot tell where one column ends and the next begins. |
| Width-safe glyphs | Box drawing, blocks and the kits below. Emoji and tabs take unknown width and shear every column after them. |
| Read it back | Before sending, scan each column top to bottom and each row left to right. A label that could belong to two things moves. In files, `paddock diagrams <file.md>` lints every diagram; `<!-- diagram-lint: off -->` skips the next one. |

## Glyph kit

Every glyph here is one cell wide in MesloLGS NF. Use them the same way every time so Q learns
them once.

<!-- diagram-lint: off -->

    ╭──────╮      ┏━━━━━━━┓      ┌┄┄┄┄┄┄┄┄┄┄┐
    │ node │      ┃ focus ┃      ┆ external ┆
    ╰──────╯      ┗━━━━━━━┛      └┄┄┄┄┄┄┄┄┄┄┘

    status    ✓ done   ◐ doing   ○ open   ✗ failed   ⚠ needs Q   ⊘ blocked
    lines     ━━━▶ main path     ───▶ normal     ┄┄┄▶ async
    arrows    ─▶  ◀─  ▲  ▼    ◀─▶ both ways    ─✗─ broken
    marks     ¹ ² ³ ⁴ ⁵ callout    ← now    ▸ • · bullets
    diff      + added   ~ changed   - removed
    bars      ████████░░░░ 8/12    ▁▂▃▅▇█▆▃ trend    ▰▰▰▱▱ score
    math      × ÷ ≤ ≥ ≠ ≈ ± ∞ ∅

## Nerd Font icons

Q's terminal runs MesloLGS NF, so icons work in chat replies. One icon marks a node's type, put
before its name, the same icon for the same thing everywhere. Each icon draws ~15% past its
cell: follow it with a space, never with a box edge. GitHub and editors show them as tofu, so
files, commits and PR text stay on the Unicode kit.

    infra     󰒋 server   󰆼 db     󱃾 k8s      󰡨 docker   󰅟 cloud   󰖟 web
    network   󰌗 lan      󰟾 fw     󱂛 api      󰚇 queue    󰍩 msg     󰇮 mail
    people    󰀄 user     󰡉 team   󰚩 agent    󰧑 model
    code      󰘬 branch   󰜘 commit 󰓂 PR       󰟓 go       󰃤 bug     󰙨 test
    security  󰌾 locked   󰌿 open   󰌆 key      󰕥 verified 󰻌 alert   󰄤 cert
    files     󰈔 file     󰉋 folder 󰆍 shell
    money     󰄔 cash     󰁰 bank   󰗑 balance
    perf      󰓅 latency  󰄪 chart  󰍛 memory   󰻠 cpu      󰈸 hot     󰔟 waiting

## Infographics (omp)

omp renders a ` ```svg ` fence inline as an image, so in omp chat the picture is an infographic
instead of ASCII. Everywhere else (Claude Code, Codex, files, commits, PRs) stay on ASCII.

| Rule | How |
|---|---|
| Size | `viewBox` sets it: 1 unit ≈ 1px, width ≤ 960, height as needed. `font-size="14"` is body text, 18-22 for the headline. |
| Theme colors only | `currentColor`, `var(--fg)`, `var(--muted)`, `var(--border)`, `var(--surface)`, `var(--accent)`, `var(--success)`, `var(--warning)`, `var(--error)`, series `var(--c1)`…`var(--c6)`. No hex, no background rect. |
| Color means status | `--success` done, `--accent` doing or focus, `--muted` open, `--error` failed, `--warning` needs Q. The same on every infographic. |
| One headline | The top line states the verdict in big text; the shapes under it prove it. |
| Shapes over text | Rounded `rect` cards (`rx="8"`, `fill="var(--surface)"`, `stroke="var(--border)"`), arrows as `path` with a `marker`, bars as `rect` with the number at the end. ≤ 6 words per label. |
| Static | No `script`, animation, `foreignObject` or external `href`. |
| One per idea | Never repeat its content as ASCII or prose; the caption adds only what it cannot show. |

A catch-up card: headline, status cards, a progress bar. For a dense dashboard (topology,
findings, matrix, before/after bars), use skill `infographic`: HTML rendered to an inline PNG.

<!-- diagram-lint: off -->

```svg
<svg viewBox="0 0 720 210" xmlns="http://www.w3.org/2000/svg" font-family="ui-sans-serif, system-ui" fill="var(--fg)">
  <text x="20" y="36" font-size="22" font-weight="700">Login works with magic links</text>
  <rect x="20" y="56" width="680" height="10" rx="5" fill="var(--border)"/>
  <rect x="20" y="56" width="408" height="10" rx="5" fill="var(--success)"/>
  <text x="700" y="88" font-size="13" text-anchor="end" fill="var(--muted)">3 of 5 done</text>
  <g font-size="14">
    <rect x="20" y="104" width="216" height="84" rx="8" fill="var(--surface)" stroke="var(--success)" stroke-width="2"/>
    <text x="36" y="134" font-weight="600" fill="var(--success)">✓ Done</text>
    <text x="36" y="160">magic-link endpoint</text>
    <rect x="252" y="104" width="216" height="84" rx="8" fill="var(--surface)" stroke="var(--accent)" stroke-width="2"/>
    <text x="268" y="134" font-weight="600" fill="var(--accent)">◐ Left</text>
    <text x="268" y="160">email template, 20 min</text>
    <rect x="484" y="104" width="216" height="84" rx="8" fill="var(--surface)" stroke="var(--warning)" stroke-width="2"/>
    <text x="500" y="134" font-weight="600" fill="var(--warning)">⚠ Needs you</text>
    <text x="500" y="160">merge PR #42</text>
  </g>
</svg>
```

## Examples

Labels crammed under nodes, two notes per line, branches hanging from nowhere:

<!-- diagram-lint: off -->

    input ─▶ parse + validate ─▶ typed value ─▶ core ─▶ encode ─▶ sink
             bounded, allowlist                         per sink    sql, shell,
                    │ fail                                 │ fail   html, path
                    ▼                                      ▼
             deny + log with context              deny + log with context

The same flow, vertical, each branch on its own box, notes in a column:

    ╭──────────────────╮
    │ untrusted input  │    HTTP, queue, file, LLM output
    ╰────────┬─────────╯
             ▼
    ╭──────────────────╮    fail
    │ parse + validate │ ─────────▶ deny + log
    ╰────────┬─────────╯
             ▼              typed value
    ╭──────────────────╮
    │ core             │
    ╰────────┬─────────╯
             ▼
    ╭──────────────────╮    fail
    │ encode for sink  │ ─────────▶ deny + log
    ╰────────┬─────────╯
             ▼
    sql · shell · html · path

Architecture: icons mark node types, the heavy line is the request path:

    ╭────────────╮      ╭────────────╮      ╭─────────────╮
    │ 󰖟 nginx    │ ━━━▶ │ 󰒋 api      │ ━━━▶ │ 󰆼 postgres  │
    ╰────────────╯      ╰─────┬──────╯      ╰─────────────╯
                              ┆ async
                              ▼
                        ╭────────────╮
                        │ 󰚇 kafka    │
                        ╰────────────╯

Sequence: one lifeline per party, each label on its arrow:

     client         api             pg
       │             │              │
       ├─ POST /pay ▶│              │
       │             ├─ BEGIN ─────▶│
       │             ├─ UPDATE ────▶│
       │             │◀─ ok ────────┤
       │◀─ 200 ──────┤              │

A failure, with the detail moved to a callout:

    󰀄 client ━━▶ 󰖟 nginx ━━▶ 󰒋 app ━━✗━━▶ 󰆼 redis
                                    ¹

    ¹ timeout after 5s: maxclients=10, the pool holds 12

States: transition labels sit in the gutter above their arrow:

    ╭───────╮  submit  ╭──────╮   fill   ╭────────╮
    │ draft │ ───────▶ │ open │ ───────▶ │ filled │
    ╰───────╯          ╰──┬───╯          ╰────────╯
                          │ cancel
                          ▼
                     ╭──────────╮
                     │ canceled │
                     ╰──────────╯

A change, before │ after:

    before                      │  after
    ────────────────────────────┼────────────────────────────
    api ─▶ pg on every request  │  api ─▶ cache ─▶ pg on miss
    p99 140 ms                  │  p99 12 ms

Quantities, numbers right-aligned in their own column:

    p99 latency
    before   ████████████████████████████   140 ms
    after    ██▌                             12 ms

A table, every border and separator in a fixed column:

    ┌─────────────┬──────────────────┬──────────────────┐
    │ topology    │ id allocated by  │ account made by  │
    ├─────────────┼──────────────────┼──────────────────┤
    │ retail      │ idp              │ api              │
    ├─────────────┼──────────────────┼──────────────────┤
    │ pure broker │ broker or engine │ broker           │
    ├─────────────┼──────────────────┼──────────────────┤
    │ cfx         │ engine           │ operator         │
    └─────────────┴──────────────────┴──────────────────┘

Work in flight:

    ███░░ 3/5
    ✓ 1  schema migration
    ✓ 2  tests red
    ◐ 3  backfill script        ← now
    ○ 4  deploy to staging
    ⚠ 5  prod deploy            needs your go-ahead

Files touched:

    src/
    ├── auth/
    │   ├── session.ts      ~  token refresh moved here
    │   └── legacy.ts       -  deleted
    └── api/login.ts        +  magic-link endpoint
