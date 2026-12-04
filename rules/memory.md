# Memory

Two layers, shared by every agent (Claude, Codex, omp) and every worktree of a project:

- **Sessions**: every past session of every agent, word for word, archived and indexed. The
  memory tools search them: `search` (words, "phrases", `prose:` what was said, `io:` tool calls
  and output), `read` the turns around a hit, `sql` for counts and timelines. From a shell:
  `paddock memory search|read|sql`.
- **Memory files**: one directory per project, Claude Code's auto memory. Short facts, each naming
  the session it came from. `paddock memory path` prints the directory.

Before you answer about past work (what was decided, tried, measured, said or preferred, and
when), search the sessions. A memory file is a lead: confirm its specifics in its session. Leads
also arrive with a prompt inside `<memory-recall>`, and the project's latest sessions with the
first one.

- **Claude** writes memory files on its own; its memory instructions point here.
- **Codex and omp** get `MEMORY.md` with their first prompt. Open a topic file when its index line
  is relevant.

## Format

Same as Claude's, so every harness reads what the others wrote. One fact per file, named
`<slug>.md`:

    ---
    name: <short-kebab-case-slug>
    description: <one-line summary, used to decide relevance during recall>
    metadata:
      type: user | feedback | project | reference
      originSessionId: <the session it came from>
    ---

    <the fact; for feedback and project, follow with **Why:** and **How to apply:** lines.
    Link related memories with [[their-name]].>

Then add one line to `MEMORY.md`: `- [Title](slug.md) - hook`. The index has no frontmatter and
no memory content.

| type | holds |
|---|---|
| `user` | who the user is: role, expertise, preferences |
| `feedback` | how the user wants you to work: corrections and confirmed approaches, with the why |
| `project` | decisions, goals, constraints the code and git history do not show; absolute dates |
| `reference` | where to find things outside the repo: URLs, dashboards, tickets |

## What to save

- Decisions, user preferences and corrections from the user.
- Gotchas and significant discoveries you made about the project that cost real effort.
- Never what the code, git log, `AGENTS.md` or `CLAUDE.md` already says, or what only matters
  to this session.
- The gist and its session, not the details: the session keeps every number and caveat.

## Upkeep

- Update the existing file for a fact before writing a new one. No duplicates.
- Delete a memory that turns out wrong or stale, and its index line.
- Keep `MEMORY.md` under 200 lines: only the first 200 lines or 25KB load.
- A recalled memory reflects when it was written. Verify a named file, function or flag still
  exists before relying on it.
