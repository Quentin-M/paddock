// bun render.ts <in.html> [out.png]: rasterize an infographic page at its full height,
// with scripts off and every network request blocked, so the PNG shows exactly the static page.
import { spawn } from "bun";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

type Target = { type: string; webSocketDebuggerUrl: string };
type Reply = { id?: number; method?: string; params?: unknown; result?: Record<string, unknown>; error?: unknown };
type Paused = { requestId: string; request: { url: string } };
type Size = { width: number; height: number };

const [inPath, outArg] = Bun.argv.slice(2);
if (!inPath) throw new Error("usage: bun render.ts <in.html> [out.png]");
const src = resolve(inPath);
const out = resolve(outArg ?? `${src.replace(/\.html?$/, "")}.png`);
const html = readFileSync(src, "utf8");
if (/<script|\son\w+\s*=|<iframe|<object|<embed|javascript:/i.test(html))
  throw new Error(`${src}: scripts, handlers and embeds are not allowed`);
if (/(src|href)\s*=\s*["']?(https?:)?\/\//i.test(html) || /url\(\s*["']?(https?:)?\/\//i.test(html))
  throw new Error(`${src}: external resources are not allowed`);

const chrome = process.env.CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const profile = mkdtempSync(join(tmpdir(), "infographic-"));
const proc = spawn(
  [chrome, "--headless", "--disable-gpu", "--hide-scrollbars", "--remote-debugging-port=0",
    `--user-data-dir=${profile}`, "--host-resolver-rules=MAP * ~NOTFOUND", "--blink-settings=scriptEnabled=false",
    "about:blank"],
  { stderr: "pipe", stdout: "ignore" },
);

async function devtoolsURL(): Promise<string> {
  const reader = proc.stderr.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) throw new Error("chrome exited before DevTools came up");
    buf += decoder.decode(value);
    const url = buf.match(/DevTools listening on (ws:\/\/\S+)/)?.[1];
    if (url) return url;
  }
}

try {
  const port = new URL(await devtoolsURL()).port;
  const targets = (await (await fetch(`http://127.0.0.1:${port}/json`)).json()) as Target[];
  const page = targets.find((t) => t.type === "page");
  if (!page) throw new Error("no page target");
  const sock = new WebSocket(page.webSocketDebuggerUrl);
  const open = Promise.withResolvers<void>();
  sock.onopen = () => open.resolve();
  await open.promise;

  let id = 0;
  const waiting = new Map<number, PromiseWithResolvers<Record<string, unknown>>>();
  const loaded = Promise.withResolvers<void>();
  const blocked: string[] = [];
  sock.onmessage = (e) => {
    const m = JSON.parse(String(e.data)) as Reply;
    const w = m.id === undefined ? undefined : waiting.get(m.id);
    if (w) m.error ? w.reject(new Error(JSON.stringify(m.error))) : w.resolve(m.result ?? {});
    else if (m.method === "Page.loadEventFired") loaded.resolve();
    else if (m.method === "Fetch.requestPaused") {
      const p = m.params as Paused;
      const url = new URL(p.request.url);
      const allowed = url.protocol === "data:" || (url.protocol === "file:" && decodeURIComponent(url.pathname) === src);
      if (!allowed) blocked.push(p.request.url);
      void send(allowed ? "Fetch.continueRequest" : "Fetch.failRequest",
        allowed ? { requestId: p.requestId } : { requestId: p.requestId, errorReason: "BlockedByClient" });
    }
  };
  const send = (method: string, params: object = {}) => {
    const w = Promise.withResolvers<Record<string, unknown>>();
    waiting.set(++id, w);
    sock.send(JSON.stringify({ id, method, params }));
    return w.promise;
  };

  await send("Page.enable");
  await send("Fetch.enable", { patterns: [{ urlPattern: "*" }] });
  await send("Emulation.setScriptExecutionDisabled", { value: true });
  await send("Emulation.setDeviceMetricsOverride", { width: 1600, height: 400, deviceScaleFactor: 2, mobile: false });
  await send("Page.navigate", { url: `file://${src}` });
  await loaded.promise;
  const size = (await send("Page.getLayoutMetrics")).cssContentSize as Size;
  if (blocked.length) throw new Error(`${src}: blocked requests to ${blocked.join(", ")}`);
  const shot = await send("Page.captureScreenshot", {
    format: "png",
    captureBeyondViewport: true,
    clip: { x: 0, y: 0, width: size.width, height: size.height, scale: 1 },
  });
  await Bun.write(out, Buffer.from(String(shot.data), "base64"));
  console.log(`${out} ${Math.round(size.width)}x${Math.round(size.height)}`);
  sock.close();
} finally {
  proc.kill();
  await proc.exited;
  rmSync(profile, { recursive: true, force: true });
}
