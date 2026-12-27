<p align="center">
  <img src="docs/assets/banner.svg" alt="paddock: One sandboxed operating layer for coding agents" width="100%">
</p>

**paddock** is one harness-agnostic operating layer for coding agents. Write your rules, workflows,
model roles, and sandbox boundaries once, and every harness runs with the same engineering loop,
shared memory across sessions, default-deny isolation, and automatic cost control.

Coding agents normally live as separate silos: each keeps its own prompts, forgets what other
sessions learned, interrupts you with permission dialogs, and spends frontier tokens on routine
chores. paddock sits underneath Claude Code, omp, and any harness added through its driver registry,
giving all of them one config, one sandbox boundary, one memory, and one cost-aware router.

## Contents

- [System overview](#system-overview)
- [Sandbox on demand](#sandbox-on-demand)
- [Memory that spans every session](#memory-that-spans-every-session)
- [Automatic model routing with A/B testing](#automatic-model-routing-with-ab-testing)
- [Cost ledger and guardrails](#cost-ledger-and-guardrails)
- [Offline model evals](#offline-model-evals)
- [Agent swarms](#agent-swarms)
- [Long sessions and handoff](#long-sessions-and-handoff)
- [One config for every harness](#one-config-for-every-harness)
- [Rules and skills](#rules-and-skills)
- [Getting started](#getting-started)

## System overview

<p align="center">
  <img src="docs/assets/overview.svg" alt="Paddock system overview: config layers, host launcher, optional security classifier, devenv sandbox with harnesses and drivers, memory, model router, and swarms" width="100%">
</p>

## Sandbox on demand

`paddock --sandbox` runs the agent inside the project's `devenv.nix` sandbox (`nono` on macOS,
`bubblewrap` on Linux), with default-deny filesystem and network rules. Because the OS enforces
the boundary, agents run unattended with zero permission prompts. Without `--sandbox`, the agent
runs on the host with its own approvals. Swarm workers always run sandboxed.

<p align="center">
  <img src="docs/assets/sandbox.svg" alt="paddock --sandbox: devenv.nix policy and Nix toolchain, diff-checked paddock launch, nono on macOS and bubblewrap on Linux, default-deny filesystem and allowlisted network proxy, unattended agent run, and optional host security classifier" width="100%">
</p>

- **Explicit project grants:** each project declares its own writable directories, allowed hosts
  (routed through a proxy, with L7 method and path rules on macOS), browser login origins, and
  opt-in bridges for SSH, GitHub, AWS, Kubernetes, 1Password, clipboard, and cross-session
  messaging.
- **Tamper-resistant startup:** agent configs, skills, hooks, and key helpers stay read-only inside
  the sandbox so a compromised run can never plant code that executes on the host later.
- **Diff-checked policy changes:** edits to a project's `devenv.nix` display a diff for one-key
  approval before the next launch.
- **Host security classifier option:** when a task must run directly on the host outside the
  sandbox, paddock can gate every command with a local security classifier model instead of falling
  back to manual click-throughs.

## Memory that spans every session

Past decisions, benchmark numbers, and tricky fixes should survive across harnesses, git worktrees,
and weeks of work. paddock archives every session transcript losslessly, indexes it with SQLite
FTS5, and surfaces relevant context automatically.

<p align="center">
  <img src="docs/assets/memory.svg" alt="Cross-harness memory pipeline: session logs and project notes flow into lossless zstd archive and FTS5 index, powering automatic recall, MCP search, and instant restore" width="100%">
</p>

- **Automatic recall:** new sessions open with the project's `MEMORY.md` index and recent sessions;
  every prompt runs a bounded recall hook that pulls in past turns matching the prompt's rarest
  terms without repeating leads already shown.
- **Direct verification via MCP:** every harness receives a memory MCP server with search, verbatim
  turn reading, and read-only SQL so agents verify past work word for word instead of guessing.
- **Shared project notes:** per-project topic files live in one shared directory read and updated
  by every harness and worktree.
- **Safe pruning and instant restore:** transcripts idle for three days are pruned from disk only
  after a byte-verified archive sync, and resuming any past session restores them transparently.

## Automatic model routing with A/B testing

Frontier models shine on open-ended design and debugging, while routine edits and command runs cost
a fraction on smaller models. paddock routes each subagent spawn to the cheapest tier that passes
and measures every pick against real outcomes.

<p align="center">
  <img src="docs/assets/router.svg" alt="Automatic subagent model routing, A/B testing, runtime cost guards, and versioned SQLite cost ledger" width="100%">
</p>

- **Prompt cache stays intact:** routing runs per subagent spawn, so the main session keeps one
  model for the whole conversation and holds its prompt cache. An optional launch-time A/B splits
  new main sessions evenly across candidate models.
- **Cheap tier classification:** a small router model sorts each subagent assignment into routine,
  standard, or demanding by how open the solution is, falling back to standard when confidence is
  low.
- **Uniform A/B to Thompson sampling:** inside a tier, candidate models split traffic evenly until
  each arm reaches 30 graded outcomes, then shift to Thompson sampling with 10% ongoing exploration.
  Any routing error fails open to the harness's default model.
- **Automatic escalation:** if a routed subagent fails or gets canceled, retrying it skips the
  classifier, moves one tier up, and records the rejection against the failed arm.
- **Unbiased reviewer A/B:** code reviewers skip the classifier and stay on uniform splits, graded
  only on evidence recorded after their verdict, so a rubber-stamp reviewer can never game the
  bandit.

## Cost ledger and guardrails

Routing only works when you measure real cost per passing task and cut wasted tokens at the source.
paddock pairs runtime guards with a versioned SQLite ledger that tracks every decision, guard
intervention, dollar spent, and latency sample.

- **Version-scoped reporting:** every recorded decision carries a hash of the active routing and
  guard config, so reports compare apples to apples across pass rate (with 90% Wilson intervals),
  cost per pass, refetch rate, review rates, median time to first token, and decode throughput.
- **File-read redirect:** shell commands that only read worktree files are redirected to the native
  read tool so files stay structured and line-bounded.
- **Test and build log reduction:** verbose output from Go, pytest, Jest, Vitest, Mocha, Bun,
  Cargo, Maven, and Gradle collapses down to pass counts, failing test names, and assertion lines.
- **Narrow runner briefs:** test-runner subagents receive a tight brief instructing them to run the
  command and return counts and failures without burning turns reading source or diagnosing.
- **Keep working while a job runs:** an agent that waits or stops beside a running job gets one note
  per job sending it to the work that does not depend on the result.
- **Proof before push:** a `git push` or a "tests pass" claim is questioned once when code changed
  after the last passing check, or when that check failed.

## Offline model evals

Live A/B data takes time to accumulate and only compares models already in a tier. `paddock eval`
measures how well candidate models handle real systems engineering work before traffic reaches them,
running each model pinned and headless inside an isolated git worktree and storing every trial in
the same SQLite ledger.

- **Verified task bank:** tasks span Go, Zig, and Java across regression and capability suites, each
  shipping a compiling fixture repo, a reference solution, and hidden graders. A validation check
  proves the reference passes every grader and the bare fixture fails before a task can run.
- **Outcome-first graders:** hidden tests, race and linearizability checks, and benchmark budgets
  grade the finished worktree after the agent stops, never the path it took. An optional LLM rubric
  grader scores over-engineering against the reference diff and excludes unknown verdicts from pass
  and score.
- **Capability vs reliability:** reports separate **pass@k** (chance at least one of *k* trials
  passes, measuring ceiling capability) from **pass^k** (chance all *k* trials pass, measuring
  production reliability), alongside 90% Wilson intervals on pass@1, cost per pass, median duration,
  decode throughput, and a suspect flag for tasks with zero passes across every model.

## Agent swarms & Overmind

When a feature splits cleanly across files, `paddock swarm` lets a coordinator spin up headless
drones (worker, deep, verifier) in parallel git worktrees, attach to Overmind hubs for low-frequency
cross-engineer coordination, and drive external UIs like Herdr over a transactional JSON/NDJSON CLI
API.

<p align="center">
  <img src="docs/assets/swarm.svg" alt="Swarm architecture: coordinator, daemonless SQLite room, host spawn relay, sandboxed worktree drones, verifier with signed verdicts, Overmind uplink, and JSON/NDJSON data API" width="100%">
</p>

- **Daemonless SQLite swarms:** rooms, members, threads, per-member read cursors, search, and
  persistent drone notes live in one SQLite WAL database shared directly by host and sandboxed
  sessions across harnesses.
- **Host or sandboxed coordinator:** a coordinator on the host spawns drones directly. A sandboxed
  one queues spawn requests, and the host launcher checks workspace grants, brief access, and
  allowed models before starting each drone in its own git worktree.
- **Shared router and signed verdicts:** a drone spawned without a model goes through the same
  router and ledger, and verifier drones draw from the reviewer models. Each turn gets a fresh
  secret and signs its posts with it, so only verdicts with a valid signature grade the picks they
  name.
- **Overmind hubs (Queens-compatible):** attach local swarms to remote or local Overmind hubs
  (`~/.paddock/config/swarm.yaml`, `@hub/room` addressing) with automatic coordinator status sync,
  30s heartbeats, and an optional built-in Go hub server (`paddock swarm serve`). Peer questions,
  handoffs and locks start a turn in the omp or Claude Code session that attached, even an idle one
  outside any swarm. Local drone chatter never leaves SQLite.
- **Transactional data API:** `paddock swarm snapshot --all` returns a single WAL-consistent JSON
  frame with an event watermark `seq`; `paddock swarm events --since SEQ` streams live NDJSON
  updates with automatic resync detection for Herdr or custom dashboards.
## Long sessions and handoff

Long engineering sessions degrade when compaction drops working state or when an idle session loses
its prompt cache. paddock manages both automatically across harnesses.

<p align="center">
  <img src="docs/assets/handoff.svg" alt="Long sessions and handoff: context grows to 380K main or 160K subagent warning, agent writes handoff and initiative files, compaction runs, both files restore verbatim, plus idle cache warming and reboot recovery" width="100%">
</p>

- **Proactive handoffs before compaction:** main sessions get a single prompt at 380K tokens (40K
  before compaction) to write a compact handoff note and update their initiative file. Subagents in
  omp get the same warning at 160K tokens ahead of their 200K cap.
- **Verbatim restore:** right after compaction, hooks inject both files straight back into context
  so the agent picks up without losing track of modified files or remaining steps.
- **Idle cache warming:** for Claude Code sessions, a background warmer holds the one-hour prompt
  cache alive with short pings while idle, requests a clean handoff on the final cycle, and then
  compacts.
- **Reboot recovery:** sessions running inside Herdr panes resume cleanly after a machine reboot.

## One config for every harness

Your engineering rules, on-demand skills, model catalog, and sandbox policy live in one repository
and render straight into each harness's native home directory on launch. Private work config layers
cleanly on top without touching git.

<p align="center">
  <img src="docs/assets/config.svg" alt="One config for every harness: shared repo layer plus private machine layer rendered by paddock sync on launch into Claude Code, omp, and extensible harness drivers" width="100%">
</p>

- **Native rendering:** every harness reads its own standard config path with zero wrapper
  directories or duplicate copies to drift out of sync.
- **Role-based model catalog:** skills and agents refer to roles like default, review, fast, smol,
  advisor, and router across Anthropic, OpenAI, and Google models, routed through a gateway or
  native subscriptions.
- **Two-layer overrides:** machine-specific rules, skills, and local sandbox extras live in
  `~/.paddock/` outside git and merge cleanly over the shared repo.
- **Extensible driver registry:** built-in drivers cover Claude Code and omp, and adding another
  harness takes a single self-registering driver file.

## Rules and skills

Six always-on rules load into every session and subagent:

- `autonomy` - autonomous loop: frame with KPIs, prototype forks on the Pareto frontier, build
  red-to-green, introspect proof, run cross-family review, and harden with lints.
- `engineering` - verifiable-first systems engineering: pure core, prod-input replay, upfront
  budgets, access-pattern data structures, zero-alloc hot paths, and database discipline.
- `security` - boundary validation, fail-closed authz, post-quantum cryptography, secret handling
  without exposing values, and pre-egress leak checks.
- `subagents` - standalone five-line briefs, disjoint parallel fan-out, fresh-by-default retries,
  and idle-agent hygiene.
- `memory` - searching past sessions before answering about prior work and keeping per-project
  topic notes clean and current.
- `communication` - action-first replies, crisp diagrams, boxed tables, and direct spoken prose.

Over 60 on-demand skills link into every harness:

| Category | Workflows |
| --- | --- |
| Frame and rethink | First-principles architecture challenges, reframing, interactive spec refinement |
| Ambition and Pareto | 10x structural cuts, codebase trimming, comment and prose cleanup |
| Competing designs | Parallel candidate arenas with cross-judging, interrogations, multi-agent swarms |
| Verification and proof | UI/API/CLI evidence capture, TLA+/Lean formal verification, statecharts, benchmarks, TDD |
| Review and hardening | Cross-family local review panels, PR thread triage, turning recurring bugs into lints, leak checks |
| Ops and specialty | Homelab services and Node-RED flows, Herdr pane orchestration, reverse engineering, diagrams |
| Engineering principles | 24 focused principle skills covering premise checks, root-cause fixes, boundaries, and proof |

## Getting started

paddock installs alongside the `q` workspace (self-building its Go binary when sources change).
From any repository, run `paddock` to sync configs and launch omp inside the
project's sandbox; pass `--claude` to run Claude Code instead (or set `HARNESS_DEFAULT`), `--model` to choose a role or
model, or `--judge` to run on the host behind the local security classifier.
