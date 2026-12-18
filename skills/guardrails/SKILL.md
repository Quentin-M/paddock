---
name: guardrails
description: "Mine this repo's paddock memory sessions for repeat agent mistakes, reviewer concerns, and user steerings, then encode the repeats as durable checks. Use for '/guardrails': scope the last 14 days, verify real turns, keep only repeat machine-checkable patterns, climb the enforcement ladder, and wait for the pick."
disable-model-invocation: true
---

# Guardrails

Turn the mistakes agents keep making in this repo into checks that fail before Q has to repeat himself.

## 1. Scope

Current workspace, last 14 days by default. Never search other projects (`--all`) unless Q asks. State the window before searching.

## 2. Mine repeat signals

Use the `memory` MCP tools (`search`, `read`, `sql`) or `paddock memory`.

- `sql`: list sessions and counts, cluster candidate patterns.
- `search`: find turns by phrase across both human steerings/corrections and reviewer/tool failure clusters.
- `read`: read the actual turns around every hit. Never trust snippets.

Cite evidence as `session#seq`.

## 3. Filter ruthlessly

Keep only patterns that happened 2+ times AND are machine-checkable. Drop one-offs and pure human-judgment calls.

## 4. Climb the enforcement ladder

`architecture & types > lint / CI rule > behavioral / regression test > harness hook`

Never prose, comments, or `AGENTS.md`.

## 5. Present candidates

Rank by repeat count, then show a compact table: pattern, evidence `session#seq`, proposed check, target file. Wait for Q's pick unless Q already asked to apply them.

## 6. Apply each approved guardrail

Write the check, prove it catches the bad pattern (red, then green), and run the repo's lint/test suite.

**Reply:** the ranked table, then per applied guardrail the check, its red/green proof, and the suite result.