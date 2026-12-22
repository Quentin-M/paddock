// Written by paddock at every launch; edits are lost.
// Handoff: near the compaction point `paddock handoff tool` asks for the handoff and initiative
// files once; after a compaction `paddock handoff restore` brings them back. Claude Code runs the
// same commands from its PostToolUse and SessionStart(compact) hooks.
// @ts-nocheck

import { execFile } from "node:child_process";

const PADDOCK = __PADDOCK__;
const WARN_AT = __WARN_AT__;
const SUB_WARN_AT = __SUB_WARN_AT__;

function run(args, input) {
  const { promise, resolve } = Promise.withResolvers();
  const child = execFile(PADDOCK, args, { timeout: 4000, maxBuffer: 1 << 20 }, (err, stdout) =>
    resolve(err ? "" : String(stdout).trim()),
  );
  child.on("error", () => resolve(""));
  child.stdin?.on("error", () => {});
  child.stdin?.end(input);
  return promise;
}

function payload(ctx, tokens) {
  let session = "";
  try {
    session = ctx.sessionManager.getSessionId() ?? "";
  } catch {}
  const body = { session_id: session, cwd: ctx.cwd, tokens, harness: "omp" };
  if (ctx.agent?.kind === "sub" && ctx.agent.id) body.agent_id = ctx.agent.id;
  return JSON.stringify(body);
}

export default function (pi) {
  pi.on("tool_result", async (_event, ctx) => {
    if (!PADDOCK || ctx.agent?.id === "advisor") return;
    const tokens = ctx.getContextUsage()?.tokens ?? 0;
    const warnAt = ctx.agent?.kind === "sub" ? SUB_WARN_AT : WARN_AT;
    if (tokens < warnAt) return;
    // A read-only subagent cannot write the note; asked for one, it returns it as its final answer.
    if (ctx.agent?.kind === "sub" && !pi.getActiveTools().some((t) => t === "write" || t === "bash")) return;
    const text = await run(["handoff", "tool", "--text"], payload(ctx, tokens));
    if (text) return { additionalContext: text };
  });
  pi.on("session_compact", async (_event, ctx) => {
    if (!PADDOCK) return;
    const text = await run(["handoff", "restore", "--text"], payload(ctx, 0));
    if (text) pi.sendMessage({ customType: "paddock-handoff", content: text, display: false }, { deliverAs: "aside" });
  });
}
