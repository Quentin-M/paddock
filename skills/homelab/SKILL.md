---
name: homelab
description: Use for any work in Q's q workspace (~/Workspace/q) - the beast and satellite servers, Ansible, Docker stacks, Nix and the Mac setup, files under /data, or committing in q, tools/paddock or infra/nix. Points to homelab-add-service and homelab-node-red for those tasks.
---

# Homelab (workspace q)

Q's homelab and personal workspace. It is the single source of truth: Ansible, Docker and Nix
drive infra as code, and the servers hold deployed state.

## Hosts

- Two servers: **beast** (GPU/AI) and **satellite** (web/email). Addresses and users are in
  `infra/ansible/hosts.yml`; the lab and public domains are the `server_name`s in
  `infra/docker/config/resty-*/nginx.conf`.
- You are almost always on beast. `make` detects the host; SSH only when the task targets
  satellite, and keep SSH read-only (logs, status, testing).
- On both servers `sudo` is always available: run privileged commands yourself.

## Ansible (`infra/ansible/`)

- Every infrastructure change goes through Ansible: edit here, apply with `make ansible-local` or
  `make ansible-*`. Never edit files on a server; fix the source here first.
- Roles chain: `common → common_metal → metal_beast/metal_satellite → nix`.

## Docker (`infra/docker/`, `Makefile`)

- Use `make` for every container operation: `make up`, `down`, `nuke`, `build`. Never run
  `docker build` or `docker compose build`: `make build` uses buildx with the runc runtime and all
  cores.
- Each container joins two networks: `infra` (nginx lives there) and its own stack network.
  Non-infra bridges need `com.docker.network.bridge.inhibit_ipv4_ingress_rules: "true"`, or Docker
  v29's PREROUTING rules conflict.
- Firewall isolation lives in `infra/docker/shared/firewall/` (an event-driven watcher).
- The one shared `infra/docker/.env` holds `op://vault/item/field` refs that 1Password resolves.
  Never hardcode a secret.
- `op` auth (`OP_SERVICE_ACCOUNT_TOKEN`) comes from `/etc/profile.d/1password.sh`, which only login
  shells source. A non-interactive `ssh host "make ..."` fails `_op-check` with "not signed in";
  source it first: `ssh host "source /etc/profile.d/1password.sh && make up STACK=..."`.
- `infra/docker/CLAUDE.md` holds stack-specific context.

## Git

`q`, `tools/paddock` and `infra/nix` are Q's own repos. Commit straight to the default branch
(`master` for q, `main` for paddock and nix), never a feature branch, and leave no branches behind.
Committing needs Q's ask; pushing needs a separate ask.

## Files and data

- `notes/`: markdown for people: research, decisions, how-tos.
- `/data`: all of Q's personal files. Read them; never change, move or delete one without Q's
  approval.
- `tools/<name>/README.md` documents each tool, e.g. `tools/photo-organizer/` for sorting photos
  into trips. Config under `infra/nix/conf/` carries its own README, e.g. `conf/wavelink/` for the
  Mac audio chain (Wave Link, Scarlett, Hammerspoon).

## Related skills

- `homelab-add-service`: add or change a lab service across compose, nginx, DNS, dashboard,
  secrets and `/data/services`.
- `homelab-node-red`: read, write and deploy Node-RED flows.
