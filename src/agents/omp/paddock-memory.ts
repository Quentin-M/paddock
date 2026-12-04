// Written by paddock at every launch; edits are lost.
// Recall: past sessions and memory files that match each prompt, from `paddock memory recall`.
// @ts-nocheck

import { execFile } from "node:child_process";

const PADDOCK = __PADDOCK__;
const opened = new Set();

function recall(args, input) {
  return new Promise((resolve) => {
    const child = execFile(PADDOCK, args, { timeout: 4000, maxBuffer: 1 << 20 }, (err, stdout) =>
      resolve(err ? "" : String(stdout).trim()),
    );
    child.on("error", () => resolve(""));
    child.stdin?.on("error", () => {});
    child.stdin?.end(input);
  });
}

export default function (pi) {
  pi.on("before_agent_start", async (event, ctx) => {
    if (!PADDOCK || event.reason !== "prompt" || !event.prompt) return;
    let session = "";
    try {
      session = ctx.sessionManager.getSessionId() ?? "";
    } catch {}
    const args = ["memory", "recall", "--text"];
    if (!opened.has(session)) {
      opened.add(session);
      args.push("--opening");
    }
    const text = await recall(args, JSON.stringify({ prompt: event.prompt, cwd: ctx.cwd, session_id: session }));
    if (!text) return;
    return { message: { customType: "paddock-memory", content: text, display: false } };
  });
}
