---
name: homelab-node-red
description: >
  Read, write, and deploy Node-RED flows programmatically via its Admin HTTP API, and
  understand the function-node conventions used in this stack (native fetch/fs/crypto
  exposed via functionGlobalContext). Use whenever asked to add, edit, debug, or manually
  trigger a Node-RED flow.
---

# Node-RED (automation-red)

One instance: container `automation-red` (automation stack), editor/admin at
`https://red.<lab-domain>` (also reachable in-container-network at
`<automation-red's automation-stack IP>:1880` — get it with
`docker inspect automation-red --format '{{json .NetworkSettings.Networks}}'`, use the
`automation-stack` network entry, not `infra` — the infra IP churns across restarts more
than the stack's own bridge).

**No auth is configured** on the Admin API (`adminAuth` is commented out in `settings.js`,
`.config.users.json` has no real users) — every call below is a plain unauthenticated
`curl`. This is a real gap (the editor is also open to anyone who can resolve
its hostname) — flag it if asked about hardening, but it's what makes self-authoring
this simple today.

Flows persist at `/data/services/automation/red/flows.json` on the host (bind-mounted to
the container's `/data`). Don't hand-edit that file while the container is running — always
go through the Admin API below so the running runtime and the file stay in sync.

## Admin API — the calls that matter

```bash
# Read current flows (full JSON array of nodes across all tabs)
curl -sS http://<ip>:1880/flows

# Deploy — full replace of all flows/tabs. Use this for anything that adds/removes a tab
# or restructures wiring; it's simpler than diffing against the live rev.
curl -sS -X POST http://<ip>:1880/flows \
  -H "Content-Type: application/json" \
  -H "Node-RED-Deployment-Type: full" \
  --data @my-flow.json

# Manually fire a specific inject node by id (skip waiting for its schedule/cron)
curl -sS -X POST http://<ip>:1880/inject/<inject-node-id>
```

`Node-RED-Deployment-Type: full` stops/restarts every flow on deploy (a few hundred ms of
downtime for the whole instance, not just the tab you touched) — fine for this instance's
scale. `nodes` or `flows` deployment types exist for touching only what changed, but full is
simpler to reason about and there's no reason to avoid it here.

There's no `rev` concurrency check happening in practice (single operator, no concurrent
editors) — GET `/flows` before you POST if you want to be careful not to clobber a manual
UI edit made since your last read, but it's not required.

## Debugging — how to see what a flow actually did

No websocket/Comms API consumption needed for this stack's scale. `node.warn(...)`,
`node.log(...)`, and `node.error(...)` calls inside a Function node all land in the
container's stdout:

```bash
docker logs automation-red --since 60s
```

`node.warn`/`node.error` also show as a small red/yellow triangle on the node in the editor
UI (visible at its hostname if you want to eyeball it live), but the log is enough
for a headless check.

## Function nodes: fetch / fs / crypto / FormData / Blob are available

Node-RED's Function node sandbox does **not** expose `fetch`, `require`, or core Node
modules by default — this bit us building the first flow (silent `typeof fetch ===
'undefined'`, no error until the call site). Fixed once, for good, via `settings.js`:

```js
functionGlobalContext: {
    fetch: fetch,
    fs: require('fs'),
    crypto: require('crypto'),
    FormData: FormData,
    Blob: Blob,
},
```

(`/data/services/automation/red/settings.js` — a `/data` file, so per the workspace's
"read but never manipulate without approval" rule, get explicit sign-off before adding more
entries here. A container recreate/restart is required after any settings.js change to pick
it up — `make up STACK=automation CONTAINER=red` if an env var also changed, otherwise
`docker restart automation-red` is enough.)

Inside a Function node, pull these off `global`, not off the bare identifier:

```js
const fetch = global.get('fetch');
const fs = global.get('fs');
const crypto = global.get('crypto');
const FormData = global.get('FormData');
const Blob = global.get('Blob');
```

This is what lets one Function node do a whole multi-step job (e.g. a full browser tab
lifecycle: create → wait → snapshot → close) with a clean single in/out contract,
instead of exploding into a dozen wired `http request` nodes. That's a deliberate choice for
this stack — prefer it over the built-in `http request` node when the logic is more than
"one call, use the response directly." `FormData`/`Blob` in particular replace what used to
be hand-rolled `multipart/form-data` boundary strings — `fetch` sets its own
`Content-Type`/boundary automatically when the body is a `FormData`, so there's no MIME
framing to write by hand.

A **gotcha that already bit us once**: an `inject` node's configured payload lands in
`msg.payload`, not spread onto `msg` directly. Read Function node input as
`const { ... } = msg.payload` for exactly this reason — don't assume a field rides
on bare `msg` for free.

Third-party **contrib nodes were deliberately not used** for LLM calls, Discord posting, or
MCP client duties, even though packages exist for all three (`node-red-contrib-openai-*`,
`node-red-contrib-discord-advanced`, `node-red-contrib-mcp-tools`). They're single-maintainer,
low-adoption community packages — installing one to save ~15 lines of already-audited fetch
code is a worse trade than keeping the code, given the container has real network access to
internal infra. Revisit only if a genuinely well-maintained option shows up, or if the
hand-rolled code for a new need would be substantially larger than what exists here.

## Reusable node pattern: CONFIG block at the top

Every Function node in this stack follows the same shape, specifically so a node can be
copied to a new tab/flow and adapted by editing *only* the top of its code, not its logic:

```js
// IN:  msg.payload = { ... }   <- documents the contract
// OUT: msg.payload = { ... }

const { thingFromPayload } = msg.payload;   // site/call-specific, varies per message

const CONFIG = {                             // tuning knobs, same across every call —
    someUrl: 'http://...',                   // edit these if you fork the node for a
    someTimeout: 15000,                      // different server/model/channel/etc.
};

// ... the actual logic, using CONFIG.* and the destructured payload fields ...
```

This is a deliberate alternative to Node-RED subflows (which hide config behind a modal
dialog) — the preference here is for config that's visibly inline and editable via
copy/paste, not abstracted behind a separate component type.

## Firewall

The `infra` bridge has no blanket cross-stack allow. Every new cross-stack dependency from
`automation-red` needs a named `dst_container` exception in
`infra/docker/shared/firewall/firewall.yml`, then
`sudo systemctl restart docker-stack-firewall.service` to apply it immediately.
Plain internet-bound HTTPS needs no exception.
