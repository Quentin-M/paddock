# paddock

`paddock` starts a coding agent (Claude Code, omp, Codex, opencode) inside the sandbox of the
project it runs in. One shared config renders into each agent's native format: a rule, skill or
model is written once.

```
rules/ · skills/ · AGENTS.md · config/
+ the superproject's .agents/ and HARNESS_LAYERS
│
▼
╭──────────────────────╮
│ agents/              │   render native config into $HARNESS_STATE
╰──────────┬───────────╯
           ▼
╭──────────────────────╮
│ sandbox/             │   devenv + nono (macOS) or bubblewrap (Linux):
╰──────────┬───────────╯   the project's devenv.nix, else config/devenv.nix
           ▼
Claude Code · omp · Codex · opencode
```

On top of that every agent gets:

- every past session of every agent, archived byte for byte and searchable from any agent
- Claude sessions that come back in their Herdr.app panes after a reboot
- omp built from our fork, pinned as a submodule

## Layout

```
paddock/
├── AGENTS.md           persona and layer precedence
├── rules/              always-on rules, one topic per file; communication.md
│                       is the reply style, also sent through each agent's style slot
├── skills/             ours + pstack + STRML (vendor.sh pins)
├── config/             base layer config; a later layer's file replaces it
│   ├── models.yaml     model ids, roles, the gateway
│   ├── devenv.nix      the sandbox where a project has none (+ devenv.lock)
│   ├── omp.yml         omp config defaults
│   ├── swarm.yaml      swarm seats: each worker launches through paddock
│   └── herdr/          herdr TUI and Herdr.app config
├── src/                Go: the paddock binary
│   ├── paddock.sh      builds on change, then execs
│   ├── agents/         one driver per agent, behind one interface
│   ├── sandbox/        devenv under nono or bubblewrap, approvals, policy
│   ├── config/         layers and models
│   ├── memory/         session archive, index, recall, memory tools
│   ├── herdr/          session records for reboot resume
│   └── judge/          the opt-in local command judge
├── judge/              judge data: gate, corpus, fine-tune, extension
└── vendors/omp/        submodule: our oh-my-pi fork, branch qmachu
```

Generated config goes to the state dir (`$HARNESS_STATE`, default `~/.local/state/harness`).
Nothing is written into `~/.codex`, `~/.omp` or `~/.agents`; `--resume <id>` still finds the
sessions bare omp wrote.

Paddock's claude keeps its own config and shares its sessions with a bare `claude`:

```
$HARNESS_STATE/claude/
├── settings.json  CLAUDE.md  skills/ ...   paddock's own, rendered each launch
├── projects/      ─▶ ~/.claude/projects/   transcripts, memory
├── file-history/  ─▶ ~/.claude/...         rewind
├── tasks/         ─▶ ~/.claude/...         task lists
├── paste-cache/   ─▶ ~/.claude/...         pastes
└── sessions/      ─▶ ~/.claude/...         running sessions, for messaging
```

Either claude resumes, continues, rewinds and lists the other's sessions, and with
`claude.messaging` they message each other. The first launch moves what paddock's store holds
into `~/.claude`. A file both hold with different content keeps that entry paddock's own, and
every launch names the file until the two agree. A sandbox writes these folders, so a sandboxed
agent reads bare claude's transcripts and writes the memory it loads.

## Start

```
paddock ─┬─ (default)          Claude Code
         ├─ --omp              omp: inline images, /goal, task agents
         ├─ --codex            Codex
         └─ --opencode | --oc  opencode, its own config
```

| Flag | Where it runs | Approvals |
|---|---|---|
| (none) | the project's sandbox | none: claude `--dangerously-skip-permissions`, omp `--approval-mode=yolo`, codex `--dangerously-bypass-approvals-and-sandbox` |
| `--no-sandbox` | the host | the agent's own: claude `--permission-mode auto` |
| `--judge` | the host | omp only: the local judge gates every command ([judge/README.md](judge/README.md)) |

A flag the user passes wins over the launcher's. `$HARNESS_DEFAULT` picks the agent a bare
`paddock` starts.

## Sandbox

```
╭───────────────────╮
│ paddock in a dir  │
╰─────────┬─────────╯
          ▼
╭───────────────────╮   nearest devenv.nix at or above the dir,
│ project           │   else config/devenv.nix copied into the state dir
╰─────────┬─────────╯
          ▼
╭───────────────────╮   new or changed: a coloured diff, then one key
│ approve           │
╰─────────┬─────────╯
          ▼
╭───────────────────╮   sandbox.enable: default-deny, see below
│ run               │   no sandbox.enable: the devenv env on the host
╰─────────┬─────────╯
          ▼
╭───────────────────╮   every process killed, the session dir deleted
│ tear down         │
╰───────────────────╯
```

A project's `devenv.nix` holds its packages and its `sandbox` block: readable and writable paths,
reachable hosts, browser origins, ports, 1Password secrets, Keychain and clipboard. `paddock`
adds what the agents need: each agent's binary and state dir, the layers its skills link into,
the gateway and login hosts, omp's keyless web search engines, and Claude's remote MCP servers
with the OAuth hosts each advertises (read from Claude's config at launch, the discovery cached a
day) and the local marketplaces its plugins run from. What an agent loads at startup
(`settings.json`, `config.toml`, omp's `models.yml` and native addon, skills, hooks) stays
read-only inside, so nothing in a sandbox plants code that runs on the host later. The default `config/devenv.nix` opens
`~/workspace` read-write and turns on the switches below. A launch from a dir no grant covers is
refused. Unfree packages are allowed in every project.

`# input <name>: <url>` lines in `devenv.nix` stand in for a `devenv.yaml`: paddock writes them to
`devenv.local.yaml`, which devenv merges over the project's own `devenv.yaml` key by key and locks
in `devenv.lock`. `# input nixpkgs: github:NixOS/nixpkgs/<commit>` pins nixpkgs; any other name is
read as `inputs.<name>`. `devenv update <name>` bumps one. paddock refuses to touch a
`devenv.local.yaml` it did not write.

One policy, two enforcers:

```
┌────────────────────┬──────────────────────────┬──────────────────────────────┐
│                    │ macOS: nono              │ Linux: bubblewrap            │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ files              │ kernel rules: a path     │ a mount namespace with       │
│                    │ not granted fails        │ only the OS, /nix, grants    │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ read-only inside   │ a deny rule, even for    │ a read-only mount; a path    │
│                    │ a path not there yet     │ absent before: moved aside   │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ network            │ nono's proxy; TLS seen   │ loopback only; paddock's     │
│                    │ for method+path rules    │ proxy outside, whole hosts   │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ processes          │ Seatbelt keeps signals   │ PID namespace, dies with     │
│                    │ inside the sandbox       │ the launcher                 │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ terminal           │ Seatbelt refuses TIOCSTI │ a seccomp filter refuses     │
│                    │                          │ TIOCSTI and TIOCLINUX        │
├────────────────────┼──────────────────────────┼──────────────────────────────┤
│ macOS only         │ Keychain, clipboard,     │ -                            │
│                    │ 1Password, browser,      │                              │
│                    │ recording                │                              │
└────────────────────┴──────────────────────────┴──────────────────────────────┘
```

Linux needs unprivileged user namespaces: `paddock doctor` says when the kernel or AppArmor
blocks them (Ubuntu 24.04 does, for any bwrap but its own: set `SBX_BWRAP=/usr/bin/bwrap`).

These switches share part of the laptop on purpose, each read off this machine's own config at
launch:

| Switch | Opens | Cost |
|---|---|---|
| `isolation.ssh` | `$SSH_AUTH_SOCK`, `~/.ssh/config` and `known_hosts`, the signing key and allowed signers git's config names (a symlinked key where it points); ssh runs through the session proxy (`paddock tunnel`) to a `network.allow` host | the sandbox signs with every key the agent holds, and can copy the git signing key |
| `isolation.aws` | `~/.aws` read-only, its SSO and CLI caches writable, `*.amazonaws.com` and `*.awsapps.com`, `AWS_PROFILE`/`AWS_REGION`; `aws sso login` opens the portal and OIDC page of each `sso_region` and gets its callback on a loopback port (macOS) | the sandbox acts on AWS as your profiles |
| `isolation.kube` | `~/.kube` and `$KUBECONFIG` read-only, `~/.kube/cache` writable, every cluster's API server | the sandbox acts on your clusters; EKS needs `isolation.aws` for its token |
| `isolation.github` | GitHub's hosts, `~/.config/gh` read-only, `GH_TOKEN`/`GITHUB_TOKEN`; on macOS the login Keychain, where gh keeps its token | the sandbox acts on GitHub with your token's scopes: push, comment, merge. `gh auth login`/`refresh` run outside |
| `isolation."1password"` | op reaches the 1Password app through its helper; `~/.config/op` is writable | the sandbox can ask for any item; the app prompts for each approval |
| `claude.messaging` | Claude's message sockets: every Claude session, in any sandbox, project or none, messages every other | a session acts on what it is sent with its own access, unsandboxed or wider |

| Command | Does |
|---|---|
| `paddock hook zsh` | the zsh hook: `cd` into a devenv project enters it, `cd` out leaves |
| `paddock enter [cmd]` | the project's shell or one command, sandboxed when it says so |
| `paddock approve` | trust the project without a terminal (scripts) |
| `paddock audit\|transcript\|replay` | nono's records of past sessions (macOS) |

Inside a sandboxed shell `paddock` starts an agent in place, with no prompts. The pinned devenv,
enforcer and bash come from one nixpkgs commit, fetched on first use into `$HARNESS_STATE/sandbox`.
`PADDOCK_E2E_SANDBOX=1 go test ./e2e -run SandboxOnThisMachine` proves the fences on the machine
it runs on; on a Mac, an OrbStack NixOS machine runs the Linux side.

## Add an agent

1. Add `src/agents/<name>.go`: a type with `Spec()` (flags, binary, mode flags, state dir,
   protected files, hosts) plus `Sync`, `Env` and `Args`. Embed `agents.Base` for the steps
   it does not need.
2. Register it from `init()`. Flags, `doctor`, `sync` and the sandbox grants pick it up.

## Add a rule

1. Add one line to `rules/<topic>.md`. A new topic gets a new file.
2. Relaunch. Every agent picks it up.

A correction given twice belongs in structure: `/correct` turns it into a lint, test or script.
Machine-private rules go in a layer outside any repo: `~/.config/paddock`, always read, or a dir listed in
`HARNESS_LAYERS`. Its `config/devenv.local.nix` adds to the default sandbox.

## Models and memory

`config/models.yaml` holds model ids, context sizes and roles. The gateway is its `gateway:`
block, else ANTHROPIC_BASE_URL, LITELLM_URL and apiKeyHelper from Claude Code's managed
settings. Nothing else there is read, though Claude Code still applies them itself. No gateway
means subscription mode: each agent signs in with its own login (claude.ai, ChatGPT, omp
`/login`). A model's `subscription` field names the provider that serves it there; a role whose
model no login serves takes the model's `fallback` (DeepSeek → Sonnet), else `default`.

Memory is every session of every agent, kept and searchable, plus Claude Code's per-project
memory files that point into them:

```
╭──────────────────────╮
│ transcripts          │   claude, codex, omp
╰──────────┬───────────╯
           │ each launch: paddock memory sync --prune, detached
           ▼
╭──────────────────────╮   $HARNESS_STATE/memory/archive.db
│ archive              │   exact bytes, zstd; only the host writes it
╰──────────┬───────────╯
           ▼
╭──────────────────────╮   $HARNESS_STATE/memory/index/index.db
│ index                │   FTS5 over turns and memory files
╰──────────┬───────────╯
           ▼
 recall hook · MCP tools search, read, sql · paddock resume
```

- Every agent gets the same `memory` MCP server and a hook that adds matching past turns to each
  prompt. Claude's own memory instructions are replaced to point at both; codex's memories and
  omp's memory and Sharpshooter are off.
- A sync deletes the disk copy of sessions idle 3 days, once the archive has held every file and
  each one matches it byte for byte.
- `--resume <id>` and `--continue` put a pruned session back first; `paddock resume [words]`
  picks one from any agent.
- One archive owns each session tree (`.paddock-archive` at its top): a second state dir linked
  to the same `~/.claude/projects` never prunes it.
- `paddock memory status` shows sizes and switches; detached syncs log to
  `$HARNESS_STATE/memory/index/sync.log`.

## omp fork

```
can1357/oh-my-pi main
│ rebase, one squashed commit per PR
▼
qmachu
│ build
▼
~/.local/bin/omp
```

The superproject's `tools/omp-fork.sh` drives the submodule:

| Command | Does |
|---|---|
| `make omp` | build the checkout, install `~/.local/bin/omp`; `NATIVES=1` recompiles the Rust addon |
| `make omp-sync` | rebase qmachu onto upstream main, push to the fork |
| `make omp-pick PR=<N>` | squash an upstream PR onto qmachu |

Clone with `--recursive`, or let `make omp` initialise the submodule. Each command moves a
detached checkout onto qmachu first.

## herdr

`config/herdr/` is linked out of the store, so the herdr settings UI and Herdr.app write straight
back here. Images are copied, since the app never loads them through a link. After editing a
mod, run `touch -h ~/.config/herdr-app/mods/<mod>/main.js` to make the app reload it.

herdr-core brings a terminal lost to a reboot back as a bare shell and never re-runs its program
(herdrdev/herdr-app#974). paddock fills the gap for Claude:

    SessionStart   paddock herdr start    keep {session, cwd, transcript} for $HC_TERMINAL_ID
    SessionEnd     paddock herdr end      drop it on /exit; a signal (reboot) keeps it
    first prompt   paddock herdr resume   recovered root shell runs claude --resume <session>

A sandboxed claude cannot reach herdr-core (its socket would let it drive every terminal), so
paddock pins `--session-id` and keeps the record from outside. Records live in
`$HARNESS_STATE/herdr/<terminal>.json`. The zshrc in infra/nix calls `herdr resume` only when the
record file exists. The resume runs only in the terminal's root shell, skips terminals an agent
started and sessions that never got a message, and prunes records of closed terminals.
`HARNESS_E2E_HERDR=1 go test ./e2e -run Herdr` drives the whole chain on this machine's
herdr-core with a real claude session.

## Vendored skills

Lauren Tan's pstack and Samuel Reed's skills live in `skills/` beside ours. `skills/vendor.sh`
pins each upstream and updates it by a 3-way merge, so our edits stay in the tree:

    upstream @ pin ─┬─▶ ours: skills/ as it is     ─┐
                    └─▶ theirs: upstream @ new rev ─┴─▶ merged, pin bumped

| Command | Does |
|---|---|
| `skills/vendor.sh update <source\|all> [rev]` | merge upstream (default: its HEAD); a conflict exits 3 with resolve steps |
| `skills/vendor.sh diff <source\|all>` | the edits we carry on top of the pinned upstream |

The `harness-mechanics` skill maps pstack's Cursor mechanics onto each agent.

| Command | Use |
|---|---|
| `/poteto-mode` | route any task to the matching playbook |
| `/how` `/why` | code walkthrough, design archaeology |
| `/architect` `/tdd` `/blast-radius` | shape first, failing test first, what else breaks |
| `/arena` `/interrogate` | competing attempts, adversarial review |
| `/review` (omp: `/skill:review`) | K sampled read-only GPT reviewers, vote-merged, fix-or-rebut loop on a PR |
| `/correct` `/unslop` `/reflect` | encode lessons, cut AI prose, learn from a session |

Samuel Reed's:

| Command | Use |
|---|---|
| `/rethink` | first-principles review: three competing architectures, proofs of concept, one migration plan |
| `/ambition` | a measured campaign for 10-100x speed, half the code, or invariants proven as property tests |
| `/swarm` | workers across Claude, Codex, omp and Gemini in one Redis room, watched on `swarm board` |
| `/refine` | find the real goal, beat the reflex answer, ask only forks it would lose a bet on; enters by itself on design work |

## Before a commit

1. `cd src && go test ./...`
2. `PADDOCK_E2E_SANDBOX=1 go test ./e2e -run SandboxOnThisMachine`, on macOS and on Linux.
3. `/leak-check` before any push.
