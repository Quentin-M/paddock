# paddock

A personal launcher, with devenv + seatbelt/bubblewrap sandbox support, FTS5 transcript archives,
and shared config layer for coding harnesses. Write rules, skills, models and sandbox policies once,
and every harness runs with the same operating loop, shared memory across sessions, and default-deny
isolation.

```
rules/ · skills/ · config/  (+ ~/.paddock/ machine layer)
           │
           ▼
╭──────────────────────╮
│ paddock              │   renders native harness configs + memory hooks + MCP
╰──────────┬───────────╯
           ▼
╭──────────────────────╮
│ devenv sandbox       │   nono (macOS) · bubblewrap (Linux)
╰──────────┬───────────╯
           ▼
   coding harnesses
```

## Capabilities

- **One operating system for every harness:** always-on rules (`rules/`) and on-demand workflows
  (`skills/`) render straight into each harness's native config directory with no shadow dirs.
- **Cross-harness memory:** every session transcript across all harnesses is archived byte for
  byte, indexed with FTS5, recalled automatically on every prompt, and searchable via MCP or CLI.
- **Project-scoped sandboxing:** each launch runs inside the project's `devenv.nix` sandbox
  (`nono` on macOS, `bubblewrap` on Linux) with default-deny files and network, so agents run
  unattended without permission prompts.
- **Cross-family review & model routing:** `config/models.yaml` maps roles (`default`, `review`,
  `fast`, `advisor`, `slow`, `smol`, `tiny`, `router`, `digest`) across Anthropic, OpenAI and
  Google models through a gateway or native subscriptions.
- **Automatic subagent routing & cost ledger:** omp `task` spawns classify into tiers on the
  `router` role and draw arms by uniform A/B until 30 graded outcomes per arm, then Thompson
  sampling; every decision, guard intervention, spend and timing row lands in `ledger.db`.
- **Agent swarms in SQLite:** `paddock swarm` provides daemonless multi-harness rooms, host-relayed
  sandboxed worktree workers routed through the same router and ledger, and a live TUI board.
- **Session recovery & local judge:** sessions automatically resume in their Herdr panes after a
  reboot, and `--judge` optionally gates unsandboxed host commands with a local model.
- **Long sessions that stay cheap and on track:** at 380K tokens, 40K before compaction, main
  sessions write a handoff file and update their initiative file; omp subagents get the same
  handoff warning at 160K tokens (40K before their 200K cap). Both restore verbatim after
  compaction. `paddock warm` keeps an idle Claude Code session's 1h prompt cache warm with short
  pings, asks for that handoff, then compacts it.

## Rules

Always-on instructions loaded into every session and subagent (`rules/`):

| Rule | Focus |
|---|---|
| `autonomy.md` | Autonomous software-factory loop: reframe with upfront KPIs, prototype forks on the Pareto frontier, build red→green, introspect proof, run cross-family `/review`, harden with `/correct` |
| `engineering.md` | Verifiable-first systems engineering: pure core, prod-input replay, budgets before code, access-pattern data structures, zero-alloc hot paths, PostgreSQL/Scylla/Aeron/Kafka discipline, merge gates |
| `security.md` | Boundary validation, fail-closed authz, post-quantum crypto (ML-KEM-768, ML-DSA-65, X25519MLKEM768), secret handling ("use, never see"), and `/leak-check` before egress |
| `subagents.md` | Standalone 5-line briefs (`GOAL`, `CONTEXT`, `SCOPE`, `RETURN`, `DONE`), parallel disjoint-slice fan-out, fresh-by-default retries, context hygiene |
| `memory.md` | How agents search past sessions before answering about prior work and maintain shared per-project `MEMORY.md` topic files |
| `communication.md` | Reply structure and output style (line-1 action/verdict, ASCII diagrams, boxed tables, concise spoken prose, no em-dashes) |

Machine-private rules, skills and `config/devenv.local.nix` live in `~/.paddock/` outside git and
layer on top of this repo.

## Skills

On-demand workflows linked into every harness (`skills/`):

| Category | Skills |
|---|---|
| **Frame & rethink** | `/rethink` (first-principles 3-architecture challenge), `/reframe`, `/refine`, `/architect`, `/sharpen`, `/why` |
| **Ambition & Pareto** | `/ambition` (10x/100x cuts, codebase halving, bug-to-property mining, invariant hunting), `/unslop`, `/no-comments`, `/no-prose` |
| **Competing designs** | `/arena` (parallel candidates + cross-judge + graft), `/interrogate`, `/swarm` & `/swarm-rooms` (multi-harness SQLite rooms) |
| **Verification & proof** | `/proof` (UI/API/CLI/perf evidence capture), `/create-verification-skill`, `/create-formal-verification-skill` (TLA+/Lean/SMT), `/statechart`, `/benchmark-checklist`, `/tdd` |
| **Review & hardening** | `/review` (local-first cross-family headless reviewer panel + GitHub PR thread triage/resolve), `/correct` (turn recurring mistakes into types/lints/CI), `/leak-check` |
| **Ops & specialty** | `/homelab`, `/homelab-add-service`, `/homelab-node-red`, `/herdr`, `/leanrea` (reverse engineering), `/visual-explainer`, `/watup`, `/add-skill` |
| **Engineering principles** | 24 concise `/principle-*` skills (`attack-the-premise`, `laziness-protocol`, `subtract-before-you-add`, `exhaust-the-design-space`, `prove-it-works`, `explain-the-number`, `encode-lessons-in-structure`, etc.) |

## Memory system

Two shared layers accessible to every harness and worktree of a project:

```
╭───────────────────────────╮
│ harness session logs      │
╰────────────┬──────────────╯
             │  detached sync on launch
             ▼
╭───────────────────────────╮
│ archive.db (zstd bytes)   │   lossless store, host-only writes
╰────────────┬──────────────╯
             ▼
╭───────────────────────────╮
│ index.db (SQLite FTS5)    │   turns, tool I/O, and project memory files
╰────────────┬──────────────╯
             ▼
  recall hook · MCP (search, read, sql) · paddock resume
```

- **Automatic recall:** `SessionStart` injects the project's `MEMORY.md` index and latest sessions;
  every prompt runs a bounded recall hook that surfaces matching past turns and notes.
- **Direct search:** every harness gets the `memory` MCP server (`search`, `read`, `sql`) to
  verify past decisions, measurements and commands word for word.
- **Shared topic files:** per-project `MEMORY.md` and `<slug>.md` notes live in one directory
  (`paddock memory path`), read and updated across every harness.
- **Safe pruning & instant restore:** sessions idle for 3 days are pruned from disk only after a
  byte-verified archive sync. `--resume`, `--continue` and `paddock resume [query]` restore pruned
  sessions transparently before launching.

## Subagent routing & cost ledger

Model selection runs per subagent spawn so the main session never switches models mid-conversation
and never loses its prompt cache. An optional `main_ab` list in `config/models.yaml` picks the main
omp model uniformly at launch (when `--model` and resume flags are omitted) and logs a `main.model`
decision attributed to the full session's spend.

```
        task spawn (omp)
               │
               ▼
╭──────────────────────────────╮
│ classifier (@router)         │   routine · standard · demanding
╰──────────────┬───────────────╯   (confidence < 0.7 → standard)
               ▼
╭──────────────────────────────╮
│ paddock route pick           │   uniform until 30 graded/arm,
╰──────────────┬───────────────╯   then Thompson + 10% uniform
               ▼
╭──────────────────────────────╮   fixed:reviewer skips classifier,
│ subagent runs on picked arm  │   stays uniform across arms
╰──────────────┬───────────────╯
               │  fail / cancel → retry as Name~2 one tier up
               ▼
╭──────────────────────────────╮
│ session transcript           │   paddock.decision + paddock.outcome
╰──────────────┬───────────────╯   (with 12-hex config version hash)
               ▼
╭──────────────────────────────╮
│ ledger.db (SQLite)           │   paddock cost ingest · report · dataset
╰──────────────────────────────╯
```

- **Tier classification & Thompson sampling:** `routing:` in `config/models.yaml` defines `tiers`
  (`routine`, `standard`, `demanding`), a `classifier` (`@router`, default `gemini-4-hydrogen`) and
  a confidence `floor` (`0.7`, below which a spawn defaults to `standard`). One batched classifier
  call sorts all eligible `task` items by how open the solution is. Inside a tier,
  `paddock route pick` reads `ledger.db` read-only and draws one arm: a lone arm wins outright,
  multiple arms draw uniformly until every arm has 30 graded outcomes, then Thompson sampling on
  `Beta(passed+1, verified-passed+1)` with 10% uniform exploration. Any error fails open to omp's
  configured model.
- **Escalating retries & manual labels:** when a routed subagent fails or is cancelled, the parent
  gets a stamped retry name (`Name~2`, incrementing on further retries). Spawning under that name
  skips the classifier, runs one tier up, and records `rejected_by` on the failed attempt. In omp,
  `/route accept|reject [id or name]` records a manual grade.
- **Reviewer A/B:** `routing.fixed` (such as `reviewer: [gpt-6.1-sol, gpt-6.2-sol]`) skips the
  classifier and stays on uniform selection regardless of outcome counts, so a reviewer that
  approves everything cannot win the bandit. Reviewer picks are graded only on evidence stamped
  after the verdict: a `PASS` passes when the reviewed work is later confirmed without failing and
  fails if it later fails; `CHANGES_NEEDED` fails when the reviewed work is later accepted without
  retry.
- **Cost guards & subagent handoffs:** `paddock-guard.ts` blocks `bash` file reads (`cat`, `nl`,
  `head`, `tail`, `sed -n`) in favor of `read`, reduces verbose test and build logs (Go, pytest,
  Jest/Vitest/Mocha/Bun, Cargo, Maven, Gradle) to summaries and failing assertions, runs a 50/50
  A/B on large main-session tool outputs (>= 8 KB) between omp's cap and a <= 1 KB `@digest`
  summary while watching 10 turns for refetches, and prepends a command-only brief to `sonic`
  subagents. omp subagents compact at 200K tokens and receive a handoff warning at 160K tokens.
- **Versioned ledger & reports:** every sync writes `cost/config.json` with a 12-hex SHA-256
  version hash per intervention, copied into every `paddock.decision` entry so arm stats and
  reports stay scoped to the active config version. `paddock cost ingest` reads transcripts into
  `ledger.db`, `paddock cost report` prints pass rates with 90% Wilson intervals, `$/PASS`, refetch
  rate, `CHANGES-NEEDED` rate, `$/REVIEW`, median TTFT and decode tok/s (p50/p10), and
  `paddock cost dataset` exports redacted JSON lines.

```sh
paddock cost report --by intervention    # pass rates (90% CI), $/PASS, refetch, CHANGES-NEEDED
paddock cost report --by model           # spend, tokens, context p50/p90, TTFT p50, decode tok/s
paddock cost report --by agent           # breakdown by harness/agent kind with timing
paddock cost dataset --kind route        # redacted decisions and outcomes as JSON lines
```

## Swarm

`paddock swarm` coordinates multi-agent work through durable rooms stored in one SQLite database
(`swarm.db` in WAL mode) with no daemon and no network. Claude Code, omp and sandboxed sessions
share rooms directly.

<img src="docs/swarm-board.png" alt="paddock swarm board: eight agents on five models building a payments ledger" width="100%">

```
╭──────────────────────────────╮
│ coordinator (host or sandbox)│   spawns or queues spawn_requests
╰──────────────┬───────────────╯
               ▼
╭──────────────────────────────╮
│ swarm.db (SQLite WAL)        │   rooms · members · messages · cursors
╰──────────────┬───────────────╯   (board TUI reads swarm.db + live logs)
               │  host relay validates paths, routes model
               ▼
╭──────────────────────────────╮
│ workers & verifier (sandbox) │   own git worktrees, one token per turn
╰──────────────┬───────────────╯
               │  host worker loop grades verdicts
               ▼
╭──────────────────────────────╮
│ swarm-journal/journal.db     │   host-only → ingested into ledger.db
╰──────────────────────────────╯
```

- **Durable rooms & per-member cursors:** members `join` a room, publish `state` (`--doing`),
  `send` targeted (`--to`, `@group`, `all`, `--cc`) or typed (`msg`, `question`, `verdict`, `fyi`,
  `stop`, `done`) posts, and read via `poll` or blocking `wait` (`--wake-kinds`, `--kind`; exit
  `0` delivered, `10` timeout, `11` shutdown). `inbox`, `tail`, `history`, `thread` and `search`
  inspect messages without advancing cursors; `notes` (up to 16 KB) persist across respawns;
  `room roll <old> <new>` moves roster and notes and redirects old-room commands.
- **Sandboxed workers, host-relayed spawns:** `paddock swarm spawn` starts a headless worker in its
  own git worktree, always inside a devenv sandbox. A coordinator on the host starts it directly; a
  sandboxed one queues a request in `spawn_requests`, and the launcher on the host checks that the
  coordinator's sandbox may write the workspace and read the brief, and that the harness and model
  are in `config/models.yaml`, before starting the worker loop. Workers run their brief, sleep on
  `wait` between turns, and resume their own session on respawn.
- **Shared router, proven verdicts:** a spawn without `--model` goes through the same `routing:`
  block. A `verifier` draws from `routing.fixed.reviewer`, a `deep` worker from `demanding`, and
  any other worker has the `router` classifier tier its track brief (low confidence falls back to
  `standard`). The pick runs `route.Choose` over the `swarm/1` outcomes in `ledger.db`. With no
  `--harness` a routed spawn runs omp, so its own subagents are routed too; `--harness claude`
  keeps only Anthropic arms. A classifier failure falls back to the role's model. The host
  journals every decision in `swarm-journal/journal.db`, which no sandbox can write, and
  `paddock cost` ingests it into `ledger.db`. Each turn gets a fresh secret (`SWARM_TURN_TOKEN`)
  and its posts carry an HMAC-SHA256 proof of it. A `PASS` or `CHANGES_NEEDED` verdict grades the
  workers it names, and the verifier's own pick, only when the proof matches that verifier turn.
- **Live TUI board:** `paddock swarm board` opens a picker of live rooms (`--room R` opens one
  directly, `--once` prints a snapshot, `--bell` rings on questions, failures and done). It shows
  a card per member (state and time in it, unread count, tokens and dollars tailed from its
  session transcripts, model, current task), the spawn queue, posts with threads, find and
  per-member filters, the selected post in full, worker logs, and a compose line (`m`).

```sh
export SWARM_ROOM=auth SWARM_AGENT=coordinator
paddock swarm join --as coordinator --role coordinator --harness omp
paddock swarm title "Auth refactor"
paddock swarm spawn --as auth-db --track "Sessions" --workspace ../wt/auth-db --brief brief.md
paddock swarm spawn --as verifier --role verifier --workspace ../wt/auth-db
paddock swarm wait --wake-kinds question,verdict,done,system --timeout 1800
paddock swarm board                      # pick a live room, watch it
paddock swarm verify auth-db && paddock swarm done "Verified and merged."
```

## Sandbox & launch

```sh
paddock                     # launch default harness in the project's sandbox
paddock --model review      # launch with a specific role or model id
paddock --no-sandbox        # run on the host with the harness's own approvals
paddock --judge             # run on the host gated by the local command judge
```

Each project's `devenv.nix` (or `config/devenv.nix` when none exists) declares its packages and
`sandbox` grants: writable paths, allowed hosts, browser origins, and opt-in host bridges
(`isolation.ssh`, `isolation.aws`, `isolation.kube`, `isolation.github`, `isolation."1password"`,
messaging). Startup configs, skills and hooks stay read-only inside the sandbox. Changes
to a project's `devenv.nix` show a diff for one-key approval before launch.

## Commands

| Command | Does |
|---|---|
| `paddock sync` | Force re-render of harness configs, rules and skill links |
| `paddock doctor` | Check harness binaries, sandbox enforcer, gateway and state |
| `paddock [--claude\|--omp] [--model M] cache` | Send each agent a one-line prompt through its gateway or subscription and print the TTL its cache write got; exit 1 on a 5-minute write |
| `paddock resume [query]` | Search past sessions across all harnesses, restore if pruned, and resume |
| `paddock memory search\|read\|sql\|status\|sync\|check` | Query, inspect, verify or sync the transcript archive and FTS5 index |
| `paddock enter [cmd]` | Enter the project's devenv shell (sandboxed when enabled) |
| `paddock approve` | Trust the current project's `devenv.nix` non-interactively |
| `paddock hook zsh` | Print the zsh `cd` hook for automatic devenv entry |
| `paddock audit\|transcript\|replay` | Inspect past `nono` sandbox sessions (macOS) |
| `paddock diagrams <file.md>` | Lint box-drawing diagrams in Markdown files |
| `paddock judge fetch\|train\|gate\|bench` | Manage and benchmark the local command judge |
| `paddock cost ingest\|report\|dataset` | Ingest transcripts and swarm journal into `ledger.db`, report spend/routing/speed, or export redacted JSONL |
| `paddock route pick` | Draw a model arm for a routing tier from `ledger.db` stats (JSON stdin/stdout) |
| `paddock swarm <subcommand>` | SQLite agent rooms: `rooms`, `title`, `join`, `state`, `roster`, `send`, `poll`, `wait`, `inbox`, `tail`, `history`, `thread`, `search`, `notes`, `verify`, `stop`, `done`, `stats`, `board`, `room roll`, `archive`, `unarchive`, `clear`, `logs`, `spawn`, `doctor` |
