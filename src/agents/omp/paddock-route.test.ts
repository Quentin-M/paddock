import { beforeEach, describe, expect, test } from "bun:test";
import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as routeMod from "./paddock-route.ts";
import { createRouteShared, createRouteState } from "./paddock-reload.ts";

const ROUTING = {
  intervention: "route/1",
  version: "eeeeeeeeeeee",
  agents: ["task"],
  classifier: "@router",
  floor: 0.7,
  timeout_ms: 2000,
  classifier_timeout_ms: 80,
  order: ["routine", "standard", "demanding"],
  fixed: { reviewer: ["gw/sol1", "gw/sol2"] },
  prompt: "Answer the facts of each assignment.",
  tiers: {
    routine: ["gw/hydrogen", "gw/ergo"],
    standard: ["gw/neon"],
    demanding: ["gw/opus"],
  },
};

let dir: string;
const mod = routeMod;
let shared: any;
let activeConfig: any;
let handlers: Record<string, (...a: any[]) => any>;
let command: (args: string, ctx: any) => Promise<void>;
let entries: { type: string; data: any }[];
let notes: string[];
let sent: { message: any; options: any }[];
let completions: any[];
let verdict: (items: any[]) => any;
let n = 0;

/** Stands in for `paddock route pick`: a given tier stays, facts are placed as route.Place does. */
function fakePaddock(model: (tier: string) => string = tier => (tier.startsWith("fixed:") ? ROUTING.fixed[tier.slice(6)][0] : ROUTING.tiers[tier][0])) {
  const bin = join(dir, "paddock");
  const script = [
    "#!/bin/sh",
    `echo "$@" >> "${dir}/argv"`,
    "IN=$(cat)",
    `echo "$IN" > "${dir}/stdin"`,
    `TIER=$(echo "$IN" | sed -n 's/.*"tier":"\\([a-z:]*\\)".*/\\1/p')`,
    "BASIS=",
    'if [ -z "$TIER" ]; then',
    `  BASIS=',"basis":"placed"'`,
    '  case "$IN" in',
    `  *'"review":true'*) TIER=fixed:reviewer;;`,
    `  *'"security":true'*|*'"design":true'*) TIER=demanding;;`,
    `  *'"code":true'*|*'"mutates":true'*) TIER=standard;;`,
    `  *) CONF=$(echo "$IN" | sed -n 's/.*"confidence":\\([0-9.]*\\).*/\\1/p')`,
    '     if awk "BEGIN{exit !($CONF < 0.7)}"; then TIER=standard; else TIER=routine; fi;;',
    "  esac",
    "fi",
    "case $TIER in",
    ...["fixed:reviewer", "routine", "standard", "demanding"].map(t => `${t}) M=${model(t)};;`),
    "esac",
    'echo "{\\"model\\":\\"$M\\",\\"tier\\":\\"$TIER\\"$BASIS,\\"policy\\":\\"uniform\\",\\"stats\\":{}}"',
  ];
  writeFileSync(bin, script.join("\n") + "\n");
  chmodSync(bin, 0o755);
  return bin;
}

function load(bin = fakePaddock(), overrides: any = {}) {
  shared = createRouteShared();
  activeConfig = { ...ROUTING, paddock: bin, ...overrides };
  mod.deps.complete = async (_model: any, context: any) => {
    completions.push(context);
    const sent = JSON.parse(context.messages[0].content.replace(/^<assignments>|<\/assignments>$/g, ""));
    return { stopReason: "stop", content: [{ type: "text", text: JSON.stringify(verdict(sent.items)) }] };
  };
  handlers = mount();
}

function mount() {
  const instance = mod.create(
    {
      appendEntry: (type: string, data: any) => entries.push({ type, data }),
      sendMessage: (message: any, options: any) => sent.push({ message, options }),
    },
    activeConfig,
    createRouteState(shared),
  );
  command = instance.commands.route;
  return instance.hooks;
}

function ctxOf(kind = "main", id = "", branch: any[] = []) {
  return {
    agent: { kind, id, name: kind === "main" ? "main" : "task" },
    cwd: "/repo",
    models: { resolve: (spec: string) => (spec === "@router" ? { provider: "gw", id: "hydrogen" } : undefined) },
    modelRegistry: { resolver: () => "key" },
    sessionManager: { getSessionId: () => "s1", getBranch: () => branch },
    ui: { notify: (m: string) => notes.push(m) },
  };
}

const item = (extra: any = {}) => ({ agent: "task", task: "do it", solutionSpace: "any", ...extra });
const flat = (extra: any = {}) => item(extra);
const batch = (...tasks: any[]) => ({ context: "shared", tasks });
const spawn = (callId: string, index = 0, extra: any = {}) => ({
  type: "before_subagent_spawn",
  agent: "task",
  invocationKind: "task",
  patterns: [],
  spawnKey: `Agent${index}`,
  parentToolCallId: callId,
  itemIndex: index,
  ...extra,
});
const decisions = () => entries.filter(e => e.type === "paddock.decision").map(e => e.data);
const outcomes = () => entries.filter(e => e.type === "paddock.outcome").map(e => e.data);
const FACTS_OF: Record<string, object> = { routine: {}, standard: { code: true }, demanding: { design: true }, review: { review: true } };
const ok = (...tiers: [string, number][]) => (items: any[]) => ({
  items: items.map((it, i) => ({ index: it.index, ...FACTS_OF[tiers[i][0]], confidence: tiers[i][1] })),
});

beforeEach(async () => {
  dir = mkdtempSync(join(tmpdir(), "route-test-"));
  entries = [];
  notes = [];
  sent = [];
  completions = [];
  verdict = ok(["routine", 0.9], ["demanding", 0.9]);
  await load();
});

describe("spawn routing", () => {
  test("flat shape: classifies, picks in the tier, returns model and note, logs the decision", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "c1", input: flat({ name: "Fix" }) });
    const r = await handlers.before_subagent_spawn(spawn("c1"), ctxOf());
    expect(r).toEqual({ model: "gw/hydrogen", note: "Routed to the routine tier by uniform pick (placed)." });
    expect(JSON.parse(readFileSync(join(dir, "stdin"), "utf8"))).toEqual({
      intervention: "route/1",
      seed: "Agent0",
      facts: { confidence: 0.9, review: false, security: false, design: false, code: false, mutates: false },
      floor: 0.7,
      tiers: ROUTING.tiers,
      reviewers: ["gw/sol1", "gw/sol2"],
      authors: [],
    });
    expect(readFileSync(join(dir, "argv"), "utf8").trim()).toBe("route pick");
    const [d] = decisions();
    expect(d).toMatchObject({
      v: 1,
      kind: "route",
      intervention: "route/1",
      version: "eeeeeeeeeeee",
      variant: "gw/hydrogen",
      agent: { kind: "main", id: "", name: "main" },
      input: { task: "do it", solutionSpace: "any", context: "", name: "Fix", agent: "task" },
      action: { model: "gw/hydrogen", tier: "routine", policy: "uniform", stats: {}, basis: "placed" },
      classifier: { model: "gw/hydrogen", stop_reason: "stop", facts: { confidence: 0.9, code: false } },
      links: { tool_call_id: "c1", parent_tool_call_id: "c1", item_index: 0, spawn_key: "Agent0" },
    });
    expect(d.id).toMatch(/^[0-9a-f]{16}$/);
    expect(d.classifier.prompt.startsWith(`${ROUTING.prompt}\n\n<assignments>`)).toBe(true);
    expect(d.classifier.reply).toBe('{"items":[{"index":0,"confidence":0.9}]}');
    expect(d.classifier.latency_ms).toBeGreaterThanOrEqual(0);
  });

  test("tasks[] shape: one classifier request for the whole call, each item joined by index", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "c2", input: batch(item({ task: "A" }), item({ task: "B" })) });
    const [a, b] = await Promise.all([
      handlers.before_subagent_spawn(spawn("c2", 0), ctxOf()),
      handlers.before_subagent_spawn(spawn("c2", 1), ctxOf()),
    ]);
    expect(completions).toHaveLength(1);
    const sent = JSON.parse(completions[0].messages[0].content.replace(/^<assignments>|<\/assignments>$/g, ""));
    expect(sent).toEqual({
      context: "shared",
      items: [
        { index: 0, agent: "task", task: "A", solutionSpace: "any" },
        { index: 1, agent: "task", task: "B", solutionSpace: "any" },
      ],
    });
    expect(a.model).toBe("gw/hydrogen");
    expect(b.model).toBe("gw/opus");
    expect(decisions().map(d => [d.input.task, d.input.context, d.action.tier]).sort()).toEqual([
      ["A", "shared", "routine"],
      ["B", "shared", "demanding"],
    ]);
  });

  test("all-false facts below the floor run standard", async () => {
    verdict = ok(["routine", 0.69]);
    handlers.tool_call({ toolName: "task", toolCallId: "c3", input: flat() });
    const r = await handlers.before_subagent_spawn(spawn("c3"), ctxOf());
    expect(r.model).toBe("gw/neon");
    expect(decisions()[0].classifier.facts).toMatchObject({ code: false, confidence: 0.69 });
    expect(decisions()[0].action.tier).toBe("standard");
  });

  test("explicit model, other agents, eval spawns and missing call ids are left alone", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "c4", input: batch(item({ model: "x/y" })) });
    expect(await handlers.before_subagent_spawn(spawn("c4"), ctxOf())).toBeUndefined();
    handlers.tool_call({ toolName: "task", toolCallId: "c5", input: flat() });
    expect(await handlers.before_subagent_spawn(spawn("c5", 0, { agent: "explore" }), ctxOf())).toBeUndefined();
    expect(await handlers.before_subagent_spawn(spawn("c5", 0, { invocationKind: "eval" }), ctxOf())).toBeUndefined();
    expect(await handlers.before_subagent_spawn(spawn("c5", 0, { parentToolCallId: undefined }), ctxOf())).toBeUndefined();
    expect(decisions()).toEqual([]);
    expect(completions).toEqual([]);
  });

  test("the classifier sees only items it may route", async () => {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: "c6", input: batch(item({ task: "pinned", model: "x/y" }), item({ task: "free" })) });
    await handlers.before_subagent_spawn(spawn("c6", 1), ctxOf());
    const sent = JSON.parse(completions[0].messages[0].content.replace(/^<assignments>|<\/assignments>$/g, ""));
    expect(sent.items.map((i: any) => i.task)).toEqual(["free"]);
    expect(decisions()[0].action.tier).toBe("routine");
  });

  test("the classifier runs on the prompt route.json carries", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "c7", input: flat() });
    await handlers.before_subagent_spawn(spawn("c7"), ctxOf());
    expect(completions[0].systemPrompt).toEqual([ROUTING.prompt]);
  });
});

describe("fail open", () => {
  const reason = () => decisions().map(d => d.action);

  test("classifier role unresolved", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "f1", input: flat() });
    const ctx = ctxOf();
    ctx.models.resolve = () => undefined;
    expect(await handlers.before_subagent_spawn(spawn("f1"), ctx)).toBeUndefined();
    expect(reason()).toEqual([{ model: "", fail_open: true, reason: "classifier @router resolves to no model" }]);
    expect(decisions()[0].variant).toBe("");
  });

  test("classifier throws, or replies garbage, or skips the item", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "f2", input: flat() });
    mod.deps.complete = async () => {
      throw new Error("boom");
    };
    expect(await handlers.before_subagent_spawn(spawn("f2"), ctxOf())).toBeUndefined();
    handlers.tool_call({ toolName: "task", toolCallId: "f3", input: flat() });
    mod.deps.complete = async () => ({ stopReason: "stop", content: [{ type: "text", text: "not json" }] });
    expect(await handlers.before_subagent_spawn(spawn("f3"), ctxOf())).toBeUndefined();
    handlers.tool_call({ toolName: "task", toolCallId: "f4", input: flat() });
    mod.deps.complete = async () => ({ stopReason: "stop", content: [{ type: "text", text: '{"items":[]}' }] });
    expect(await handlers.before_subagent_spawn(spawn("f4"), ctxOf())).toBeUndefined();
    expect(reason().map(a => a.reason)).toEqual([
      "boom",
      'classifier reply unreadable (stop stop): JSON Parse error: Unexpected identifier "not"',
      "classifier reply has no facts for this item",
    ]);
    expect(decisions()[1].classifier).toMatchObject({ reply: "not json", stop_reason: "stop", facts: null });
  });

  test("classifier reply with an error stop reason", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "f5", input: flat() });
    mod.deps.complete = async () => ({ stopReason: "error", errorMessage: "no key", content: [] });
    expect(await handlers.before_subagent_spawn(spawn("f5"), ctxOf())).toBeUndefined();
    expect(reason()[0].reason).toBe("classifier error: no key");
  });

  test("route pick fails or names a model outside the tier", async () => {
    await load(join(dir, "missing-binary"));
    handlers.tool_call({ toolName: "task", toolCallId: "f6", input: flat() });
    expect(await handlers.before_subagent_spawn(spawn("f6"), ctxOf())).toBeUndefined();
    expect(reason()[0].reason).toBe("paddock route pick failed");
    await load(fakePaddock(() => "gw/other"));
    handlers.tool_call({ toolName: "task", toolCallId: "f7", input: flat() });
    expect(await handlers.before_subagent_spawn(spawn("f7"), ctxOf())).toBeUndefined();
    expect(reason().at(-1).reason).toBe("route pick returned gw/other, not one of the arms");
  });

  test("a spawn whose task text was never seen", async () => {
    expect(await handlers.before_subagent_spawn(spawn("nope"), ctxOf())).toBeUndefined();
    expect(reason()[0].reason).toBe("task text was not seen");
  });
});

describe("retry and escalation", () => {
  function failedResult(extra: any = {}) {
    return { toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 1, ...extra }] } };
  }

  async function firstAttempt(name = "Fix") {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: "r1", input: flat({ name }) });
    await handlers.before_subagent_spawn(spawn("r1"), ctxOf());
    return decisions()[0].id;
  }

  test("a failed sync child stamps a retry name and says so in additionalContext", async () => {
    const id = await firstAttempt();
    const r = handlers.tool_result(
      { toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 1, tokens: 120, requests: 3, durationMs: 900, resolvedModel: "gw/hydrogen:high", usage: { cost: { total: 0.04 } } }] } },
      ctxOf(),
    );
    expect(r).toEqual({ additionalContext: "task Fix failed (exit 1); retry it as name Fix~2 to run it one tier up." });
    expect(outcomes()).toEqual([
      { v: 1, decision: id, kind: "route", signals: { exit_code: 1, aborted: false, cost_usd: 0.04, tokens: 120, requests: 3, duration_ms: 900, model: "gw/hydrogen:high" } },
    ]);
  });

  test("failure reasons: aborted, retry failure, yield abort; success returns nothing", async () => {
    await firstAttempt();
    expect(handlers.tool_result(failedResult({ exitCode: 0, aborted: true }), ctxOf()).additionalContext).toContain("failed (aborted)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, retryFailure: { attempt: 3, errorMessage: "429" } }), ctxOf()).additionalContext).toContain("failed (retries gave up)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, extractedToolData: { yield: [{ status: "aborted" }] } }), ctxOf()).additionalContext).toContain("failed (yield aborted)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, extractedToolData: { yield: [{ status: "success" }] } }), ctxOf())).toBeUndefined();
    const last = outcomes().at(-1).signals;
    expect(last).toMatchObject({ exit_code: 0, aborted: false, yield_status: "success" });
    expect(outcomes()[1].signals).toMatchObject({ retry_failure: true, retry_error: "429" });
  });

  test("the retry runs one tier up, links retry_of, and rejects the failed attempt", async () => {
    const id = await firstAttempt();
    handlers.tool_result(failedResult(), ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "r2", input: flat({ name: "Fix~2" }) });
    const r = await handlers.before_subagent_spawn(spawn("r2", 0, { spawnKey: "Agent9" }), ctxOf());
    expect(r.model).toBe("gw/neon");
    expect(r.note).toBe("Routed to the standard tier by uniform pick (retry of Fix, one tier above routine).");
    expect(completions).toHaveLength(1);
    const retry = decisions()[1];
    expect(retry.links).toMatchObject({ retry_of: id, spawn_key: "Agent9" });
    expect(retry.classifier).toBeUndefined();
    expect(outcomes().at(-1)).toEqual({ v: 1, decision: id, kind: "route", signals: { rejected_by: retry.id } });

    handlers.tool_result({ toolName: "task", toolCallId: "r2", details: { results: [{ id: "Agent9", index: 0, exitCode: 1 }] } }, ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "r3", input: flat({ name: "Fix~3" }) });
    expect((await handlers.before_subagent_spawn(spawn("r3", 0, { spawnKey: "Agent10" }), ctxOf())).model).toBe("gw/opus");
  });

  test("a name that merely looks like a retry, or the retry of a success, rejects nothing", async () => {
    const id = await firstAttempt();
    handlers.tool_call({ toolName: "task", toolCallId: "r4", input: flat({ name: "Fix~2" }) });
    await handlers.before_subagent_spawn(spawn("r4", 0, { spawnKey: "Agent5" }), ctxOf());
    expect(decisions()[1].links.retry_of).toBeUndefined();
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([]);

    handlers.tool_result({ toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 0 }] } }, ctxOf());
    expect(outcomes().filter(o => o.decision === id && o.signals.rejected_by)).toEqual([]);
  });

  test("untracked results (async dispatch, unrouted children) write nothing", () => {
    expect(handlers.tool_result({ toolName: "task", toolCallId: "z", details: { results: [] } }, ctxOf())).toBeUndefined();
    expect(handlers.tool_result({ toolName: "task", toolCallId: "z", details: { results: [{ id: "A", index: 0, exitCode: 1 }] } }, ctxOf())).toBeUndefined();
    expect(outcomes()).toEqual([]);
  });
});

describe("child outcomes", () => {
  const assistant = (extra: any = {}) => ({
    role: "assistant",
    provider: "gw",
    model: "hydrogen",
    stopReason: "stop",
    usage: { input: 100, output: 20, cacheWrite: 5, cacheRead: 9000, cost: { total: 0.01 } },
    ...extra,
  });

  async function routed() {
    handlers.tool_call({ toolName: "task", toolCallId: "k1", input: flat() });
    await handlers.before_subagent_spawn(spawn("k1", 0, { spawnKey: "0-Fix" }), ctxOf());
    return decisions()[0].id;
  }

  test("agent_end in the routed child appends an outcome with test and yield signals", async () => {
    const id = await routed();
    const child = ctxOf("sub", "0-Fix");
    handlers.agent_start({}, child);
    handlers.tool_result({ toolName: "bash", input: { command: "ls" }, details: {}, isError: false }, child);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/route/pick.go" }, isError: false }, child);
    handlers.tool_result({ toolName: "bash", input: { command: "cd src && go test ./route/..." }, details: { exitCode: 1 }, isError: false }, child);
    handlers.tool_result({ toolName: "bash", input: { command: "go test ./route/..." }, details: {}, isError: false }, child);
    handlers.tool_result({ toolName: "yield", input: {}, details: { status: "success" } }, child);
    handlers.agent_end({ messages: [{ role: "user" }, assistant(), assistant()] }, child);
    const o = outcomes()[0];
    expect(o).toMatchObject({ v: 1, decision: id, kind: "route" });
    expect(o.signals).toMatchObject({
      exit_code: 0,
      aborted: false,
      yield_status: "success",
      tests: { ran: true, passed: true, command: "go test ./route/..." },
      cost_usd: 0.02,
      tokens: 250,
      requests: 2,
      model: "gw/hydrogen",
    });
  });

  test("failed tests, an aborted run and a non-terminal settle", async () => {
    await routed();
    const child = ctxOf("sub", "0-Fix");
    handlers.tool_result({ toolName: "write", input: { path: "t.py" }, details: { resolvedPath: "/repo/t.py" }, isError: false }, child);
    handlers.tool_result({ toolName: "bash", input: { command: "pytest" }, details: { exitCode: 2 } }, child);
    handlers.agent_end({ messages: [assistant()], willContinue: true }, child);
    expect(outcomes()).toEqual([]);
    handlers.agent_end({ messages: [assistant({ stopReason: "aborted" })] }, child);
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 1, aborted: true, tests: { ran: true, passed: false, command: "pytest" } });
  });

  test("children that were not routed, and the main session, write no outcome", async () => {
    await routed();
    handlers.agent_end({ messages: [assistant()] }, ctxOf("sub", "0-Other"));
    handlers.agent_end({ messages: [assistant()] }, ctxOf("main", "Main"));
    expect(outcomes()).toEqual([]);
  });

  test("a check run before the child's last edit says nothing about the work it handed back", async () => {
    await routed();
    const child = ctxOf("sub", "0-Fix");
    handlers.tool_result({ toolName: "bash", input: { command: "go test ./..." }, details: { exitCode: 0 } }, child);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, child);
    handlers.tool_result({ toolName: "bash", input: { command: "go test ./..." }, details: { exitCode: 1 } }, child);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, child);
    handlers.agent_end({ messages: [assistant()] }, child);
    expect(outcomes()[0].signals.tests).toBeUndefined();
  });
});

describe("/route", () => {
  async function routed(name: string, call: string) {
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name }) });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: `0-${name}` }), ctxOf());
    return decisions().at(-1).id;
  }

  test("reject and accept by id, by agent name, and by default the latest", async () => {
    const a = await routed("Alpha", "m1");
    const b = await routed("Beta", "m2");
    await command(`reject ${a}`, ctxOf());
    await command("reject beta", ctxOf());
    await command("accept 0-Alpha", ctxOf());
    await command("reject", ctxOf());
    expect(outcomes()).toEqual([
      { v: 1, decision: a, kind: "route", signals: { manual: "reject" } },
      { v: 1, decision: b, kind: "route", signals: { manual: "reject" } },
      { v: 1, decision: a, kind: "route", signals: { manual: "accept" } },
      { v: 1, decision: b, kind: "route", signals: { manual: "reject" } },
    ]);
    expect(notes[0]).toBe(`marked ${a} rejected`);
  });

  test("decisions from an earlier run of the session are found in the branch", async () => {
    const data = { v: 1, id: "ab".repeat(8), kind: "route", input: { name: "Old" }, links: {}, action: { model: "gw/neon" } };
    await command("reject Old", ctxOf("main", "", [{ customType: "paddock.decision", data }]));
    expect(outcomes()).toEqual([{ v: 1, decision: data.id, kind: "route", signals: { manual: "reject" } }]);
  });

  test("unknown targets and verbs write nothing", async () => {
    await command("reject ghost", ctxOf());
    await command("accept", ctxOf());
    await command("maybe", ctxOf());
    expect(outcomes()).toEqual([]);
    expect(notes).toEqual([
      "no routed decision matches ghost",
      "no routed decision yet",
      "usage: /route reject|accept [decision id or agent name]",
    ]);
  });
});

const userPrompt = (text: string) => [{ type: "message", message: { role: "user", content: text } }];

describe("a child finds its decision when omp's id differs from the spawn key", () => {
  async function routed(call: string, name: string, task: string, index = 0) {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name, task }) });
    await handlers.before_subagent_spawn(spawn(call, index, { spawnKey: name || `${call}:${index}` }), ctxOf());
    return decisions().at(-1).id;
  }
  const assistant = { role: "assistant", provider: "gw", model: "hydrogen", stopReason: "stop", usage: {} };
  const finish = (ctx: any) => mount().agent_end({ messages: [assistant] }, ctx);

  test("a reused name is allocated Fix-2: the prompt tells the two calls apart", async () => {
    const first = await routed("d1", "Fix", "repair the parser");
    const second = await routed("d2", "Fix", "repair the lexer");
    finish(ctxOf("sub", "Fix-2", userPrompt("<assignment>\nrepair the lexer\n</assignment>")));
    finish(ctxOf("sub", "Fix", userPrompt("repair the parser")));
    expect(outcomes().map(o => o.decision)).toEqual([second, first]);
  });

  test("no name: the generated id is found by the prompt, once", async () => {
    const id = await routed("d3", "", "count the files");
    const child = ctxOf("sub", "calm-otter", userPrompt("count the files"));
    finish(child);
    finish(ctxOf("sub", "calm-otter", userPrompt("count the files")));
    expect(outcomes().map(o => o.decision)).toEqual([id, id]);
    const stray = ctxOf("sub", "other-fox", userPrompt("count the files"));
    finish(stray);
    expect(outcomes()).toHaveLength(2);
  });

  test("another agent kind with the same text does not take the record", async () => {
    await routed("d4", "Fix", "run the build");
    const reviewer = ctxOf("sub", "Rev", userPrompt("review: run the build"));
    reviewer.agent.name = "reviewer";
    finish(reviewer);
    expect(outcomes()).toEqual([]);
  });

  test("the parent's dispatch result binds the id, no prompt needed", async () => {
    const id = await routed("d5", "", "x");
    handlers.tool_result({ toolName: "task", toolCallId: "d5", details: { progress: [{ id: "Zed", index: 0, agent: "task" }], results: [] } }, ctxOf());
    finish(ctxOf("sub", "Zed"));
    expect(outcomes().map(o => o.decision)).toEqual([id]);
  });

  test("editing tools in the child mark the record as edited for review matching", async () => {
    const id = await routed("d6", "Fix", "patch it");
    const child = ctxOf("sub", "Fix-3", userPrompt("patch it"));
    mount().tool_result({ toolName: "edit", input: {}, isError: false }, child);
    handlers.tool_result({ toolName: "task", toolCallId: "rv", details: { results: [{ id: "Rev", index: 0, agent: "reviewer", exitCode: 0, task: "look at the diff", output: "PASS\nlooks right" }] } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "route", signals: { reviewer: "PASS" } }]);
  });
});

describe("failures stay failures", () => {
  async function routed(call = "e1", name = "Fix") {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name }) });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: name }), ctxOf());
    return decisions().at(-1).id;
  }

  test("the parent reports exit 1 for an aborted child whose exit code was 0", async () => {
    const id = await routed();
    handlers.tool_result({ toolName: "task", toolCallId: "e1", details: { results: [{ id: "Fix", index: 0, exitCode: 0, aborted: true }] } }, ctxOf());
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 1, aborted: true });
    expect(outcomes()[0].decision).toBe(id);
  });

  test("a yield abort counts as exit 1 on both sides", async () => {
    await routed();
    handlers.tool_result({ toolName: "task", toolCallId: "e1", details: { results: [{ id: "Fix", index: 0, exitCode: 0, extractedToolData: { yield: [{ status: "aborted" }] } }] } }, ctxOf());
    const child = ctxOf("sub", "Fix");
    handlers.tool_result({ toolName: "yield", input: {}, details: { status: "aborted" } }, child);
    handlers.agent_end({ messages: [{ role: "assistant", stopReason: "stop", usage: {} }] }, child);
    expect(outcomes().map(o => [o.signals.exit_code, o.signals.aborted])).toEqual([[1, true], [1, true]]);
  });

  test("a child that ended in an error exits 1; a clean one exits 0", async () => {
    await routed();
    const child = ctxOf("sub", "Fix");
    handlers.agent_end({ messages: [{ role: "assistant", stopReason: "error", usage: {} }] }, child);
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 1, aborted: false });
  });
});

describe("async jobs", () => {
  const asyncResult = (jobs: any[], content = "done") => ({
    message: { role: "custom", customType: "async-result", content, details: { jobs } },
  });

  async function dispatched(name = "Fix") {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: "a1", input: flat({ name }) });
    await handlers.before_subagent_spawn(spawn("a1", 0, { spawnKey: name }), ctxOf());
    handlers.tool_result({ toolName: "task", toolCallId: "a1", details: { progress: [{ id: "Fix", index: 0, agent: "task" }], results: [] } }, ctxOf());
    return decisions()[0].id;
  }

  test("a failed job stamps a retry name, delivers the line, and the retry runs one tier up", async () => {
    const id = await dispatched();
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "failed", agentId: "Fix", durationMs: 700 }]), ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "route", signals: { exit_code: 1, aborted: false, duration_ms: 700 } }]);
    expect(sent).toEqual([
      {
        message: { customType: "paddock-route", content: "task Fix failed (exit 1); retry it as name Fix~2 to run it one tier up.", display: false },
        options: { deliverAs: "aside" },
      },
    ]);
    handlers.tool_call({ toolName: "task", toolCallId: "a2", input: flat({ name: "Fix~2" }) });
    const r = await handlers.before_subagent_spawn(spawn("a2", 0, { spawnKey: "Fix~2" }), ctxOf());
    expect(r.model).toBe("gw/neon");
    expect(outcomes().at(-1)).toEqual({ v: 1, decision: id, kind: "route", signals: { rejected_by: decisions()[1].id } });
  });

  test("a cancelled job reads as aborted", async () => {
    await dispatched();
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "cancelled", agentId: "Fix" }]), ctxOf());
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 1, aborted: true });
    expect(sent[0].message.content).toContain("failed (aborted)");
  });

  test("a completed job records success and sends nothing; other jobs and messages are ignored", async () => {
    await dispatched();
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "completed", agentId: "Fix", durationMs: 5 }]), ctxOf());
    handlers.message_end(asyncResult([{ jobId: "b", type: "bash", status: "failed", agentId: "Fix" }]), ctxOf());
    handlers.message_end({ message: { role: "assistant", content: [] } }, ctxOf());
    expect(outcomes().map(o => o.signals)).toEqual([{ exit_code: 0, aborted: false, duration_ms: 5 }]);
    expect(sent).toEqual([]);
  });

  test("a rejected retry is not recorded when the first attempt succeeded", async () => {
    await dispatched();
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "completed", agentId: "Fix" }]), ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "a3", input: flat({ name: "Fix~2" }) });
    await handlers.before_subagent_spawn(spawn("a3", 0, { spawnKey: "Fix~2" }), ctxOf());
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([]);
  });

  test("an async reviewer's verdict reaches the decision its assignment names", async () => {
    const id = await dispatched();
    handlers.tool_call({ toolName: "task", toolCallId: "a4", input: flat({ name: "Rev", agent: "reviewer", task: `check decision ${id}` }) });
    handlers.tool_result({ toolName: "task", toolCallId: "a4", details: { progress: [{ id: "Rev", index: 0, agent: "reviewer", assignment: `check decision ${id}` }], results: [] } }, ctxOf());
    handlers.message_end(asyncResult([{ jobId: "Rev", type: "task", status: "completed", agentId: "Rev" }], "<system-notice>\n<task-result>\nPASS\nall good\n</task-result>"), ctxOf());
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([{ v: 1, decision: id, kind: "route", signals: { reviewer: "PASS" } }]);
  });
});

describe("reviewer verdicts", () => {
  async function routed(call: string, name: string) {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name }) });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: name }), ctxOf());
    return decisions().at(-1).id;
  }
  const reviewed = (agent: string, output: string, task: string) =>
    handlers.tool_result({ toolName: "task", toolCallId: `rv${n++}`, details: { results: [{ id: "R", index: 0, agent, exitCode: 0, task, output }] } }, ctxOf());
  const verdicts = () => outcomes().filter(o => o.signals.reviewer).map(o => [o.decision, o.signals.reviewer]);

  test("the decision id in the assignment wins, then the child's name, then the latest edited child", async () => {
    const a = await routed("v1", "Alpha");
    const b = await routed("v2", "Beta");
    reviewed("reviewer", "CHANGES_NEEDED\nbug", `review ${a}`);
    reviewed("verifier", "PASS", "verify what Alpha did");
    reviewed("security-reviewer", "Notes\nVerdict: CHANGES_NEEDED", "audit Beta");
    expect(verdicts()).toEqual([[a, "CHANGES_NEEDED"], [a, "PASS"], [b, "CHANGES_NEEDED"]]);
  });

  test("with no match and no edited child, nothing is recorded; names match whole words only", async () => {
    await routed("v3", "Fix");
    reviewed("reviewer", "PASS", "review the prefix handling");
    expect(verdicts()).toEqual([]);
  });

  test("replies without a verdict, and agents that are not reviewers, record nothing", async () => {
    const a = await routed("v4", "Alpha");
    reviewed("reviewer", "Looks fine to me, PASS from my side", `review ${a}`);
    reviewed("task", "PASS", `review ${a}`);
    expect(verdicts()).toEqual([]);
  });

  test("a tests-passed verdict line mid-reply counts as Verdict:", async () => {
    const a = await routed("v5", "Alpha");
    reviewed("reviewer", "Summary\n\n**Verdict: PASS**\n", `review ${a}`);
    expect(verdicts()).toEqual([[a, "PASS"]]);
  });
});

describe("wait results", () => {
  const waitJob = (id: string, status: string, agent: string, output: string, extra: any = {}) => ({
    op: "wait",
    meta: { source: { type: "report", value: "background jobs snapshot" } },
    jobs: [
      {
        id,
        type: "task",
        status,
        label: id,
        durationMs: 9509,
        settledAtMs: 1796860366401,
        resolvedModel: "agentgateway/amazon-ergo-1.0:high",
        resolvedModelIdentity: "agentgateway/amazon-ergo-1.0",
        resolvedThinkingLevel: "high",
        widget: { title: id, blocks: [], state: "fallback", updatedAt: 1796860356892 },
        resultText: `<task-result id="${id}" agent="${agent}" status="${status}" model="agentgateway/amazon-ergo-1.0:high" duration="9.5s">\n<output>\n${output}\n</output>\n</task-result>\n\n${id} is now idle`,
        agentUrlId: id,
        ...extra,
      },
    ],
  });
  const wait = (details: any) => ({ toolName: "wait", toolCallId: `w${n++}`, input: {}, content: [{ type: "text", text: "## Completed (1)" }], details });

  async function dispatched(call: string, name: string, task = "do the thing") {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name, task }) });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: name }), ctxOf());
    handlers.tool_result({ toolName: "task", toolCallId: call, details: { progress: [{ id: name.replace(/[^\w-]/g, ""), index: 0, agent: "task" }], results: [] } }, ctxOf());
    return decisions().at(-1).id;
  }

  test("a failed job in a wait result gets an outcome and an additionalContext retry line, once", async () => {
    const id = await dispatched("w1", "Flaky");
    const event = wait(waitJob("Flaky", "failed", "task", "forced failure"));
    expect(handlers.tool_result(event, ctxOf())).toEqual({
      additionalContext: "task Flaky failed (exit 1); retry it as name Flaky~2 to run it one tier up.",
    });
    expect(outcomes()).toEqual([
      { v: 1, decision: id, kind: "route", signals: { exit_code: 1, aborted: false, duration_ms: 9509, model: "agentgateway/amazon-ergo-1.0:high" } },
    ]);
    expect(handlers.tool_result(wait(waitJob("Flaky", "failed", "task", "forced failure")), ctxOf())).toBeUndefined();
    handlers.message_end({ message: { role: "custom", customType: "async-result", content: "x", details: { jobs: [{ jobId: "Flaky", type: "task", status: "failed", agentId: "Flaky" }] } } }, ctxOf());
    expect(outcomes()).toHaveLength(1);
    expect(sent).toEqual([]);
  });

  test("a task result tag that says aborted reads as aborted though the job completed", async () => {
    const id = await dispatched("w2", "Flaky");
    const r = handlers.tool_result(wait(waitJob("Flaky", "completed", "task", "stopped", { resultText: '<task-result id="Flaky" agent="task" status="aborted">\n<output>\nstopped\n</output>\n</task-result>' })), ctxOf());
    expect(r.additionalContext).toContain("failed (aborted)");
    expect(outcomes()[0]).toMatchObject({ decision: id, signals: { exit_code: 1, aborted: true } });
  });

  test("a completed job records success; running jobs and other tools are ignored", async () => {
    const id = await dispatched("w3", "Flaky");
    expect(handlers.tool_result(wait(waitJob("Flaky", "running", "task", "")), ctxOf())).toBeUndefined();
    expect(handlers.tool_result({ toolName: "read", toolCallId: "x", details: undefined }, ctxOf())).toBeUndefined();
    expect(outcomes()).toEqual([]);
    expect(handlers.tool_result(wait(waitJob("Flaky", "completed", "task", "done")), ctxOf())).toBeUndefined();
    expect(outcomes()).toEqual([
      { v: 1, decision: id, kind: "route", signals: { exit_code: 0, aborted: false, duration_ms: 9509, model: "agentgateway/amazon-ergo-1.0:high" } },
    ]);
  });

  test("the reviewer's verdict in a wait result lands on the retried child it names", async () => {
    const first = await dispatched("w4", "Flaky");
    handlers.tool_result(wait(waitJob("Flaky", "failed", "task", "forced failure")), ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "w5", input: flat({ name: "Flaky~2", task: "create flaky.txt" }) });
    await handlers.before_subagent_spawn(spawn("w5", 0, { spawnKey: "Flaky~2" }), ctxOf());
    const retry = decisions().at(-1).id;
    expect(decisions().at(-1).links.retry_of).toBe(first);

    const child = ctxOf("sub", "Flaky2", userPrompt("create flaky.txt"));
    mount().tool_result({ toolName: "edit", input: {}, isError: false }, child);

    handlers.tool_call({ toolName: "task", toolCallId: "w6", input: flat({ name: "ReviewFlaky", agent: "reviewer", task: "Review Flaky~2: it should create flaky.txt." }) });
    const review = waitJob("ReviewFlaky", "completed", "reviewer", "CHANGES_NEEDED\nflaky.txt:1 contains only “ok” and provides no evidence that retry worked.", { resolvedModel: "agentgateway/gpt-6.1-sol:medium" });
    expect(handlers.tool_result(wait(review), ctxOf())).toBeUndefined();
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([{ v: 1, decision: retry, kind: "route", signals: { reviewer: "CHANGES_NEEDED" } }]);
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([{ v: 1, decision: first, kind: "route", signals: { rejected_by: retry } }]);
  });

  test("a reviewer naming no routed child falls back to the latest edited child", async () => {
    const id = await dispatched("w7", "Fix");
    mount().tool_result({ toolName: "write", input: {}, isError: false }, ctxOf("sub", "Fix", userPrompt("do the thing")));
    handlers.tool_call({ toolName: "task", toolCallId: "w8", input: flat({ name: "Rev", agent: "verifier", task: "check the latest change" }) });
    handlers.tool_result(wait(waitJob("Rev", "completed", "verifier", "Summary\nVerdict: PASS")), ctxOf());
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([{ v: 1, decision: id, kind: "route", signals: { reviewer: "PASS" } }]);
  });
});

describe("live-session regressions", () => {
  const slow = (ms: number) => async (_m: any, context: any, options: any) => {
    completions.push(context);
    await new Promise((resolve, reject) => {
      const timer = setTimeout(resolve, ms);
      options.signal.addEventListener("abort", () => {
        clearTimeout(timer);
        reject(new Error("Request was aborted"));
      });
    });
    return { stopReason: "stop", content: [{ type: "text", text: '{"items":[{"index":0,"tier":"routine","confidence":0.9}]}' }] };
  };
  const failingClassifier = async () => {
    throw new Error("classifier down");
  };
  const asTask = (name: string, extra: any = {}) => ({ agent: "task", name, task: "Create the file flaky.txt containing ok", solutionSpace: "one fix", ...extra });

  async function spawnOne(call: string, name: string, extra: any = {}) {
    handlers.tool_call({ toolName: "task", toolCallId: call, input: { context: "smoke", tasks: [asTask(name, extra)] } });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: name }), ctxOf());
    return decisions().at(-1);
  }
  const bind = (call: string, id: string) =>
    handlers.tool_result({ toolName: "task", toolCallId: call, details: { progress: [{ id, index: 0, agent: "task" }], results: [] } }, ctxOf());

  test("cancelling with write proc://X/kill settles the job from details.proc.jobs", async () => {
    verdict = ok(["routine", 0.9]);
    const first = await spawnOne("s1", "Flaky");
    bind("s1", "Flaky");
    const write = {
      toolName: "write",
      toolCallId: "wk",
      input: { path: "proc://Flaky/kill" },
      content: [{ type: "text", text: "## Cancelled (1)" }],
      details: {
        proc: {
          op: "cancel",
          meta: { source: { type: "report", value: "background jobs snapshot" } },
          jobs: [
            { id: "Flaky", type: "task", status: "cancelled", label: "Flaky", durationMs: 42184, resolvedModel: "agentgateway/amazon-ergo-1.0:high", agentUrlId: "Flaky" },
          ],
          cancelled: [{ id: "Flaky", status: "cancelled" }],
        },
        touchesNoFiles: true,
      },
    };
    expect(handlers.tool_result(write, ctxOf())).toEqual({
      additionalContext: "task Flaky failed (aborted); retry it as name Flaky~2 to run it one tier up.",
    });
    expect(outcomes()).toEqual([
      { v: 1, decision: first.id, kind: "route", signals: { exit_code: 1, aborted: true, duration_ms: 42184, model: "agentgateway/amazon-ergo-1.0:high" } },
    ]);
    expect(handlers.tool_result({ toolName: "wait", toolCallId: "w", details: { op: "wait", jobs: [] } }, ctxOf())).toBeUndefined();
    expect(handlers.tool_result({ ...write, toolCallId: "wk2" }, ctxOf())).toBeUndefined();
    expect(outcomes()).toHaveLength(1);
  });

  test("the classifier has its own budget: it outlives timeout_ms, and a stall says it timed out", async () => {
    await load(fakePaddock(), { timeout_ms: 300, classifier_timeout_ms: 1000 });
    mod.deps.complete = slow(400);
    const ok1 = await spawnOne("t1", "Fast");
    expect(ok1.action.model).toBe("gw/hydrogen");
    expect(ok1.classifier.latency_ms).toBeGreaterThanOrEqual(390);

    await load(fakePaddock(), { classifier_timeout_ms: 80 });
    mod.deps.complete = slow(5000);
    const stalled = await spawnOne("t2", "Stuck");
    expect(stalled.action).toEqual({ model: "", fail_open: true, reason: "classifier timed out after 80 ms" });
  });

  test("a fail-open spawn is tracked: the child's outcome, a reviewer verdict and a retry line attach to it", async () => {
    mod.deps.complete = failingClassifier;
    const open = await spawnOne("o1", "Flaky");
    expect(open.action).toEqual({ model: "", fail_open: true, reason: "classifier down" });
    const child = ctxOf("sub", "Flaky-2", userPrompt("Create the file flaky.txt containing ok"));
    const run = mount();
    run.tool_result({ toolName: "write", input: {}, isError: false }, child);
    run.agent_end({ messages: [{ role: "assistant", stopReason: "stop", model: "gemini-4-neon", provider: "agentgateway", usage: {} }] }, child);
    expect(outcomes().map(o => [o.decision, o.signals.exit_code, o.signals.model])).toEqual([[open.id, 0, "agentgateway/gemini-4-neon"]]);

    handlers.tool_call({ toolName: "task", toolCallId: "o2", input: { context: "task agent Flaky-2 wrote it", tasks: [{ agent: "reviewer", name: "ReviewFlaky", task: "review flaky.txt", solutionSpace: "reply" }] } });
    const reviewed = handlers.tool_result({ toolName: "wait", toolCallId: "ow", details: { op: "wait", jobs: [{ id: "ReviewFlaky", type: "task", status: "completed", agentUrlId: "ReviewFlaky", durationMs: 1, resultText: '<task-result id="ReviewFlaky" agent="reviewer" status="completed">\n<output>\nCHANGES_NEEDED\nonly ok\n</output>\n</task-result>' }] } }, ctxOf());
    expect(reviewed).toBeUndefined();
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([{ v: 1, decision: open.id, kind: "route", signals: { reviewer: "CHANGES_NEEDED" } }]);

    bind("o1", "Flaky-2");
    const line = handlers.tool_result({ toolName: "wait", toolCallId: "ow2", details: { op: "wait", jobs: [{ id: "Flaky-2", type: "task", status: "failed", agentUrlId: "Flaky-2" }] } }, ctxOf());
    expect(line.additionalContext).toBe("task Flaky failed (exit 1); retry it as name Flaky~2 to run it one tier up.");
    verdict = ok(["routine", 0.9]);
    const retry = await spawnOne("o3", "Flaky~2");
    expect(retry.action).toMatchObject({ model: "gw/neon", tier: "standard" });
    expect(retry.links.retry_of).toBe(open.id);
  });

  test("a verdict about Flaky-2 does not land on Flaky: the longest name wins, then the child that edited", async () => {
    verdict = ok(["routine", 0.9]);
    await spawnOne("b1", "Flaky");
    bind("b1", "Flaky");
    const second = await spawnOne("b2", "Flaky");
    bind("b2", "Flaky-2");
    mount().tool_result({ toolName: "edit", input: {}, isError: false }, ctxOf("sub", "Flaky-2", userPrompt("Create the file flaky.txt containing ok")));
    const verdictFor = (call: string, context: string, task: string, expected: string) => {
      handlers.tool_call({ toolName: "task", toolCallId: call, input: { context, tasks: [{ agent: "reviewer", name: `Rev${call}`, task, solutionSpace: "reply" }] } });
      handlers.tool_result({ toolName: "wait", toolCallId: `${call}w`, details: { op: "wait", jobs: [{ id: `Rev${call}`, type: "task", status: "completed", agentUrlId: `Rev${call}`, resultText: '<task-result agent="reviewer" status="completed">\n<output>\nCHANGES_NEEDED\nno\n</output>\n</task-result>' }] } }, ctxOf());
      expect(outcomes().filter(o => o.signals.reviewer).at(-1).decision).toBe(expected);
    };
    verdictFor("b3", "Step 3 task agent Flaky-2 created flaky.txt containing ok", "review flaky.txt", second.id);
    verdictFor("b4", "Flaky was cancelled before it did anything", "review flaky.txt", second.id);
    verdictFor("b5", "Flaky-2 and Flaky both ran", "review", second.id);
  });
});

describe("fixed arms", () => {
  const assistant = (extra: any = {}) => ({
    role: "assistant",
    provider: "gw",
    model: "sol1",
    stopReason: "stop",
    usage: { input: 10, output: 5, cacheWrite: 0, cost: { total: 0.03 } },
    ...extra,
  });
  const reviewerCtx = (id: string, prompt: string) => {
    const ctx = ctxOf("sub", id, userPrompt(prompt));
    ctx.agent.name = "reviewer";
    return ctx;
  };
  async function reviewerSpawn(call: string, name: string, task: string, parent = ctxOf()) {
    handlers.tool_call({ toolName: "task", toolCallId: call, input: batch(item({ agent: "reviewer", name, task })) });
    const r = await handlers.before_subagent_spawn(spawn(call, 0, { agent: "reviewer", spawnKey: name }), parent);
    return { r, decision: decisions().at(-1) };
  }
  const sentAuthors = () => JSON.parse(readFileSync(join(dir, "stdin"), "utf8")).authors;
  async function taskSpawn(call: string, name: string, task: string) {
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name, task }) });
    await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: name }), ctxOf());
    return decisions().at(-1).id;
  }
  const bindRow = (call: string, id: string, agent: string) =>
    handlers.tool_result({ toolName: "task", toolCallId: call, details: { progress: [{ id, index: 0, agent }], results: [] } }, ctxOf());
  const reviewJob = (id: string, output: string, status = "completed") => ({
    toolName: "wait",
    toolCallId: `fw${n++}`,
    details: { op: "wait", jobs: [{ id, type: "task", status, agentUrlId: id, durationMs: 3, resultText: `<task-result id="${id}" agent="reviewer" status="${status}">\n<output>\n${output}\n</output>\n</task-result>` }] },
  });

  test("a reviewer skips the classifier and is placed as a review", async () => {
    const { r, decision } = await reviewerSpawn("x1", "Rev", "review the diff");
    expect(r).toEqual({ model: "gw/sol1", note: "Routed to gw/sol1 by uniform pick (placed)." });
    expect(completions).toEqual([]);
    expect(JSON.parse(readFileSync(join(dir, "stdin"), "utf8"))).toEqual({
      intervention: "route/1",
      seed: "Rev",
      facts: { review: true, security: false, design: false, code: false, mutates: false, confidence: 1 },
      floor: 0.7,
      tiers: ROUTING.tiers,
      reviewers: ["gw/sol1", "gw/sol2"],
      authors: [],
    });
    expect(decision).toMatchObject({
      kind: "route",
      variant: "gw/sol1",
      action: { model: "gw/sol1", tier: "fixed:reviewer", policy: "uniform", stats: {}, basis: "placed" },
      input: { task: "review the diff", agent: "reviewer", name: "Rev" },
      links: { spawn_key: "Rev" },
    });
    expect(decision.classifier).toBeUndefined();
  });

  test("a review names its authors: the matched worker, the parent when it edited the same files, else the whole diff", async () => {
    await taskSpawn("a1", "Fix", "patch the lexer");
    mount().tool_result({ toolName: "edit", input: {}, details: { path: "/repo/lexer.go" }, isError: false }, ctxOf("sub", "Fix", userPrompt("patch the lexer")));
    await reviewerSpawn("a2", "Rev", "review what Fix did");
    expect(sentAuthors()).toEqual(["gw/hydrogen"]);
    await reviewerSpawn("a3", "Rev2", "review the current working-tree diff");
    expect(sentAuthors()).toEqual(["gw/hydrogen"]);
    await reviewerSpawn("a3b", "Rev2b", "audit docs/guide.md and https://github.com/o/r/pull/1");
    expect(sentAuthors()).toEqual([]);
    const main = { ...ctxOf(), model: { provider: "gw", id: "neon" } };
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/lexer.go" }, isError: false }, main);
    await reviewerSpawn("a4", "Rev3", "review lexer.go", main);
    expect(sentAuthors()).toEqual(["gw/hydrogen", "gw/neon"]);
    await reviewerSpawn("a5", "Rev4", "review lexer.go", ctxOf());
    expect(sentAuthors()).toEqual([]);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/parser.go" }, isError: false }, main);
    await reviewerSpawn("a6", "Rev5", "review parser.go", main);
    expect(sentAuthors()).toEqual(["gw/neon"]);
    await reviewerSpawn("a7", "Rev6", "review the uncommitted diff", main);
    expect(sentAuthors()).toEqual(["gw/hydrogen", "gw/neon"]);
  });

  test("explicit models, other agents and eval spawns are left alone; task agents still classify", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "x2", input: batch(item({ agent: "reviewer", model: "x/y" })) });
    expect(await handlers.before_subagent_spawn(spawn("x2", 0, { agent: "reviewer" }), ctxOf())).toBeUndefined();
    handlers.tool_call({ toolName: "task", toolCallId: "x3", input: flat({ agent: "explore" }) });
    expect(await handlers.before_subagent_spawn(spawn("x3", 0, { agent: "explore" }), ctxOf())).toBeUndefined();
    expect(await handlers.before_subagent_spawn(spawn("x3", 0, { agent: "reviewer", invocationKind: "eval" }), ctxOf())).toBeUndefined();
    expect(decisions()).toEqual([]);
    verdict = ok(["routine", 0.9]);
    handlers.tool_call({ toolName: "task", toolCallId: "x4", input: flat() });
    await handlers.before_subagent_spawn(spawn("x4"), ctxOf());
    expect(completions).toHaveLength(1);
    expect(decisions()[0].action.tier).toBe("routine");
  });

  test("a pick failure fails open, records the decision, and the child's outcome still attaches", async () => {
    await load(join(dir, "missing-binary"));
    const { r, decision } = await reviewerSpawn("x5", "Rev", "review the diff");
    expect(r).toBeUndefined();
    expect(decision.action).toEqual({ model: "", fail_open: true, reason: "paddock route pick failed" });
    const child = reviewerCtx("Rev", "review the diff");
    mount().agent_end({ messages: [assistant()] }, child);
    expect(outcomes().map(o => [o.decision, o.signals.exit_code])).toEqual([[decision.id, 0]]);
  });

  test("the reviewer child's own outcome lands on its decision", async () => {
    const { decision } = await reviewerSpawn("x6", "Rev", "review the diff");
    const child = reviewerCtx("Rev-2", "<assignment>review the diff</assignment>");
    const run = mount();
    run.agent_start({}, child);
    run.agent_end({ messages: [assistant(), assistant()] }, child);
    expect(outcomes()).toHaveLength(1);
    expect(outcomes()[0]).toMatchObject({ decision: decision.id, kind: "route" });
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 0, aborted: false, cost_usd: 0.06, tokens: 30, requests: 2, model: "gw/sol1" });
  });

  test("a verdict writes the reviewer outcome on the reviewed decision and on the reviewer's own", async () => {
    const reviewed = await taskSpawn("x7", "Alpha", "write alpha.txt");
    bindRow("x7", "Alpha", "task");
    const { decision } = await reviewerSpawn("x8", "Rev", "Review Alpha's change");
    bindRow("x8", "Rev", "reviewer");
    handlers.tool_result(reviewJob("Rev", "CHANGES_NEEDED\nalpha.txt is empty"), ctxOf());
    expect(outcomes()).toEqual([
      { v: 1, decision: reviewed, kind: "route", signals: { reviewer: "CHANGES_NEEDED" } },
      { v: 1, decision: decision.id, kind: "route", signals: { reviewer: "CHANGES_NEEDED", reviewed } },
      { v: 1, decision: decision.id, kind: "route", signals: { exit_code: 0, aborted: false, duration_ms: 3 } },
    ]);
  });

  test("a verdict with no target still lands on the reviewer's own decision, reviewed empty", async () => {
    const { decision } = await reviewerSpawn("x9", "Rev", "Review something unnamed");
    bindRow("x9", "Rev", "reviewer");
    handlers.tool_result(reviewJob("Rev", "PASS"), ctxOf());
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([
      { v: 1, decision: decision.id, kind: "route", signals: { reviewer: "PASS", reviewed: "" } },
    ]);
  });

  test("the sync task result does the same, and a reviewer never reviews itself", async () => {
    const reviewed = await taskSpawn("y1", "Alpha", "write alpha.txt");
    const { decision } = await reviewerSpawn("y2", "Rev", "Review Alpha and Rev");
    handlers.tool_result({ toolName: "task", toolCallId: "y2", details: { results: [{ id: "Rev", index: 0, agent: "reviewer", exitCode: 0, task: "Review Alpha and Rev", output: "Verdict: PASS" }] } }, ctxOf());
    expect(outcomes().filter(o => o.signals.reviewer)).toEqual([
      { v: 1, decision: reviewed, kind: "route", signals: { reviewer: "PASS" } },
      { v: 1, decision: decision.id, kind: "route", signals: { reviewer: "PASS", reviewed } },
    ]);
  });

  test("a failed reviewer records its failure and gets no retry line", async () => {
    const { decision } = await reviewerSpawn("y3", "Rev", "review");
    bindRow("y3", "Rev", "reviewer");
    expect(handlers.tool_result(reviewJob("Rev", "crashed", "failed"), ctxOf())).toBeUndefined();
    expect(outcomes()).toEqual([{ v: 1, decision: decision.id, kind: "route", signals: { exit_code: 1, aborted: false, duration_ms: 3 } }]);
    handlers.tool_call({ toolName: "task", toolCallId: "y4", input: flat({ agent: "reviewer", name: "Rev~2", task: "review" }) });
    await handlers.before_subagent_spawn(spawn("y4", 0, { agent: "reviewer", spawnKey: "Rev~2" }), ctxOf());
    expect(decisions().at(-1).action.tier).toBe("fixed:reviewer");
    expect(decisions().at(-1).links.retry_of).toBeUndefined();
  });
});

describe("the parent grades a child that returned cleanly", () => {
  const turn = () => handlers.message_end({ message: { role: "assistant", content: [] } }, ctxOf());
  const turns = (k: number) => Array.from({ length: k }, turn);
  const grades = (id: string) => outcomes().filter(o => o.decision === id).slice(1).map(o => o.signals);

  async function returned(childEvents: any[], exitCode = 0) {
    handlers.tool_call({ toolName: "task", toolCallId: "g1", input: flat({ name: "Fix" }) });
    await handlers.before_subagent_spawn(spawn("g1", 0, { spawnKey: "Fix" }), ctxOf());
    const child = ctxOf("sub", "Fix");
    for (const e of childEvents) handlers.tool_result({ isError: false, ...e }, child);
    handlers.tool_result({ toolName: "task", toolCallId: "g1", details: { results: [{ id: "Fix", index: 0, exitCode }] } }, ctxOf());
    return decisions()[0].id;
  }

  const editA = { toolName: "edit", input: {}, details: { path: "/repo/a.go" } };

  test("the parent edits a file the child changed: rework fails, once", async () => {
    const id = await returned([editA]);
    turn();
    handlers.tool_result({ toolName: "edit", input: {}, details: { perFileResults: [{ path: "b.go" }, { path: "a.go" }] }, isError: false }, ctxOf());
    turns(10);
    expect(grades(id)).toEqual([{ rework: "fail", reworked: "/repo/a.go" }]);
  });

  test("the parent moves on: rework passes once the window of 5 turns closes", async () => {
    const id = await returned([editA]);
    turns(5);
    handlers.tool_result({ toolName: "write", input: { path: "b.go" }, details: {}, isError: false }, ctxOf());
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: true }, ctxOf());
    expect(grades(id)).toEqual([]);
    turns(3);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, ctxOf());
    expect(grades(id)).toEqual([{ rework: "pass" }]);
  });

  test("the parent's first check after the child fails it; later checks write nothing", async () => {
    const id = await returned([editA]);
    handlers.tool_result({ toolName: "bash", input: { command: "git diff a.go" }, details: { exitCode: 0 }, isError: false }, ctxOf());
    handlers.tool_result({ toolName: "bash", input: { command: "cd src && go test ./..." }, details: { exitCode: 1 }, isError: false }, ctxOf());
    handlers.tool_result({ toolName: "bash", input: { command: "go test ./..." }, details: { exitCode: 0 }, isError: false }, ctxOf());
    turns(6);
    expect(grades(id)).toEqual([{ tests: { ran: true, passed: false, command: "cd src && go test ./..." } }, { rework: "pass" }]);
  });

  test("a read-only child whose paths the parent searches again fails rediscovery", async () => {
    const id = await returned([
      { toolName: "read", input: { path: "src/x.go:10-20" } },
      { toolName: "grep", input: { pattern: "Verdict", path: "src/cost" } },
    ]);
    handlers.tool_result({ toolName: "read", input: { path: "src/x.go" }, details: {}, isError: false }, ctxOf());
    handlers.tool_result({ toolName: "grep", input: { pattern: "Other" }, details: {}, isError: false }, ctxOf());
    expect(grades(id)).toEqual([]);
    handlers.tool_result({ toolName: "grep", input: { pattern: "Verdict", path: "src/cost;!**/*_test.go" }, details: {}, isError: false }, ctxOf());
    turns(6);
    expect(grades(id)).toEqual([{ rediscovery: "fail", rediscovered: "/repo/src/cost" }]);
  });

  test("a read-only child passes when the parent only reruns its commands", async () => {
    const id = await returned([{ toolName: "bash", input: { command: "git status" }, details: { exitCode: 0 } }]);
    handlers.tool_result({ toolName: "bash", input: { command: "git status" }, details: { exitCode: 0 }, isError: false }, ctxOf());
    turns(6);
    expect(grades(id)).toEqual([{ rediscovery: "pass" }]);
  });

  test("a crashed child opens no window: its exit code alone grades it", async () => {
    const id = await returned([editA], 1);
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, ctxOf());
    turns(6);
    expect(grades(id)).toEqual([]);
  });

  test("a record spawned before a hot reload still gets its outcome, and no window", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "g1", input: flat({ name: "Fix" }) });
    await handlers.before_subagent_spawn(spawn("g1", 0, { spawnKey: "Fix" }), ctxOf());
    const record = shared.records[0];
    for (const key of ["paths", "seen", "window", "graded"]) delete record[key];
    handlers = mount();
    handlers.tool_result({ isError: false, ...editA }, ctxOf("sub", "Fix"));
    handlers.tool_result({ toolName: "task", toolCallId: "g1", details: { results: [{ id: "Fix", index: 0, exitCode: 0 }] } }, ctxOf());
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, ctxOf());
    turns(6);
    expect(outcomes()).toEqual([
      { v: 1, decision: record.decision, kind: "route", signals: { exit_code: 0, aborted: false, cost_usd: 0, tokens: 0, requests: 0, duration_ms: 0, model: "gw/hydrogen" } },
    ]);
    expect(record.edited).toBe(true);
  });
});
