# Refine Reference

Operational details for [SKILL.md](SKILL.md): sealed blind-collision recipes across harnesses, the project build contract, the fresh-builder diff check, and recording taste misses.

## 1. Sealed blind collision

### Step 1: Seal your framing first

Write two lines privately (in your reasoning or scratchpad) before calling another model:
- Problem statement (artifact-free)
- Boldest cut or move you would make

### Step 2: Send the artifact-free prompt

Strip every UI noun, page name, or proposed mechanism from the user's request. Send only the underlying goal and hard constraints to a **different model family** (Claude <-> Codex/GPT <-> Gemini):

```text
Goal (artifact-free): <what needs to become true for the user>
Hard constraints: <only real repo/domain constraints, no proposed solution>

Do NOT design a full solution. In 6 lines max:
1. Restate the real underlying problem (or tell me the premise is flawed).
2. Name the biggest thing that should be deleted or avoided completely.
3. Name the one non-obvious move that would make this feel inevitable.
```

### Harness recipes (pick a contrasting model family)

From any harness here, ask the `review` role, a model family none of the harnesses' defaults use,
read-only:

```sh
omp -p --no-session --no-skills --tools read,grep,glob \
  --model "$(omp config get modelRoles | jq -er .review)" "<prompt>"
```

### Solo fallback (no second model family reachable)

Run a forced opposite-constraint pass on yourself before proposing anything. Pick the constraint that most directly attacks your reflex:
- "Solve this with zero new UI, settings, or commands."
- "Solve this in half the files and zero new abstractions."
- "Assume the user only touches this once a month and forgets how it works every time."

## 2. Project build contract template

Write to the repo's existing spec directory (`docs/specs/`, `docs/design/`, or `docs/adr/`) as `YYYY-MM-DD-<slug>.md`. Omit empty sections.

```markdown
# <Title>

**Goal (artifact-free):** <one sentence>

## Approaches considered
- **Reflex (rejected / kept):** <the obvious median solution> -> <why beaten or kept>
- **Alternative:** <genuinely different world> -> <tradeoff>
- **Chosen:** <approach> -> <why it wins>

## Design
<ASCII diagram, state machine, or concrete layout>

- **<Decision>:** <choice> - because <reason>.

## Refusal list (explicitly NOT building)
- <cut scope, anti-goal, or generic slop pattern we refuse to ship>

## Assumptions (reversible defaults taken without asking)
- <one line each>

## Left to the builder
- <boundaries the implementer owns freely>
```

## 3. Fresh-builder diff check (projects)

Before asking the user to approve a project-sized contract, hand **only the contract file** (never the conversation history) to a fresh subagent or cold read-only run with this prompt:

```text
Read ONLY this spec contract. Do not guess from outside context.
Return strictly:
1. The exact file tree you would create or modify.
2. The E2E test names you would write first.
3. Every assumption you had to invent because the contract left it ambiguous.
Keep it under 30 lines.
```

Diff the returned tree, test names, and invented assumptions against your actual intent:
- Matches intent -> contract is sharp; present it to the user.
- Unexpected file, wrong boundary, or missing failure path -> patch the contract before showing it.
- Invented assumption that fails the bet rule -> surface it as one final single-axis fork.

## 4. Recording taste misses

When the user rejects a stated assumption or picks against your prediction on a creative, UX, or architectural fork, that miss is high-signal taste data. Save it immediately so future sessions do not repeat the miss:

- **Personal cross-repo taste** (visual style, interaction ergonomics, naming, tolerance for ceremony): save to your agent's durable cross-session memory store (or global instructions file).
- **Repo-specific taste** (domain conventions, product voice, architectural refusals): append to the repo's `CONTEXT.md`, `AGENTS.md`, or `CLAUDE.md` when appropriate.

Keep each taste rule to one concrete line:
`<context>: prefer <X>, refuse <Y> (source: <short reason>).`
