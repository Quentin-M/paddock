// Written by paddock at every launch; edits are lost.
// Guard: cost rules that run in code. Bash file reads go through `read`, test and build output is
// reduced, large results get a digest A/B against omp's own cap, test-runner subagents get a narrow
// brief. Every decision and its outcome is appended to the session transcript for `paddock cost`.
// @ts-nocheck

import { createHash, randomBytes } from "node:crypto";
import { mkdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { isAbsolute, join, relative, resolve } from "node:path";

const PADDOCK = __PADDOCK__;
const CONFIG = __GUARD__;

const REFETCH_WINDOW_TURNS = 10;
const REDUCE_MIN_BYTES = 4096;
const MIN_REDUCED_BYTES = 64;
const REDUCE_MAX_LINES = 150;
const REDUCE_MAX_NAMES = 400;
const REDUCE_MAX_LINE = 500;
const DIGEST_MAX_BYTES = 1024;
const DIGEST_INPUT_BYTES = 256 * 1024;
const BRIEF =
  "Run exactly the command(s) below. Return counts, failing test names and their assertion lines. Do not read source, edit files or diagnose.";

const bytes = (text) => Buffer.byteLength(text, "utf8");

function tokenize(command) {
  const tokens = [];
  let word = "";
  let started = false;
  let glob = false;
  const push = () => {
    if (started) tokens.push({ text: word, glob });
    word = "";
    started = false;
    glob = false;
  };
  for (let i = 0; i < command.length; i++) {
    const c = command[i];
    if (c === "'") {
      const end = command.indexOf("'", i + 1);
      if (end < 0) return null;
      word += command.slice(i + 1, end);
      started = true;
      i = end;
    } else if (c === '"') {
      started = true;
      let j = i + 1;
      for (; j < command.length && command[j] !== '"'; j++) {
        if (command[j] === "$" || command[j] === "`") return null;
        if (command[j] === "\\") {
          j++;
          if (j >= command.length) return null;
          if (!'"\\$`'.includes(command[j])) word += "\\";
        }
        word += command[j];
      }
      if (j >= command.length) return null;
      i = j;
    } else if (c === "\\") {
      if (i + 1 >= command.length || command[i + 1] === "\n") return null;
      word += command[++i];
      started = true;
    } else if (c === " " || c === "\t") {
      push();
    } else if ("|&;<>(){}$`!\n#".includes(c)) {
      return null;
    } else if (c === "~" && !started) {
      return null;
    } else {
      if ("*?[".includes(c)) glob = true;
      word += c;
      started = true;
    }
  }
  push();
  return tokens;
}

function readableFile(token, cwd) {
  if (token.glob || token.text === "" || token.text.startsWith("-")) return false;
  const abs = resolve(cwd, token.text);
  const rel = relative(cwd, abs);
  if (rel === "" || rel.startsWith("..") || isAbsolute(rel)) return false;
  try {
    return statSync(abs).isFile();
  } catch {
    return false;
  }
}

/** The omp `read` call that replaces a bash command reading worktree files, or null when the command is anything else. */
function replacementRead(command, cwd) {
  const tokens = tokenize(command);
  if (!tokens || tokens.length < 2) return null;
  const [name, ...args] = tokens.map((t) => t.text);
  const files = (list) => (list.length > 0 && list.every((t) => readableFile(t, cwd)) ? list.map((t) => t.text) : null);
  const one = (file, selector) => {
    const path = files([file]);
    return path ? [`read ${path[0]}${selector}`] : null;
  };
  let reads = null;
  if (name === "cat") {
    const rest = tokens.slice(1).filter((t) => t.text !== "-n");
    const paths = files(rest);
    reads = paths ? paths.map((p) => `read ${p}`) : null;
  } else if (name === "nl") {
    reads = args.length === 1 ? one(tokens[1], "") : null;
  } else if (name === "sed") {
    const m = args.length === 3 && args[0] === "-n" ? /^(\d+)(?:,(\d+))?p$/.exec(args[1]) : null;
    if (m) {
      const from = Number(m[1]);
      const to = m[2] === undefined ? from : Number(m[2]);
      if (from >= 1 && to >= from) reads = one(tokens[3], from === to ? `:${from}` : `:${from}-${to}`);
    }
  } else if (name === "head" || name === "tail") {
    let count;
    if (args.length === 3 && args[0] === "-n" && /^\d+$/.test(args[1])) count = Number(args[1]);
    else if (args.length === 2 && /^-n\d+$/.test(args[0])) count = Number(args[0].slice(2));
    if (count >= 1) reads = one(tokens[tokens.length - 1], name === "head" ? `:1-${count}` : `:-${count}`);
  }
  return reads ? reads.join(", ") : null;
}

const GO_FAIL = { re: /^\s*--- FAIL: /, after: 12, cont: /^\s+\S/ };
const PROFILES = {
  go: {
    shape: /^(ok|FAIL)\s+\S+\s+(\d|\(cached\))|^\s*--- FAIL: /m,
    summary: /^(FAIL\b|exit status \d+|# \S+|\S+\.go:\d+:\d+: )/,
    names: [GO_FAIL, { re: /^panic: /, after: 8, cont: /\S/ }],
    evidence: /^\s+(\S+\.go:\d+(:\d+)?: |Error Trace:|Error:|Messages:|expected:|actual\s*:)/,
  },
  pytest: {
    shape: /^={3,} (test session starts|FAILURES|short test summary)/m,
    summary: /^(={3,} (?!test session starts).* ={3,}$|(FAILED|ERROR) \S+)/,
    names: [{ re: /^_{3,} .+ _{3,}$/, after: 0 }],
    evidence: /^(E\s|\S+\.py:\d+: )/,
  },
  js: {
    shape: /^\s*(Tests:|Test Suites:|Test Files\s)|^\(fail\) |^bun test v/m,
    summary: /^\s*(Tests?:|Test Suites:|Test Files\s|Snapshots:|Time:|Duration|Ran \d+ tests|\d+ (pass|fail|passing|failing|skipped)\b|Tests\s+\d)/,
    names: [{ re: /^\s*(●|\(fail\)|FAIL\s|✕|×|✗)/, after: 0 }],
    evidence: /^\s*(expect\(|Expected|Received|- Expected|\+ Received|AssertionError|\w*Error:|error:|>\s*\d+ \||at .*\.(test|spec)\.\w+:\d+)/,
  },
  cargo: {
    shape: /^test result: /m,
    summary: /^(test result:|error(\[E\d+\])?: |\s+--> )/,
    names: [
      { re: /^test .* \.\.\. FAILED$/, after: 0 },
      { re: /^---- .* stdout ----$/, after: 10, cont: /\S/ },
      { re: /^failures:$/, after: 30, cont: /^\s+\S/ },
    ],
    evidence: /^\s*(thread '.*' panicked at|assertion|left:|right:)/,
  },
  mvn: {
    shape: /^\[INFO\] BUILD /m,
    summary: /^(\[ERROR\] |\[INFO\] (BUILD|Results:|Reactor Summary)|BUILD |.*Tests run:.*Skipped: \d+$)/,
    names: [],
    evidence: /(?!)/,
  },
  gradle: {
    shape: /^BUILD (SUCCESSFUL|FAILED)/m,
    summary: /^(BUILD (SUCCESSFUL|FAILED)|\d+ tests? completed|FAILURE: |> Task \S+ FAILED|Execution failed for task)/,
    names: [
      { re: /^\S.* > .* FAILED$/, after: 6, cont: /^\s+\S/ },
      { re: /^\* What went wrong:/, after: 3, cont: /\S/ },
    ],
    evidence: /(?!)/,
  },
};

const CD_LIKE = new Set(["cd", "pushd", "popd", "export", "set", "unset"]);
const WRAPPERS = new Set(["make", "just", "tox", "nox"]);
const PASS_THROUGH = new Set(["time", "env", "nice", "nohup", "exec", "command"]);

function shellSegments(command) {
  const segments = [];
  let words = [];
  let word = "";
  let started = false;
  const endWord = () => {
    if (started) words.push(word);
    word = "";
    started = false;
  };
  const endSegment = () => {
    endWord();
    if (words.length > 0) segments.push(words);
    words = [];
  };
  for (let i = 0; i < command.length; i++) {
    const c = command[i];
    if (c === "'" || c === '"') {
      let j = i + 1;
      for (; j < command.length && command[j] !== c; j++) {
        if (c === '"' && command[j] === "\\") j++;
        word += command[j] ?? "";
      }
      if (j >= command.length) return null;
      started = true;
      i = j;
    } else if (c === "\\") {
      word += command[++i] ?? "";
      started = true;
    } else if (c === " " || c === "\t") {
      endWord();
    } else if (c === "|" || c === ";" || c === "\n" || (c === "&" && command[i - 1] !== ">" && command[i - 1] !== "<" && command[i + 1] !== ">")) {
      endSegment();
    } else {
      word += c;
      started = true;
    }
  }
  endSegment();
  return segments;
}

function programOf(words) {
  let i = 0;
  for (; i < words.length; i++) {
    if (/^[A-Za-z_]\w*=/.test(words[i]) || PASS_THROUGH.has(words[i])) continue;
    if (words[i] === "timeout") {
      while (words[i + 1]?.startsWith("-")) i++;
      i++;
      continue;
    }
    break;
  }
  return words.slice(i);
}

function runnerOfSegment(words) {
  const [first, ...args] = words;
  if (first === undefined) return null;
  const program = first.split("/").pop();
  const subcommand = args.find((a) => !a.startsWith("-") && !a.startsWith("+"));
  if (program === "go") return args[0] === "test" ? "go" : false;
  if (program === "gotestsum") return "go";
  if (program === "pytest" || program === "py.test") return "pytest";
  if (/^python[\d.]*$/.test(program)) return args[args.indexOf("-m") + 1] === "pytest" && args.includes("-m") ? "pytest" : false;
  if (["jest", "vitest", "mocha"].includes(program)) return "js";
  if (["npx", "bunx", "pnpx"].includes(program)) return ["jest", "vitest", "mocha"].includes(subcommand) ? "js" : false;
  if (["npm", "pnpm", "yarn", "bun"].includes(program)) {
    const script = subcommand === "run" || subcommand === "exec" ? args.filter((a) => !a.startsWith("-"))[1] : subcommand;
    return script === "test" || ["jest", "vitest", "mocha"].includes(script) ? "js" : false;
  }
  if (program === "mvn" || program === "mvnw") return "mvn";
  if (program === "gradle" || program === "gradlew") return "gradle";
  if (program === "cargo") return ["test", "build", "nextest"].includes(subcommand) ? "cargo" : false;
  if (WRAPPERS.has(program)) return "wrapper";
  return false;
}

/** The runner a command invokes, or null unless every segment of it is a runner (or a harmless `cd`), so `git diff build.gradle` never counts. */
function commandRunner(command) {
  const segments = shellSegments(command);
  if (!segments) return null;
  let runner = null;
  for (const words of segments) {
    const run = programOf(words);
    if (run.length === 0 || CD_LIKE.has(run[0])) continue;
    const found = runnerOfSegment(run);
    if (!found) return null;
    runner ??= found;
  }
  return runner;
}

function runnerOf(command, text) {
  const runner = commandRunner(command);
  if (runner !== "wrapper") return runner;
  for (const [name, p] of Object.entries(PROFILES)) if (p.shape.test(text)) return name;
  return null;
}

/** The summary, failing names and bounded assertion lines of a test or build log; `recognized` counts the summary and failure-name lines among them. */
function reduceLog(runner, text) {
  const profile = PROFILES[runner];
  const lines = text.split("\n");
  const kept = [];
  let window = null;
  let remaining = 0;
  let evidenceKept = 0;
  let extra = 0;
  let recognized = 0;
  for (const line of lines) {
    const clipped = line.length > REDUCE_MAX_LINE ? `${line.slice(0, REDUCE_MAX_LINE)}…` : line;
    const named = profile.names.find((n) => n.re.test(line));
    if (named) {
      window = named;
      remaining = named.after;
      evidenceKept = 0;
      recognized++;
      if (kept.length < REDUCE_MAX_NAMES) kept.push(clipped);
    } else if (profile.summary.test(line)) {
      window = null;
      recognized++;
      if (kept.length < REDUCE_MAX_NAMES) kept.push(clipped);
    } else if (window && remaining > 0 && window.cont.test(line)) {
      remaining--;
      if (extra < REDUCE_MAX_LINES) {
        kept.push(clipped);
        extra++;
      }
    } else {
      window = null;
      if (profile.evidence.test(line) && evidenceKept < 12 && extra < REDUCE_MAX_LINES) {
        evidenceKept++;
        extra++;
        kept.push(clipped);
      }
    }
  }
  return { body: kept.join("\n"), dropped: lines.length - kept.length, recognized };
}

function hashFraction(id) {
  return createHash("sha256").update(String(id)).digest().readUInt32BE(0) / 2 ** 32;
}

function textOf(content) {
  if (!Array.isArray(content) || content.length === 0 || content.some((c) => c?.type !== "text")) return null;
  return content.map((c) => c.text).join("");
}

function callSummary(event) {
  const input = event.input ?? {};
  if (typeof input.command === "string") return input.command;
  if (typeof input.path === "string") return input.path;
  if (typeof input.pattern === "string") return input.pattern;
  return event.toolName;
}

function modelText(message) {
  return (message?.content ?? [])
    .filter((p) => p.type === "text")
    .map((p) => p.text)
    .join("")
    .trim();
}

function cutBytes(text, max) {
  if (bytes(text) <= max) return text;
  return Buffer.from(text, "utf8").subarray(0, max).toString("utf8").replace(/\uFFFD$/, "");
}

export default function (pi) {
  let turn = 0;
  let decided = false;
  let spills = 0;
  const watches = [];
  const refetchCalls = new Set();
  const pendingBlocks = [];
  const warned = new Set();

  const failOpen = (hook) => (handler) => async (event, ctx) => {
    try {
      return await handler(event, ctx);
    } catch (err) {
      if (!warned.has(hook)) {
        warned.add(hook);
        console.error(`paddock-guard: ${hook} failed, continuing without it: ${err?.message ?? err}`);
      }
    }
  };

  const identity = (ctx) => {
    const agent = ctx.agent;
    return { kind: agent?.kind ?? "main", id: agent?.id ?? "", name: agent?.kind === "sub" ? agent.name : "main" };
  };

  function decision(ctx, kind, section, variant, input, action, links) {
    const id = randomBytes(8).toString("hex");
    const entry = { v: 1, id, kind, intervention: section.intervention, version: section.version, variant, agent: identity(ctx), input, action };
    if (links && Object.keys(links).length > 0) entry.links = links;
    pi.appendEntry("paddock.decision", entry);
    return id;
  }

  const outcome = (decisionId, kind, signals) => pi.appendEntry("paddock.outcome", { v: 1, decision: decisionId, kind, signals });

  function watch(decisionId, kind, files) {
    watches.push({ decisionId, kind, files, turn });
  }

  function settleWatches(final) {
    for (let i = watches.length - 1; i >= 0; i--) {
      if (final || turn - watches[i].turn > REFETCH_WINDOW_TURNS) {
        const [w] = watches.splice(i, 1);
        outcome(w.decisionId, w.kind, { refetch: false });
      }
    }
  }

  const verbatim = (pointer) => (pointer.startsWith("local://") ? `${pointer}:raw` : pointer);

  const targets = (path, file) => path === file || (path.startsWith(file) && path[file.length] === ":");

  /**
   * Where the whole output of a result lives and how big it was. The `[raw output: ...]` footer names the stream's own
   * spill; `details.meta.truncation` can name a second spill omp made of the already-capped text, so it ranks below the footer.
   */
  async function locateOutput(ctx, event, text) {
    const truncation = event.details?.meta?.truncation;
    const id =
      /\[raw output: local:\/\/(\d+)\.log(?::raw)?\]/.exec(text)?.[1] ??
      truncation?.artifactId ??
      /Read local:\/\/(\d+)\.log for full output/.exec(text)?.[1];
    if (id === undefined) return { size: bytes(text), raw: text, id: undefined, pointer: undefined, files: [] };
    const pointer = `local://${id}.log`;
    const real = await ctx.sessionManager.getArtifactPath?.(String(id));
    let raw = null;
    if (real) {
      try {
        raw = readFileSync(real, "utf8");
      } catch {}
    }
    const reported = String(truncation?.artifactId) === String(id) ? truncation.totalBytes : undefined;
    const size = reported ?? (raw === null ? bytes(text) : bytes(raw));
    return { size, raw, id: String(id), pointer, files: real ? [pointer, real] : [pointer] };
  }

  async function spillOutput(ctx, located, text) {
    if (located.pointer) return located;
    const manager = ctx.sessionManager;
    const id = await manager.saveArtifact?.(text);
    if (id !== undefined) {
      const real = await manager.getArtifactPath?.(id);
      const pointer = `local://${id}.log`;
      return { ...located, id, pointer, files: real ? [pointer, real] : [pointer] };
    }
    const session = manager.getSessionId?.() ?? "session";
    const dir = join(tmpdir(), "paddock-guard", String(session));
    mkdirSync(dir, { recursive: true });
    const file = join(dir, `${Date.now()}-${spills++}.log`);
    writeFileSync(file, text);
    return { ...located, pointer: file, files: [file] };
  }

  async function digestOf(ctx, section, intent, command, output) {
    const model = ctx.models.resolve(section.role);
    if (!model) throw new Error(`no model for ${section.role}`);
    // omp resolves pi-ai for extensions at runtime; a static import breaks loading anywhere else.
    const { completeSimple } = await import("@oh-my-pi/pi-ai");
    const signal = AbortSignal.timeout(section.timeout_ms);
    const prompt = [
      intent ? `Intent: ${intent}` : "",
      command ? `Call: ${command}` : "",
      "Output:",
      cutBytes(output, DIGEST_INPUT_BYTES),
    ]
      .filter(Boolean)
      .join("\n");
    const request = completeSimple(
      model,
      {
        systemPrompt: [
          `Answer what the intent asks from the tool output below, in at most ${DIGEST_MAX_BYTES} bytes. Quote exact names, paths, numbers and error lines. No preamble.`,
        ],
        messages: [{ role: "user", content: prompt, timestamp: Date.now() }],
      },
      {
        apiKey: ctx.modelRegistry.resolver(model, ctx.sessionManager.getSessionId?.()),
        // The gateway rejects the "minimal" effort that completeSimple sends when none is set.
        reasoning: "low",
        maxTokens: 1024,
        signal,
      },
    );
    const timeout = Promise.withResolvers();
    signal.addEventListener("abort", () => timeout.reject(new Error(`digest timed out after ${section.timeout_ms}ms`)), { once: true });
    const message = await Promise.race([request, timeout.promise]);
    if (message.stopReason === "error" || message.stopReason === "aborted") throw new Error(`digest ${message.stopReason}`);
    const text = modelText(message);
    if (!text) throw new Error("digest was empty");
    return cutBytes(text, DIGEST_MAX_BYTES);
  }

  async function reduceResult(event, ctx, text) {
    const section = CONFIG.reduce;
    if (!section?.enabled || event.toolName !== "bash") return null;
    const command = String(event.input?.command ?? "");
    const runner = runnerOf(command, text);
    if (!runner) return null;
    const located = await locateOutput(ctx, event, text);
    const bytesIn = located.size;
    if (bytesIn <= REDUCE_MIN_BYTES) return null;
    const reduced = reduceLog(runner, located.raw ?? text);
    const bytesOut = bytes(reduced.body);
    const skip = reduced.recognized < 1
      ? "no summary or failure lines recognised"
      : bytesOut < MIN_REDUCED_BYTES && bytesIn > 1024
        ? `reduction of ${bytesOut} bytes is too small`
        : bytesOut >= bytesIn * 0.9
          ? "reduction saves under 10%"
          : null;
    if (skip) {
      decision(
        ctx,
        "guard.reduce",
        section,
        "skip",
        { tool: "bash", command, runner, bytes: bytesIn },
        { reduced: false, reason: skip, bytes_in: bytesIn, bytes_out: bytesOut },
        { tool_call_id: event.toolCallId },
      );
      return null;
    }
    const log = await spillOutput(ctx, located, text);
    const id = decision(
      ctx,
      "guard.reduce",
      section,
      "reduce",
      { tool: "bash", command, runner, bytes: bytesIn },
      { bytes_in: bytesIn, bytes_out: bytesOut, lines_dropped: reduced.dropped, log: log.pointer },
      { tool_call_id: event.toolCallId },
    );
    watch(id, "guard.reduce", log.files);
    const footer = `[paddock reduced ${runner} output ${bytesIn} → ${bytesOut} bytes, ${reduced.dropped} lines dropped. Full log: ${verbatim(log.pointer)}]`;
    return [{ type: "text", text: `${reduced.body}\n${footer}` }];
  }

  async function digestResult(event, ctx, text) {
    const section = CONFIG.digest;
    if (!section || (section.main_only && identity(ctx).kind !== "main")) return null;
    if (!(section.tools ?? ["bash"]).includes(event.toolName) || refetchCalls.has(event.toolCallId)) return null;
    const located = await locateOutput(ctx, event, text);
    const size = located.size;
    if (size < section.min_bytes) return null;
    const variant = hashFraction(event.toolCallId) < section.share ? "digest" : "cap";
    const intent = typeof event.input?.i === "string" ? event.input.i : "";
    const call = callSummary(event);
    const input = { tool: event.toolName, call, intent, bytes: size };
    const links = { tool_call_id: event.toolCallId };
    const log = await spillOutput(ctx, located, text);
    if (variant === "cap") {
      watch(decision(ctx, "guard.digest", section, "cap", input, { digest: false, log: log.pointer }, links), "guard.digest", log.files);
      return null;
    }
    let digest;
    try {
      digest = await digestOf(ctx, section, intent, call, log.raw ?? text);
    } catch (err) {
      watch(
        decision(ctx, "guard.digest", section, "digest", input, { digest: false, fallback: "cap", reason: String(err?.message ?? err), log: log.pointer }, links),
        "guard.digest",
        log.files,
      );
      return null;
    }
    const footer = `[paddock digest of ${size} bytes. Full output: ${verbatim(log.pointer)}]`;
    const id = decision(
      ctx,
      "guard.digest",
      section,
      "digest",
      input,
      { digest: true, bytes_in: size, digest_bytes: bytes(digest), log: log.pointer },
      links,
    );
    watch(id, "guard.digest", log.files);
    return [{ type: "text", text: `${digest}\n${footer}` }];
  }

  function briefTask(event, ctx) {
    const section = CONFIG.brief;
    const input = event.input ?? {};
    const listed = new Set((section?.agents ?? []).map((a) => String(a).toLowerCase()));
    if (listed.size === 0) return null;
    const targeted = (item) => listed.has(String(item?.agent ?? "task").toLowerCase());
    const brief = (item) => ({ ...item, task: `${BRIEF}\n\n${item.task}` });
    const fresh = (item) => targeted(item) && typeof item.task === "string" && !item.task.startsWith(BRIEF);
    let revised;
    const indexes = [];
    if (Array.isArray(input.tasks)) {
      const tasks = input.tasks.map((item, i) => {
        if (!fresh(item)) return item;
        indexes.push(i);
        return brief(item);
      });
      revised = { ...input, tasks };
    } else if (fresh(input)) {
      indexes.push(0);
      revised = brief(input);
    }
    if (indexes.length === 0) return null;
    decision(
      ctx,
      "guard.brief",
      section,
      "brief",
      { tool: "task", agents: [...listed], items: indexes.length },
      { template: BRIEF, item_indexes: indexes },
      { tool_call_id: event.toolCallId },
    );
    return { input: revised };
  }

  function blockRead(event, ctx) {
    const section = CONFIG.block;
    if (!section?.enabled || typeof event.input?.command !== "string") return null;
    const replacement = replacementRead(event.input.command, ctx.cwd);
    if (!replacement) return null;
    const reason = `Use the read tool, not bash: ${replacement}`;
    const id = decision(
      ctx,
      "guard.block",
      section,
      "block",
      { tool: "bash", command: event.input.command },
      { blocked: true, reason, replacement },
      { tool_call_id: event.toolCallId },
    );
    pendingBlocks.push({ id, toolCallId: event.toolCallId });
    return { block: true, reason };
  }

  function trackNextCall(event) {
    for (let i = pendingBlocks.length - 1; i >= 0; i--) {
      if (pendingBlocks[i].toolCallId === event.toolCallId) continue;
      const [b] = pendingBlocks.splice(i, 1);
      outcome(b.id, "guard.block", { next_tool: event.toolName, blocked_then: callSummary(event) });
    }
  }

  function trackRefetch(event) {
    const path = event.input?.path;
    if ((event.toolName !== "read" && event.toolName !== "grep") || typeof path !== "string") return;
    for (let i = watches.length - 1; i >= 0; i--) {
      const w = watches[i];
      if (!w.files.some((f) => targets(path, f))) continue;
      watches.splice(i, 1);
      refetchCalls.add(event.toolCallId);
      outcome(w.decisionId, w.kind, { refetch: true, turns_after: turn - w.turn });
    }
  }

  pi.on(
    "session_start",
    failOpen("session_start")((_event, ctx) => {
      if (decided || identity(ctx).kind !== "main" || !process.env.PADDOCK_MAIN_DECISION) return;
      const entry = JSON.parse(process.env.PADDOCK_MAIN_DECISION);
      const valid =
        entry?.v === 1 &&
        entry.kind === "main.model" &&
        [entry.id, entry.intervention, entry.variant].every((s) => typeof s === "string" && s !== "") &&
        entry.agent && typeof entry.agent === "object" &&
        entry.input && typeof entry.input === "object" &&
        entry.action && typeof entry.action === "object";
      if (!valid) throw new Error("PADDOCK_MAIN_DECISION is not a main.model decision");
      decided = true;
      pi.appendEntry("paddock.decision", entry);
    }),
  );

  pi.on(
    "turn_start",
    failOpen("turn_start")(() => {
      turn++;
      settleWatches(false);
    }),
  );

  pi.on(
    "session_shutdown",
    failOpen("session_shutdown")(() => settleWatches(true)),
  );

  pi.on("tool_call", async (event, ctx) => {
    await failOpen("tool_call.outcomes")(() => {
      trackNextCall(event);
      trackRefetch(event);
    })(event, ctx);
    if (event.toolName === "bash") return failOpen("tool_call.block")((e, c) => blockRead(e, c) ?? undefined)(event, ctx);
    if (event.toolName === "task") return failOpen("tool_call.brief")((e, c) => briefTask(e, c) ?? undefined)(event, ctx);
  });

  pi.on(
    "tool_result",
    failOpen("tool_result")(async (event, ctx) => {
      const text = textOf(event.content);
      if (text === null) return;
      const reduced = await reduceResult(event, ctx, text);
      if (reduced) return { content: reduced };
      const digested = await digestResult(event, ctx, text);
      if (digested) return { content: digested };
    }),
  );
}
