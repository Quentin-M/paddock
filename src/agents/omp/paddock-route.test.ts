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
  fixed: { reviewer: "gw/sol" },
  prompt: "Answer the facts of each assignment.",
  tiers: {
    routine: "gw/hydrogen",
    standard: "gw/neon",
    demanding: "gw/opus",
  },
};

let dir: string;
const mod = routeMod;
let shared: any;
let activeConfig: any;
let handlers: Record<string, (...a: any[]) => any>;
let entries: { type: string; data: any }[];
let sent: { message: any; options: any }[];
let completions: any[];
let verdict: (items: any[]) => any;
let n = 0;

/** Stands in for `paddock route place`: facts are placed as route.Place does. */
function fakePaddock(model: (tier: string) => string = tier => (tier === "fixed:reviewer" ? ROUTING.fixed.reviewer : ROUTING.tiers[tier])) {
  const bin = join(dir, "paddock");
  const script = [
    "#!/bin/sh",
    `echo "$@" >> "${dir}/argv"`,
    "IN=$(cat)",
    `echo "$IN" > "${dir}/stdin"`,
    'case "$IN" in',
    `*'"review":true'*) TIER=fixed:reviewer;;`,
    `*'"security":true'*|*'"design":true'*) TIER=demanding;;`,
    `*'"code":true'*|*'"mutates":true'*) TIER=standard;;`,
    `*) CONF=$(echo "$IN" | sed -n 's/.*"confidence":\\([0-9.]*\\).*/\\1/p')`,
    '   if awk "BEGIN{exit !($CONF < 0.7)}"; then TIER=standard; else TIER=routine; fi;;',
    "esac",
    "case $TIER in",
    ...["fixed:reviewer", "routine", "standard", "demanding"].map(t => `${t}) M=${model(t)};;`),
    "esac",
    'echo "{\\"model\\":\\"$M\\",\\"tier\\":\\"$TIER\\",\\"basis\\":\\"placed\\"}"',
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
  return instance.hooks;
}

function ctxOf(kind = "main", id = "", branch: any[] = []) {
  return {
    agent: { kind, id, name: kind === "main" ? "main" : "task" },
    cwd: "/repo",
    models: { resolve: (spec: string) => (spec === "@router" ? { provider: "gw", id: "hydrogen" } : undefined) },
    modelRegistry: { resolver: () => "key" },
    sessionManager: { getSessionId: () => "s1", getBranch: () => branch },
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
  sent = [];
  completions = [];
  verdict = ok(["routine", 0.9], ["demanding", 0.9]);
  await load();
});

describe("spawn routing", () => {
  test("flat shape: classifies, picks in the tier, returns model and note, logs the decision", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "c1", input: flat({ name: "Fix" }) });
    const r = await handlers.before_subagent_spawn(spawn("c1"), ctxOf());
    expect(r).toEqual({ model: "gw/hydrogen", note: "Routed to the routine tier (placed)." });
    expect(JSON.parse(readFileSync(join(dir, "stdin"), "utf8"))).toEqual({
      facts: { confidence: 0.9, review: false, security: false, design: false, code: false, mutates: false, critical: false, open: false },
      floor: 0.7,
      tiers: ROUTING.tiers,
      reviewer: "gw/sol",
    });
    expect(readFileSync(join(dir, "argv"), "utf8").trim()).toBe("route place");
    const [d] = decisions();
    expect(d).toMatchObject({
      v: 1,
      kind: "route",
      intervention: "route/1",
      version: "eeeeeeeeeeee",
      variant: "gw/hydrogen",
      agent: { kind: "main", id: "", name: "main" },
      input: { task: "do it", solutionSpace: "any", context: "", name: "Fix", agent: "task" },
      action: { model: "gw/hydrogen", tier: "routine", basis: "placed" },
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

  test("route place fails or names a model that is not the tier's", async () => {
    await load(join(dir, "missing-binary"));
    handlers.tool_call({ toolName: "task", toolCallId: "f6", input: flat() });
    expect(await handlers.before_subagent_spawn(spawn("f6"), ctxOf())).toBeUndefined();
    expect(reason()[0].reason).toBe("paddock route place failed");
    await load(fakePaddock(() => "gw/other"));
    handlers.tool_call({ toolName: "task", toolCallId: "f7", input: flat() });
    expect(await handlers.before_subagent_spawn(spawn("f7"), ctxOf())).toBeUndefined();
    expect(reason().at(-1).reason).toBe("route place returned gw/other, not the model of tier routine");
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

  test("failure reasons: aborted, retry failure, yield abort; success only offers the retry name", async () => {
    await firstAttempt();
    expect(handlers.tool_result(failedResult({ exitCode: 0, aborted: true }), ctxOf()).additionalContext).toContain("failed (aborted)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, retryFailure: { attempt: 3, errorMessage: "429" } }), ctxOf()).additionalContext).toContain("failed (retries gave up)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, extractedToolData: { yield: [{ status: "aborted" }] } }), ctxOf()).additionalContext).toContain("failed (yield aborted)");
    expect(handlers.tool_result(failedResult({ exitCode: 0, extractedToolData: { yield: [{ status: "success" }] } }), ctxOf()).additionalContext).toStartWith("If finished work turns out wrong");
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
    expect(r.note).toBe("Routed to the standard tier (retry of Fix, one tier above routine).");
    expect(completions).toHaveLength(1);
    const retry = decisions()[1];
    expect(retry.links).toMatchObject({ retry_of: id, spawn_key: "Agent9" });
    expect(retry.classifier).toBeUndefined();
    expect(outcomes().at(-1)).toEqual({ v: 1, decision: id, kind: "route", signals: { rejected_by: retry.id } });

    handlers.tool_result({ toolName: "task", toolCallId: "r2", details: { results: [{ id: "Agent9", index: 0, exitCode: 1 }] } }, ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "r3", input: flat({ name: "Fix~3" }) });
    expect((await handlers.before_subagent_spawn(spawn("r3", 0, { spawnKey: "Agent10" }), ctxOf())).model).toBe("gw/opus");
  });

  test("a retry with a new brief is routed again, never to the cheapest tier or the reviewer", async () => {
    for (const [i, [verdicts, model]] of ([
      [["routine", 0.9], "gw/neon"],
      [["standard", 0.9], "gw/neon"],
      [["demanding", 0.9], "gw/opus"],
      [["review", 0.9], "gw/neon"],
    ] as any[]).entries()) {
      load();
      entries.length = 0;
      completions.length = 0;
      const id = await firstAttempt();
      handlers.tool_result({ toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 0 }] } }, ctxOf());
      verdict = ok(verdicts);
      const call = `n${i}`;
      handlers.tool_call({ toolName: "task", toolCallId: call, input: flat({ name: "Fix~2", task: "fix the two findings of the review" }) });
      const r = await handlers.before_subagent_spawn(spawn(call, 0, { spawnKey: "Agent7" }), ctxOf());
      expect([verdicts[0], r.model]).toEqual([verdicts[0], model]);
      expect(completions).toHaveLength(2);
      expect(decisions()[1].links.retry_of).toBe(id);
      expect(outcomes().filter(o => o.signals.rejected_by)).toHaveLength(1);
    }
  });

  test("a retry is a new brief when its task, solution space or shared context changed", async () => {
    const same = { name: "Fix~2" };
    for (const [i, [input, routed]] of ([
      [flat(same), false],
      [flat({ ...same, task: " do it\r\n" }), false],
      [flat({ ...same, task: "do less" }), true],
      [flat({ ...same, solutionSpace: "one fix, given" }), true],
      [batch(item(same)), true],
    ] as any[]).entries()) {
      load();
      entries.length = 0;
      completions.length = 0;
      await firstAttempt();
      handlers.tool_result({ toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 0 }] } }, ctxOf());
      handlers.tool_call({ toolName: "task", toolCallId: `b${i}`, input });
      const r = await handlers.before_subagent_spawn(spawn(`b${i}`, 0, { spawnKey: "Agent8" }), ctxOf());
      expect([i, completions.length - 1, r.model]).toEqual([i, routed ? 1 : 0, "gw/neon"]);
    }
  });

  test("a task the provider failed is retried on its own tier and rejects nothing", async () => {
    await firstAttempt();
    const r = handlers.tool_result(
      { toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 1, retryFailure: { attempt: 3, errorMessage: "TLS certificate verification failed" } }] } },
      ctxOf(),
    );
    expect(r).toEqual({ additionalContext: "task Fix failed (retries gave up); the provider failed, not the work: retry it as name Fix~2 to run it on the same tier." });
    handlers.tool_call({ toolName: "task", toolCallId: "r2", input: flat({ name: "Fix~2" }) });
    const again = await handlers.before_subagent_spawn(spawn("r2", 0, { spawnKey: "Agent9" }), ctxOf());
    expect(again).toEqual({ model: "gw/hydrogen", note: "Routed to the routine tier (retry of Fix, which the provider failed)." });
    expect(completions).toHaveLength(1);
    expect(decisions()[1].links.retry_of).toBe(decisions()[0].id);
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([]);
  });

  test("a name that looks like a retry of a task still running rejects nothing", async () => {
    await firstAttempt();
    handlers.tool_call({ toolName: "task", toolCallId: "r4", input: flat({ name: "Fix~2" }) });
    await handlers.before_subagent_spawn(spawn("r4", 0, { spawnKey: "Agent5" }), ctxOf());
    expect(decisions()[1].links.retry_of).toBeUndefined();
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([]);
  });

  test("a retry of finished work runs one tier up and rejects the first pick", async () => {
    const id = await firstAttempt();
    const done = handlers.tool_result({ toolName: "task", toolCallId: "r1", details: { results: [{ id: "Agent0", index: 0, exitCode: 0 }] } }, ctxOf());
    expect(done).toEqual({
      additionalContext: "If finished work turns out wrong, redo it under this name: Fix~2. The same brief runs one model tier up; a new brief is routed again, never to the cheapest tier.",
    });
    handlers.tool_call({ toolName: "task", toolCallId: "r5", input: flat({ name: "Fix~2" }) });
    const r = await handlers.before_subagent_spawn(spawn("r5", 0, { spawnKey: "Agent6" }), ctxOf());
    expect(r.model).toBe("gw/neon");
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([{ v: 1, decision: id, kind: "route", signals: { rejected_by: decisions()[1].id } }]);
  });

  test("a dispatched task tells the parent its retry name before the child is routed", () => {
    const dispatch = (toolCallId: string, item: any) => {
      handlers.tool_call({ toolName: "task", toolCallId, input: flat(item) });
      return handlers.tool_result({ toolName: "task", toolCallId, details: { progress: [{ id: "X", index: 0 }], results: [] } }, ctxOf());
    };
    expect(dispatch("r6", { name: "Fix" })).toEqual({
      additionalContext: "If finished work turns out wrong, redo it under this name: Fix~2. The same brief runs one model tier up; a new brief is routed again, never to the cheapest tier.",
    });
    expect(dispatch("r7", { name: "Fix~2" }).additionalContext).toContain("under this name: Fix~3.");
    expect(dispatch("r8", { name: "Look", agent: "scout" })).toBeUndefined();
    expect(dispatch("r9", { name: "Pinned", model: "gw/opus" })).toBeUndefined();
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

  test("a job whose last request errored is retried on its own tier", async () => {
    await dispatched();
    const child = ctxOf("sub", "Fix");
    handlers.agent_end({ messages: [{ role: "assistant", stopReason: "error", usage: {} }] }, child);
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "failed", agentId: "Fix" }]), ctxOf());
    expect(sent[0].message.content).toBe("task Fix failed (exit 1); the provider failed, not the work: retry it as name Fix~2 to run it on the same tier.");
    handlers.tool_call({ toolName: "task", toolCallId: "a4", input: flat({ name: "Fix~2" }) });
    expect((await handlers.before_subagent_spawn(spawn("a4", 0, { spawnKey: "Fix~2" }), ctxOf())).model).toBe("gw/hydrogen");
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

  test("a retry of a completed job runs one tier up and rejects the first pick", async () => {
    await dispatched();
    handlers.message_end(asyncResult([{ jobId: "Fix", type: "task", status: "completed", agentId: "Fix" }]), ctxOf());
    handlers.tool_call({ toolName: "task", toolCallId: "a3", input: flat({ name: "Fix~2" }) });
    const r = await handlers.before_subagent_spawn(spawn("a3", 0, { spawnKey: "Fix~2" }), ctxOf());
    expect(r.model).toBe("gw/neon");
    expect(outcomes().filter(o => o.signals.rejected_by)).toEqual([{ v: 1, decision: decisions()[0].id, kind: "route", signals: { rejected_by: decisions()[1].id } }]);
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

    bind("o1", "Flaky-2");
    const line = handlers.tool_result({ toolName: "wait", toolCallId: "ow2", details: { op: "wait", jobs: [{ id: "Flaky-2", type: "task", status: "failed", agentUrlId: "Flaky-2" }] } }, ctxOf());
    expect(line.additionalContext).toBe("task Flaky failed (exit 1); retry it as name Flaky~2 to run it one tier up.");
    verdict = ok(["routine", 0.9]);
    const retry = await spawnOne("o3", "Flaky~2");
    expect(retry.action).toMatchObject({ model: "gw/neon", tier: "standard" });
    expect(retry.links.retry_of).toBe(open.id);
  });
});

describe("fixed models", () => {
  const assistant = (extra: any = {}) => ({
    role: "assistant",
    provider: "gw",
    model: "sol",
    stopReason: "stop",
    usage: { input: 10, output: 5, cacheWrite: 0, cost: { total: 0.03 } },
    ...extra,
  });
  const reviewerCtx = (id: string, prompt: string) => {
    const ctx = ctxOf("sub", id, userPrompt(prompt));
    ctx.agent.name = "reviewer";
    return ctx;
  };
  async function reviewerSpawn(call: string, name: string, task: string, agent = "reviewer") {
    handlers.tool_call({ toolName: "task", toolCallId: call, input: batch(item({ agent, name, task })) });
    const r = await handlers.before_subagent_spawn(spawn(call, 0, { agent, spawnKey: name }), ctxOf());
    return { r, decision: decisions().at(-1) };
  }

  test("reviewers and fixed kinds take the configured model without the classifier or paddock", async () => {
    await load(join(dir, "missing-binary"), { fixed: { reviewer: "gw/sol", sonic: "gw/neon" } });
    for (const [i, agent] of ["reviewer", "verifier", "security-reviewer"].entries()) {
      const { r, decision } = await reviewerSpawn(`x${i}`, `Rev${i}`, "review the diff", agent);
      expect(r).toEqual({ model: "gw/sol", note: "Routed to gw/sol (fixed model for reviewer)." });
      expect(decision.action).toEqual({ model: "gw/sol", tier: "fixed:reviewer", basis: "fixed model for reviewer" });
      expect(decision.classifier).toBeUndefined();
    }
    const { r, decision } = await reviewerSpawn("x3", "Quick", "look", "sonic");
    expect(r.model).toBe("gw/neon");
    expect(decision.action.tier).toBe("fixed:sonic");
    expect(completions).toEqual([]);
  });

  test("explicit models, other agents and eval spawns are left alone", async () => {
    handlers.tool_call({ toolName: "task", toolCallId: "x2", input: batch(item({ agent: "reviewer", model: "x/y" })) });
    expect(await handlers.before_subagent_spawn(spawn("x2", 0, { agent: "reviewer" }), ctxOf())).toBeUndefined();
    handlers.tool_call({ toolName: "task", toolCallId: "x3", input: flat({ agent: "explore" }) });
    expect(await handlers.before_subagent_spawn(spawn("x3", 0, { agent: "explore" }), ctxOf())).toBeUndefined();
    expect(await handlers.before_subagent_spawn(spawn("x3", 0, { agent: "reviewer", invocationKind: "eval" }), ctxOf())).toBeUndefined();
    expect(decisions()).toEqual([]);
  });

  test("the reviewer child's own outcome lands on its decision", async () => {
    const { decision } = await reviewerSpawn("x6", "Rev", "review the diff");
    const child = reviewerCtx("Rev-2", "<assignment>review the diff</assignment>");
    const run = mount();
    run.agent_start({}, child);
    run.agent_end({ messages: [assistant(), assistant()] }, child);
    expect(outcomes()).toHaveLength(1);
    expect(outcomes()[0]).toMatchObject({ decision: decision.id, kind: "route" });
    expect(outcomes()[0].signals).toMatchObject({ exit_code: 0, aborted: false, cost_usd: 0.06, tokens: 30, requests: 2, model: "gw/sol" });
  });

  test("a failed reviewer records its failure and gets no retry line", async () => {
    const { decision } = await reviewerSpawn("y3", "Rev", "review");
    handlers.tool_result({ toolName: "task", toolCallId: "y3", details: { progress: [{ id: "Rev", index: 0, agent: "reviewer" }], results: [] } }, ctxOf());
    const failed = { toolName: "wait", toolCallId: "y3w", details: { op: "wait", jobs: [{ id: "Rev", type: "task", status: "failed", agentUrlId: "Rev", durationMs: 3 }] } };
    expect(handlers.tool_result(failed, ctxOf())).toBeUndefined();
    expect(outcomes()).toEqual([{ v: 1, decision: decision.id, kind: "route", signals: { exit_code: 1, aborted: false, duration_ms: 3 } }]);
    await reviewerSpawn("y4", "Rev~2", "review");
    expect(decisions().at(-1).links.retry_of).toBeUndefined();
  });
});

describe("hot reload", () => {
  test("a record spawned by the previous version of the extension still gets its outcome", async () => {
    const previous = { decision: "ab".repeat(8), tier: "routine", model: "gw/hydrogen", agent: "task", name: "Fix", callId: "g1", index: 0, spawnKey: "Fix", parent: "", task: "do it", agentId: "", edited: false, paths: new Set(), seen: new Set(), window: null, graded: false };
    shared = { records: [previous], tasks: new Map(), named: [], settled: new Set() };
    handlers = mount();
    handlers.tool_result({ toolName: "edit", input: {}, details: { path: "/repo/a.go" }, isError: false }, ctxOf("sub", "Fix"));
    handlers.tool_result({ toolName: "task", toolCallId: "g1", details: { results: [{ id: "Fix", index: 0, exitCode: 0 }] } }, ctxOf());
    expect(outcomes()).toEqual([
      { v: 1, decision: previous.decision, kind: "route", signals: { exit_code: 0, aborted: false, cost_usd: 0, tokens: 0, requests: 0, duration_ms: 0, model: "gw/hydrogen" } },
    ]);
    expect(previous.edited).toBe(true);
  });
});
