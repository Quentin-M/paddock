// Written by paddock at every launch; edits are lost.
// Queens: `paddock swarm push` streams the peer messages of the session that ran `paddock swarm
// attach`, and each batch starts a turn when omp is idle or joins the running one at its next step.
// @ts-nocheck

import { spawn } from "node:child_process";
import { createInterface } from "node:readline";

const PADDOCK = __PADDOCK__;
const RETRY_MS = 5000;

export default function (pi) {
  let child;
  let session = "";
  let recheck = false;
  let timer;

  const stop = () => {
    clearTimeout(timer);
    const old = child;
    child = undefined;
    recheck = false;
    old?.kill();
  };

  const start = (ctx) => {
    if (!PADDOCK || !ctx.hasUI || ctx.agent?.kind === "sub") return;
    let id = "";
    try {
      id = ctx.sessionManager.getSessionId() ?? "";
    } catch {}
    if (child && session === id) {
      recheck = true;
      return;
    }
    stop();
    session = id;
    if (!id) return;
    const proc = spawn(PADDOCK, ["swarm", "push", "--session", id], { stdio: ["pipe", "pipe", "ignore"] });
    child = proc;
    proc.stdin.on("error", () => {});
    proc.on("error", () => {});
    createInterface({ input: proc.stdout }).on("line", (line) => {
      if (child !== proc) return;
      pi.sendMessage(
        { customType: "paddock-queens", content: JSON.parse(line).text, display: true },
        { deliverAs: "aside", triggerTurn: true },
      );
    });
    // Exit 0: the session is not attached. A `swarm` command that ran meanwhile may have attached it.
    proc.on("close", (code) => {
      if (child !== proc) return;
      child = undefined;
      if (code !== 0) {
        timer = setTimeout(() => start(ctx), RETRY_MS);
        timer.unref?.();
      } else if (recheck) {
        recheck = false;
        start(ctx);
      }
    });
  };

  pi.on("session_start", (_event, ctx) => start(ctx));
  pi.on("session_switch", (_event, ctx) => start(ctx));
  pi.on("session_branch", (_event, ctx) => start(ctx));
  pi.on("tool_result", (event, ctx) => {
    if ((event.toolName === "bash" || event.toolName === "eval") && JSON.stringify(event.input ?? "").includes("swarm")) start(ctx);
  });
  pi.on("session_shutdown", stop);
}
