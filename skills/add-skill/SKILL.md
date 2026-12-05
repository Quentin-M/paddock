---
name: add-skill
description: Use when creating a new skill, or copying, importing, vendoring or installing one from elsewhere (a GitHub repo, a gist, `npx skills add`, `omp skill install`, codex `skill-installer`, another machine). Covers where the skill lives, how paddock links it into every agent, and how third-party skills stay pinned to upstream.
---

# Add a skill

One copy of every skill, in a paddock layer. Paddock symlinks each layer's skills into every
agent's state dir, so Claude Code, omp, Codex and opencode all read the same files. Never install
into `~/.claude`, `~/.agents`, `~/.codex` or `~/.omp`: paddock does not read them, and Codex reads
`~/.agents/skills` on top of paddock's, so a copy there shadows or duplicates ours.

## 1. Pick the layer

Layers load lowest first. A later layer's skill with the same name replaces the earlier one.

    ╭───────────────────────────────╮
    │ tools/paddock/skills/         │   Q's general skills + vendored third-party
    ╰───────────────┬───────────────╯
                    ▼
    ╭───────────────────────────────╮
    │ <superproject>/.agents/skills │   one workspace only (q: homelab, audio)
    ╰───────────────┬───────────────╯
                    ▼
    ╭───────────────────────────────╮
    │ ~/.config/paddock/skills      │   this machine only, never in a repo
    ╰───────────────┬───────────────╯
                    ▼
    ╭───────────────────────────────╮
    │ $HARNESS_LAYERS dirs          │   extra private layers
    ╰───────────────────────────────╯

- Useful in any repo: `tools/paddock/skills/<name>/`.
- About one workspace's infra or tools: that superproject's `.agents/skills/<name>/`.
- Holds work-only or machine-only detail (hosts, internal tools): `~/.config/paddock/skills/<name>/`.
- Belongs to a repo that is not a paddock superproject: that repo's `.agents/skills/<name>/`, read
  natively by omp and Codex. Claude needs `.claude/skills` as a symlink to `.agents/skills`, never
  a copy.

Before adding, check the name in every layer: `ls tools/paddock/skills <superproject>/.agents/skills ~/.config/paddock/skills`.
A same-named skill in a later layer is an override and needs a reason; anywhere else it is a bug.

## 2a. Create one

    <layer>/skills/<name>/
    ├── SKILL.md        frontmatter + instructions
    ├── scripts/        optional: executables the skill runs
    └── references/     optional: long material the skill points to

- `name` in the frontmatter equals the dir name: kebab-case, what the skill does.
- `description` is all an agent sees when deciding to load it. Start with "Use when …" and name
  the triggers: the asks, commands and words that should pull it in.
- The body is instructions for an agent: steps, commands, file paths. Push long reference text
  into `references/` and load it on demand.
- Follow the Communication rule's Prose section; the skill ships into every session's context.

## 2b. Import a third-party skill

Pin it in `tools/paddock/skills/vendor.sh` so upstream updates merge over our edits:

1. Add a `SOURCES` row: `<source>  -  <repo or gist URL>`. The `-` rev means not vendored yet.
2. Add `MAPS` rows from upstream path to `skills/` path: a dir, a single file to
   `<name>/SKILL.md` (gists), `dir/*` for every skill under a dir, and its `LICENSE` to `LICENSE`.
   Upstream dirs to leave out go in `SKIP`.
3. Append the upstream copyright line and license text to `skills/LICENSE` by hand.
4. Run `tools/paddock/skills/vendor.sh update <source>`. It fetches upstream HEAD, lays the skill
   in, warns if `skills/LICENSE` lacks upstream's copyright line or text, and writes the pin.
5. Edit the skill in place as needed. `vendor.sh diff <source>` shows what we carry;
   `vendor.sh update <source>` later 3-way merges upstream over it, exiting 3 on a conflict.
6. If the skill adds a slash command, list it in the README's "Vendored skills" table.

An installer (`npx skills add`, `omp skill install`, codex `skill-installer`) writes to a home
dir. Use it only to find the upstream repo, or run it into a scratch dir, then vendor as above and
delete the scratch.

## 3. Link it

Every launch relinks skills. To relink without launching, run `paddock sync` on the host: the
agents' `skills/` dirs are read-only inside the sandbox. A running session picks up a new skill
on its next start; edits to an existing skill are live, since the links point at the source.

Check it landed: `ls -l "${HARNESS_STATE:-$HOME/.local/state/harness}"/claude/skills/<name>`.
