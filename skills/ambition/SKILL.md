---
name: ambition
description: >-
  Run a slightly delusional, measurement-ratcheted engineering campaign on a real codebase:
  make something 10x-100x faster or leaner, delete half a subsystem without breaking behavior,
  turn past bug fixes into property tests, or extract implicit invariants and prove or break them.
  Use when the user invokes /ambition, /optimize, /10x, or /100x, or asks to make something
  orders of magnitude faster, cut half the code, mine git history into property tests, or prove
  implicit invariants and hunt counterexamples.
---

# Ambition

Reasonable prompts produce 10% tweaks. Slightly delusional prompts force you to compute the
physics floor and delete whole layers of unnecessary work. Unlike `/rethink` (read-only),
`/ambition` executes on the real repo with a hard measurement ratchet and zero regressions.

If the user gives no mode, inspect the repo for 2 minutes, propose the 2-3 highest-leverage
bets with rough ceilings, let them pick, and execute.

## Modes

### `100x` - Make this 10x-100x faster or leaner
- Baseline on production-sized workloads (50 MB logs, 10k rows, real multi-turn sessions), never toys.
- Compute the physics floor first: `min_RTTs * rtt + bytes / bw`, `frame_budget` (8.3/16.7 ms), active working set.
- Target the top buckets (>=80% of cost). Eliminate whole layers: polling -> push, full retention -> sliding window, sync readbacks -> zero-copy/off-tick, redundant rebuilds -> cheap signatures.
- Lock the gain with a regression test asserting the new ceiling.

### `halve` - Delete half the codebase without breaking anything
- Rank modules by non-test LOC and fan-in; pick slices owning >=50% of LOC.
- Lock user-visible behavior with E2E/contract tests before deleting.
- Subtract whole layers in atomic green commits: duplicate paths, dead flags/adapters, 1:1 wrappers, hand-rolled stdlib plumbing. Never delete tests just to make deletions pass.
- Report net `before LOC -> after LOC (-X%)`.

### `bug-properties` - Turn every bug ever fixed into a property test
- Mine `git log --grep="fix"` and closed issues; read real diffs (top 15-40 substantive fixes).
- Cluster by violated invariant (round-trip, state transitions, monotonicity, cache invalidation, layout bounds).
- Generalize each cluster into property/differential tests (`oracle-tests`), not single-input examples.
- Mutation-prove (`mutation-proof-a-test-suite`) that reverting the fix fails the test.

### `invariants` - Find implicit invariants, prove them or find counterexamples
- Inventory unstated cross-boundary assumptions: ordering, cancellation/lifecycle, lock/actor isolation, resource caps, persistence migration, conservation.
- Hunt counterexamples first: reordered events, concurrent awaits, empty/max/NUL inputs, reconnects, mid-flight resizes.
- Classify every invariant in a ledger: **Broken+Fixed** (minimal repro + fix), **Proven** (illegal state unrepresentable in types), or **Guarded** (assertion/property test).

## Rules

1. **Baseline before editing.** Never claim an unmeasured win; if 100x is physically impossible, prove the exact ceiling and hit the highest achievable multiple.
2. **Reject cosmetic churn.** Skip 5-10% micro-tweaks unless they unlock a structural cut. Never drop features or edge cases to hit a number.
3. **Parallelize cleanly.** When work splits across 2-6 disjoint subsystems, fan out in isolated worktrees with an adversarial verifier.
4. **End with a scoreboard:** mode, computed floor, before -> after metrics, structural cuts landed (with SHAs), permanent ratchets added, and remaining headroom.
