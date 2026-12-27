---
name: review
description: "Use for \"/review\", \"review loop\", \"get this clean\", or a PR URL with review threads. Runs a headless reviewer from another model family over local changes or a PR, triages findings, and loops until clean."
argument-hint: "[--worktree | --branch <base> | <pr>] [--exclude <family> | --all-families] [--models m1,m2] [--focus text]"
disable-model-invocation: true
---

# review

Local-first cross-family review loop (no GitHub PR required). Read-only headless reviewers from
another model family than the author audit the diff against `references/reviewer-prompt.md` and emit
findings sorted by severity and location.

```
 scope ─▶ review.py run ─▶ triage ─▶ fix batch ─▶ verify
   ▲                                                │
   └───────────── re-run, cap 6 rounds ◀────────────┘
```

Tool: `$RV/review.py` (in `scripts/` next to this file; `--help` for flags).
- **Scope:** defaults to `--worktree` if dirty, else `--branch <default>`; pass a PR number/URL for GitHub PRs.
- **Reviewers:** omp's `review` and `default` roles, minus your session's model family (`REVIEW_AUTHOR_MODEL`, set by paddock per harness): a Gemini session gets GPT, a Claude session gets GPT + Gemini. Override with `--exclude`, `--all-families`, or `--models`.
- **Exit 2:** too few usable reviewers; report failures and stop (never fake a pass).

## Loop

1. Run `$RV/review.py run [scope]` in background.
2. Dedup and verify every `blocker` and `major` finding at `file:line` using the triage table; fix `minor` items only when provably real and cheap.
3. Apply fixes in one batch, re-run covering behavioral tests, and re-run step 1 until `happy: true` or round 6.

## Review feedback triage

Reviewer and bot feedback is a proposal, never a spec:

| Class | Test | Action |
|---|---|---|
| `fix` | provable defect, Pareto/simplicity win, or rule breach inside scope | fix it (reply + resolve on PR) |
| `dismiss` | wrong, noise, already covered, or objects to intended behavior | rebut with `file:line` or test evidence |
| `ask Q` | changes agreed design or grows scope (new API, abstraction, files, modules) | no code change; coalesce into one batch |

Coalesce all `ask Q` items per round into one table (finding, change, diff size, recommendation; line 1 = decision Q must make). A fix growing the diff well past its own lines is a design change.

## Guardrails

- **No flip-flopping:** rebutted finding raised again by >= 2 reviewers → escalate to Q.
- **Round cap 6:** new real defects at round 6 → design needs `/rethink`; stop and report.
- **Funds/security/invariants** (`INVARIANTS`, P1/P2): fix or escalate, never dismiss on taste.
- **Never weaken valid behavioral tests** (deleting useless unit-test bloat covered behaviorally is fine).
- **Ask Q** before touching auth/security config, token claims, certs, signing keys, credential scopes, CODEOWNERS or branch protection.

## GitHub PRs

Only when working with a GitHub PR:
- **Open:** feature branch only, commit, `git push -u`, `gh pr create` (no `--draft`). Terse body: what, why, current state, verification proof.
- **Resolve every answered thread:** reply only via `$RV/review.py pr reply <thread-id> --resolve <<'EOF' ... EOF` (never bare `gh api`). Exception: human pushback you disagree with (reply only, leave open). Never dismiss a human review without Q's say-so.
- **Triage PR threads:** `$RV/review.py pr state <pr>` → apply triage table (`ask Q` stays open until Q answers). Before finishing, `pr state` must show no unresolved thread whose last author is you.

## Report

Scope + head, models used, rounds, final findings, changes per round, rebuttals worth Q's eyes, and remaining `ask Q` / open human threads.
