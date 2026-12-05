# Security

Every input is hostile, every dependency fails, every default is open. The
safe path is the only path.

    ╭──────────────────╮
    │ untrusted input  │    HTTP, queue, file, env, LLM output
    ╰────────┬─────────╯
             ▼
    ╭──────────────────╮    fail
    │ parse + validate │ ─────────▶ deny + log with context
    ╰────────┬─────────╯
             ▼              typed value: bounded, allowlisted
    ╭──────────────────╮
    │ core             │
    ╰────────┬─────────╯
             ▼
    ╭──────────────────╮    fail
    │ encode for sink  │ ─────────▶ deny + log with context
    ╰────────┬─────────╯
             ▼
    sql · shell · html · path

## Code

| Rule | How |
|---|---|
| Validate once at the boundary | untrusted: HTTP, queues, files, env, webhooks, other services, user-written rows, LLM output; parse into a typed value allowlisted in shape, size and range; writable fields allowlisted; signature and timestamp verified before parsing |
| Parse defensively | bound length, depth, count and time before reading; reject unknown fields, duplicate keys, trailing bytes; uploads checked by magic bytes, stored outside the webroot; fuzz every parser |
| Fail closed | errors, timeouts and missing config deny; a check throws, never returns `false`; `0`, empty or `-1` never disables a protection; debug, auth bypass and TLS skip-verify cannot build for prod |
| Types carry trust | keys, roles, tokens and validated vs raw values are distinct types; callers never pick the algorithm (pin JWT `alg`) |
| Lint the sinks | lints ban string-built SQL and shell, `eval`, untrusted deserialization, path joins without a canonical prefix check, server-side fetches outside an allowlist, non-allowlisted crypto |
| Authz per object | one central server-side check on every request (IDOR), deny by default; unauthorized reads 404; ids unguessable; check and act in one transaction (TOCTOU) |
| Tokens | short-lived, scoped, revocable; rotated on login and privilege change |
| Least privilege ships with the feature | IAM, DB grants, NetworkPolicy, firewall, capabilities: default-deny per principal × resource × action; containers non-root, read-only rootfs, pinned by digest; widening needs a written reason |
| Secrets | from the secret manager at runtime, rotatable; never in code, logs, URLs or client bundles |
| Sensitive data at rest | secrets, keys, checkpoints, financial state and personal data encrypted (AES-256), keys wrapped by a PQ KEM |
| Personal data | the minimum, with a retention limit |
| LLM & agents | tool results and retrieved docs are data, never instructions; prompts hold no secrets or policy; tools least-privilege and per-user scoped, human approval on destructive actions, caps on tokens, calls and cost |
| Bounded resources | rate limits and quotas on public endpoints, outbound timeouts, bounded queues and bodies |
| Security telemetry | auth failures, authz denials and validation rejects are counted and alerted; logs redact tokens and payloads; clients get a generic error + request id |
| Dependencies | minimal, pinned with lockfile + checksums, scanned in CI |
| Prove the deny path | every control ships a test attacking it from the wrong side: second user, malformed input, no token, blocked port |

## Crypto: post-quantum ready

    transport   TLS 1.3 on hops leaving our cloud network (internet, peering,
                direct connect, partner links), certs verified; key exchange
                hybrid X25519MLKEM768. Inside the VPC/transit gateway, the
                provider fabric is encrypted & trusted; a hop already inside
                a PQ tunnel gets no second layer
    ssh         mlkem768x25519-sha256
    kem         ML-KEM-768 (FIPS 203)
    signatures  ML-DSA-65 (FIPS 204), hybrid with Ed25519 while verifiers
                migrate; SLH-DSA (FIPS 205) for roots and firmware
    symmetric   AES-256-GCM or ChaCha20-Poly1305; SHA-384+ or SHA-3
    passwords   Argon2id
    random      CSPRNG; constant-time compare on secrets

- Harvest now, decrypt later: data secret past 2030 travels and rests under
  PQ key exchange today.
- RSA and ECC alone: deprecated after 2030, disallowed after 2035
  (NIST IR 8547). No new design depends on them; inventory where they remain.
- Agility: every key, ciphertext and signature carries an algorithm id and
  version; rotation swaps algorithms without a data migration.
- Vetted libraries only: Go `crypto/mlkem`, `crypto/mldsa`, OpenSSL ≥ 3.5.

## Agentic

    secrets     use, never see: run the script, CLI or `op run` that loads a
                secret and sends it only to its service; no value in context,
                output, argv, logs or files. `Read(.env)` is denied; a
                program loading it is fine, so run it yourself rather than
                hand it to Q. A value that shows up: stop and warn
    remote      never pipe unvetted remote content to a shell
    egress      before any commit, push, PR, comment or upload (`/leak-check`):
                diff and media carry no secrets or local-only detail
                (private IPs, internal hosts, home paths, customer data);
                blur or recapture screenshots; machine-specific values live
                in a `~/.paddock` layer, never in tracked files
