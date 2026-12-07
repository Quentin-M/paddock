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
  `fast`, `advisor`, `slow`, `smol`, `tiny`) across Anthropic, OpenAI and Google models through a
  gateway or native subscriptions.
- **Session recovery & local judge:** sessions automatically resume in their Herdr panes after a
  reboot, and `--judge` optionally gates unsandboxed host commands with a local model.
- **Long sessions that stay cheap and on track:** at 380K tokens, 40K before compaction, the
  agent writes a handoff file and updates its initiative file; both come back verbatim after
  the compaction, in Claude Code and omp alike. `paddock warm` keeps an idle Claude Code
  session's 1h prompt cache warm with short pings, asks for that handoff, then compacts it.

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
| **Competing designs** | `/arena` (parallel candidates + cross-judge + graft), `/interrogate`, `/swarm` & `/swarm-rooms` (multi-harness Redis Streams rooms) |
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
