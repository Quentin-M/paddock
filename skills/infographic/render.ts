// bun render.ts <in.html> [out.png]: rasterize an infographic page at its full height,
// with scripts off and every network request blocked, so the PNG shows exactly the static page.
// A copy goes to ~/Downloads/Infographics/<session name> - <headline>.png.
import { spawn } from "bun";
import { closeSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, openSync, readFileSync, readSync, rmSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";

type Target = { type: string; webSocketDebuggerUrl: string };
type Reply = { id?: number; method?: string; params?: unknown; result?: Record<string, unknown>; error?: unknown };
type Paused = { requestId: string; request: { url: string } };
type Size = { width: number; height: number };
type DomNode = { nodeName: string; nodeValue: string; attributes?: string[]; children?: DomNode[] };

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
  [chrome, "--headless", "--disable-gpu", "--hide-scrollbars", "--use-mock-keychain", "--remote-debugging-port=0",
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

function find(node: DomNode, name: string): DomNode | undefined {
  if (node.nodeName === name) return node;
  for (const child of node.children ?? []) {
    const hit = find(child, name);
    if (hit) return hit;
  }
}

function text(node: DomNode): string {
  const attrs = node.attributes ?? [];
  if (attrs[attrs.indexOf("class") + 1]?.split(/\s+/).includes("pill")) return "";
  return node.nodeName === "#text" ? node.nodeValue : (node.children ?? []).map(text).join("");
}

function firstLine(file: string): string {
  const head = Buffer.alloc(64 * 1024);
  const fd = openSync(file, "r");
  try {
    return head.toString("utf8", 0, readSync(fd, head)).split("\n", 1)[0];
  } finally {
    closeSync(fd);
  }
}

// omp keeps a session's current title on the first line of its file. A subagent's file sits in a
// folder named after its parent's file and may have no title of its own.
function sessionName(): string {
  for (let file = process.env.PI_SESSION_FILE; file && existsSync(file); file = `${dirname(file)}.jsonl`) {
    const first = JSON.parse(firstLine(file)) as { type: string; title?: string };
    if (first.type === "title" && first.title) return first.title;
  }
  return "Untitled session";
}

const fileName = (s: string) =>
  s.replace(/[/:\\\p{Cc}]+/gu, "-").replace(/\s+/g, " ").trim().replace(/^\.+/, "").slice(0, 80).trim();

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
  const h1 = find((await send("DOM.getDocument", { depth: -1 })).root as DomNode, "H1");
  const title = h1 && fileName(text(h1));
  if (!title) throw new Error(`${src}: no <h1> headline to name the saved copy`);
  const library = join(homedir(), "Downloads", "Infographics");
  mkdirSync(library, { recursive: true });
  const saved = join(library, `${fileName(sessionName())} - ${title}.png`);
  copyFileSync(out, saved);
  console.log(`saved ${saved}`);
  sock.close();
} finally {
  proc.kill();
  await proc.exited;
  rmSync(profile, { recursive: true, force: true });
}
