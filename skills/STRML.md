# STRML

Samuel Reed's skills, copied in from upstream by hand. Update: fetch the new revision, copy it
over, then reapply the edits listed here.

```yaml
rethink:
  from: https://gist.github.com/STRML/933e0c0be07ef7f36310daec2f4e7a38
  rev: e26e872850de59db8bfe0ee6ac65184aa407fe57
ambition:
  from: https://gist.github.com/STRML/c8518592c24f55f7ca9e3face517003f
  rev: 74f31dba89a6281c07f83e5c6dac5730cc5cbf8a
swarm, swarm-rooms:
  from: https://github.com/STRML/swarm  # skills/{swarm,rooms}, MIT: LICENSE-swarm
  rev: dc8dcf57ff233be47efd22805b2d416ebee134b4
  date: 2026-12-03
```

Edits to swarm's skills:

- `rooms/` is `swarm-rooms/`, its `name:` too, and paths to `watch.sh` follow.
- `headroom/` is left out: it scores subscription quotas, and every model here goes through the
  API gateway. `config/swarm.yaml` sets no `headroom:` or `picker:`, which keeps it off.
- `swarm`, `swarm-rooms`: descriptions narrowed to a swarm the user asks for; no session joins a
  room on its own. Upstream's always-join rule (`examples/global-rules.md`) is not installed.
- `swarm`: spawning needs a `paddock --no-sandbox` coordinator; workers run through paddock.

## Retire swarm

All of it lives in two places:

- here: `skills/swarm*`, `skills/LICENSE-swarm`, `config/swarm.yaml`, the
  lines marked swarm in `config/devenv.nix`, the swarm row above, and `swarm` in
  `vendor-pstack.sh`'s EXCLUDED (drop it to get pstack's `swarm` back on the next vendor run);
- `infra/nix`: `conf/swarm.nix` and its import in `src/home.nix`.
