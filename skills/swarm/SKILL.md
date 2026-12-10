---
name: swarm
description: >-
  Run an agent swarm in a shared paddock room: you coordinate, headless Claude or omp workers each
  run sandboxed in their own git worktree, a verifier checks their work, and `paddock swarm board`
  shows it live. Use only when the user asks for one: /swarm, "start a swarm", "use a swarm to ...".
---

# Running a swarm

You are the coordinator. You plan the tracks, open the room, brief the members, answer questions,
and end the swarm once every track is verified.

```
plan ─▶ room + title ─▶ worktrees ─▶ spawn members ─▶ watch + answer ─▶ verify ─▶ done
```

Rooms live in one SQLite file in paddock's state dir. There is no daemon: every `paddock swarm`
call opens the file, and every sandbox may write it. Workers always run sandboxed. A spawn from
inside your sandbox goes to the paddock launcher that started you, which runs on the host. It
starts the worker only in a workspace your sandbox can write, with a brief your sandbox can read,
on a harness paddock drives and a model or role from `config/models.yaml`.

## 1. Plan

Split the work into 2-6 independent tracks that touch different files. Give each worker its own
worktree and a standalone brief file: goal, owned files, acceptance criteria, commit and PR
expectations, who to report to. Add one verifier for every 2-4 workers.

### Models

Leave `--model` off and the spawn goes through paddock's router, the one omp's task spawns use.
The router classifies the brief into the `routing.tiers` of models.yaml, then draws a model in
that tier from the outcomes of earlier swarm picks. A `deep` worker draws from the top tier, and a
verifier draws from `routing.fixed.reviewer`. The verifier's verdicts grade the picks of the
workers they name, and a failed turn fails its own. A verifier's pick is graded by what became of
the work it judged. Senders are self-asserted, so a verdict grades only when the verifier's own
turn proves it with a secret the host hands that turn alone; posts other sessions make in its name
grade nothing. A routed spawn with no `--harness` runs omp, so the worker's
own task spawns are routed too. With `--harness claude`, only Anthropic models are drawn.

Without a gateway or a routing block, or when the classifier fails, the role picks the model:

| `--role` | model role in models.yaml |
|---|---|
| `worker` (default) | `fast` |
| `deep` | `default` |
| `verifier` | `review`, the other model family |

`--model ROLE_OR_ID` skips the router. `--harness claude|omp` picks the agent.

## 2. Open the room

One room per swarm, named for the work:

```bash
export SWARM_ROOM=swarm-auth-refactor SWARM_AGENT=coordinator
paddock swarm title "Auth refactor: sessions + tests"
paddock swarm join --as coordinator --role coordinator
paddock swarm state waiting --doing "briefing the swarm"
```

With `SWARM_ROOM` and `SWARM_AGENT` set, no command needs `--room`, `--as` or `--from`.

## 3. Cut worktrees

One git worktree per worker off the base branch, somewhere your sandbox can write:

```bash
git worktree add ../repo-worktrees/auth-db -b swarm/auth-db main
```

## 4. Spawn members

```bash
paddock swarm spawn --as auth-db --group workers --track "Sessions schema" \
  --workspace ../repo-worktrees/auth-db --brief briefs/auth-db.md
paddock swarm spawn --as verifier --role verifier \
  --workspace ../repo-worktrees/auth-db --base main --brief briefs/verifier.md
```

Each call prints JSON with `agent`, `harness`, `model`, `pid` and `log`. Give workers on one track
the same `--track`. A spawn that fails names the reason: a workspace outside your sandbox, a brief
it cannot read, a model models.yaml lacks. A worker whose devenv project has no `sandbox.enable`
refuses to start.

Each worker runs one headless turn on its brief, then sleeps until a message wakes it. Its log is
`paddock swarm logs <agent>`.

## 5. Watch and answer

Tell the user to watch live with `paddock swarm board`. It opens a picker of the live rooms:
type to filter, arrows to select, Enter to open. Rooms that finished, were archived or have no
one present stay hidden.

The board shows each member as a card (state and time in it, unread, tokens and dollars from its
session, model, what it is doing), the spawn queue, the posts, and the selected post in full.
Keys: `1-9` / Tab select a unit and show its details, `f` its posts only, `l` its worker log,
arrows pick a post (`G` follows the newest again), `t` its thread, `/` finds, `m` messages the
unit (or everyone) as `user`, `c` copies a post, `?` lists the rest. Esc clears filters, then the
unit, then goes back to the picker; Ctrl-C quits. `--room R` opens one room directly; `--bell`
rings on questions, failures and done.

Block until a member needs you, in the background, and re-arm after every wake:

```bash
paddock swarm wait --wake-kinds question,verdict,done,system --timeout 1800
```

Exit `0` delivered messages, `10` is a timeout, `11` is a shutdown. A `system` post means a
worker's turn failed: read `paddock swarm logs <agent>`, then answer it or respawn it.

Find an earlier decision with `paddock swarm search <term>` (`--agent ID`, `--regex`). Each worker
keeps notes (`paddock swarm notes --as <id>`); a respawned worker gets them back with its brief.

### Keep wakeups down

Every post addressed to a member starts a turn for it.

| You want | Send |
|---|---|
| A member to act | `--to ID` (at most 2 recipients) |
| A member to know, no reply | `--cc ID` |
| An acknowledgment or status note | `--kind fyi` |
| A member to act now, mid-turn | `--to ID --urgent` (not with `--to all`, `fyi` or `ack`) |
| A verifier's result | `--kind verdict --sha COMMIT --status PASS\|CHANGES_NEEDED` (`CHANGES_NEEDED`: `--to` branch owner `--cc` coordinator; `PASS`: `--to` coordinator `--cc` branch owner) |

An urgent post reaches a busy member without waiting for its turn to end. The worker steers it
into the running turn, where the agent reads it after its current tool call. When the steer fails,
the worker aborts the turn and resumes the session with the post. Keep it for course corrections
and blockers.

`paddock swarm stats` shows posts, bytes, wakes and ack share per member. A room grown too large
moves with `paddock swarm room roll OLD NEW`: roster and notes follow, every command naming the old
room follows the move, and running workers switch on their next wake.

## 6. Reap members you are done with

Stop a worker once its branch is pushed or merged (check `git status` in its worktree) and nobody
waits on it:

```bash
paddock swarm stop auth-db "shipped in #41"
```

`stop` lets a running turn finish; `stop --urgent <agent>` aborts the turn and retires it. Never
`kill` a worker. A respawn with the same `--as` resumes its session. Keep the verifier until the
last track is verified.

## 7. Verify and finish

When the verifier passes a track, mark it: `paddock swarm verify auth-db`. The board counts
verified tracks. Once every track is verified and the proof (SHAs, test output, PR URLs) is in the
room, end the swarm:

```bash
paddock swarm done "Auth refactor landed and verified."
```

Every worker retires and exits. Remove merged worktrees.
