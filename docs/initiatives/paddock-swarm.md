# paddock swarm

Agent swarms inside paddock: rooms in SQLite with no daemon, workers always sandboxed, spawns
picked by paddock's router and graded by verifier verdicts.

## TODO
- Run the sandboxed coordinator → host relay spawn path end to end once.
- Commit (leak check first) in tools/paddock and infra/nix; Q runs `make nix` to drop the Redis
  launchd agent and the STRML package.
- Check that `paddock cost` reports show the `swarm/1` intervention.

## REFUTED
- Coordinator must run `--no-sandbox`: the launcher outside the sandbox relays spawns.
- Grades written to the room store: every sandbox writes it, so it moved to a host-only journal.
- Trusting a verdict's sender: senders are self-asserted; a verdict grades only with the HMAC
  proof of the verifier turn's host-made token.
- `paddock swarm verify` as Q's manual accept: the coordinator is an agent; verify grades nothing.
- Presence from Wait/Poll/Send alone: a turn past PresenceTTL looked gone, so the worker loop
  heartbeats during each turn.

## DONE
- SQLite rooms: messages, cursors, presence, wait/poll, room roll, notes, search, stats.
- Host spawn relay with workspace/brief/harness/model checks; workers refuse to run unsandboxed.
- Router: classifier on the brief, route.Choose over ledger stats, decisions in the journal,
  ledger ingest (src/cost/swarm.go).
- Live TUI board; sandbox.Covers/Writes canonicalize case and honor Deny/Protect.
- Room picker: `paddock swarm board` with no room lists live rooms, fzf-style filter, q back.
- STRML/swarm, Redis, config/swarm.yaml removed; skills rewritten.
