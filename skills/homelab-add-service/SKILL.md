---
name: homelab-add-service
description: Use when adding a new service to the homelab or modifying an existing one. Covers all wiring touchpoints: Docker compose, nginx/resty, AdGuard DNS, Glance dashboard, 1Password secrets, and /data/services layout.
---

# Add Lab Service

When adding or modifying a lab service, touch all five layers below. Missing one means the service is partially wired.

---

## 1. Docker Stack

**Where it lives:** `infra/docker/<stack>.yml` (the `infra` stack lives at `infra/docker/_<host>.yml` instead — see `Makefile`'s `_composefile` macro)

### Hosts and stacks

| Host      | Stacks                                    |
|-----------|-------------------------------------------|
| beast     | `infra`, `ai`, `plex`, `cloud`, `automation` |
| satellite | `infra`, `web`, `email`, `audit`         |

Choose the stack by concern. When adding a new stack, also add it to `ALL_STACKS_<host>` in `Makefile`.

### Container naming

Always `<stack>-<service>` — e.g. `automation-red`, `ai-llmsnap`. This is what nginx resolves by name on the `infra` network.

### Networks — required on every service

```yaml
networks:
    default:
        gw_priority: 100
    infra: {}
```

At the bottom of every compose.yml:

```yaml
networks:
    default:
        name: <stack>-stack
        driver_opts:
            com.docker.network.bridge.inhibit_ipv4_ingress_rules: "true"
    infra:
        external: true
```

`infra` external network is how nginx reaches containers by DNS name. `inhibit_ipv4_ingress_rules` prevents Docker v29 PREROUTING conflicts on non-infra bridges.

### Persistent data

All service data lives under `/data/services/<stack>/<service>/`. Mount it as a volume in compose. Never use Docker-managed volumes for stateful data — named volumes cannot be easily inspected or backed up.

```yaml
volumes:
    - /data/services/<stack>/<service>:/app/data
```

When moving a service between stacks, the data path changes. The move must happen on the server:
```bash
sudo mv /data/services/<old-stack>/<service> /data/services/<new-stack>/<service>
```

### Secrets and .env

If the service needs secrets, add them to the single `infra/docker/.env` (shared by both hosts) using `op://` references:

```bash
MY_SECRET=op://Homelab/my-item/password
```

The Makefile's `_COMPOSE` macro detects `infra/docker/.env` and wraps the command with `op run` to inject resolved values. Never hardcode secrets in compose.yml or .env.

Verify `op whoami` works before running `make up`.

---

## 2. nginx / OpenResty

**File:** `infra/docker/config/resty-beast/nginx.conf` (satellite's is `infra/docker/config/resty-satellite/nginx.conf`)

The resolver (`127.0.0.11`) resolves container names dynamically. Always use `set $upstream` — never hardcode the hostname in `proxy_pass` directly, or nginx will fail to start if the container is down.

### Standard server block

```nginx
##############################################################################
# <subdomain>.<lab-domain> — <Description>
##############################################################################
server {
  server_name <subdomain>.<lab-domain>;
  listen 0.0.0.0:443 ssl;
  listen 0.0.0.0:8443 ssl proxy_protocol;
  http2 on;

  include snippets/server.conf;
  include snippets/realip.server.conf;
  include snippets/lan-only.server.conf;   # omit for public-facing services
  ssl_certificate         'certs/live/<lab-domain>/fullchain.pem';
  ssl_certificate_key     'certs/live/<lab-domain>/privkey.pem';
  ssl_trusted_certificate 'certs/live/<lab-domain>/chain.pem';

  location / {
    include snippets/location.conf;
    set $upstream <stack>-<service>:<port>;
    proxy_pass http://$upstream$request_uri;
  }
}
```

For public-facing services (non-LAN), remove `include snippets/lan-only.server.conf` and use `the public domain's `certs/live/<domain>/` instead of `<lab-domain>/`.

The `snippets/location.conf` include handles standard proxy headers including WebSocket upgrade — no extra headers needed for most services.

---

## 3. AdGuard DNS

**File:** `infra/docker/shared/config/AdGuardHome.yaml`

Find the block for the host and add a rewrite, copying the IP from an existing entry there:

```yaml
- '|<subdomain>.<lab-domain>^$dnsrewrite=NOERROR;A;<host-ip>'
```

Group entries by host/purpose — keep beast entries together, satellite entries together.

---

## 4. Glance Dashboard

**File:** `infra/docker/config/glance/glance.yml`

Add the service link to the appropriate bookmarks group under `pages[0].columns[1].widgets[0].groups`. Existing groups: `Plex`, `Management`, `Services`, `AI`, `Automation`, `Usenet`.

```yaml
- title: My Service
  url: https://<subdomain>.<lab-domain>
  icon: sh:<selfh-st-icon-name>
```

Icons use the `sh:` prefix for selfh.st icons (e.g. `sh:node-red`, `sh:home-assistant`) or `mdi:` for Material Design icons. Browse available `sh:` icons at selfh.st/icons.

---

## 5. Deploy

After all files are updated:

```bash
# New stack (first time):
make up STACK=<stack>

# Existing stack (service added/removed):
make down STACK=<stack> && make up STACK=<stack>

# Always reload infra after nginx/adguard changes:
make up STACK=infra

# Glance picks up config on restart:
make up STACK=cloud
```

If adding a new stack for the first time and `make up` fails because the `infra` network doesn't exist yet, run `make up STACK=infra` first.

---

## Checklist

- [ ] Service added to correct stack's `compose.yml` with `<stack>-<service>` container name
- [ ] Both networks wired: `default` (gw_priority: 100) + `infra: {}`
- [ ] Data volume under `/data/services/<stack>/<service>/`
- [ ] Secrets in `.env` with `op://` refs (if needed)
- [ ] nginx server block added with `set $upstream <stack>-<service>:<port>`
- [ ] AdGuard DNS entry added
- [ ] Glance link added to appropriate group
- [ ] New stack added to `ALL_STACKS_<host>` in Makefile (if new stack)
- [ ] `make up STACK=infra` run after nginx/adguard changes
