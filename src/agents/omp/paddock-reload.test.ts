import { beforeEach, describe, expect, test } from "bun:test";
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { create as createGuard } from "./paddock-guard.ts";
import { create as createRoute } from "./paddock-route.ts";
import {
  GUARD_HOOKS,
  ROUTE_COMMANDS,
  ROUTE_HOOKS,
  bindCommands,
  bindHooks,
  createGuardState,
  createHotLoader,
  createRouteShared,
  createRouteState,
} from "./paddock-reload.ts";

let dir: string;
let nowMs: number;

beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "paddock-reload-"));
  nowMs = 10_000;
});

function fakePi(entries: { type: string; data: any }[] = [], sent: any[] = []) {
  const handlers: Record<string, (...a: any[]) => any> = {};
  const commands: Record<string, any> = {};
  let onCount = 0;
  let cmdCount = 0;
  const pi = {
    on: (name: string, fn: any) => {
      onCount++;
      handlers[name] = fn;
    },
    registerCommand: (name: string, spec: any) => {
      cmdCount++;
      commands[name] = spec;
    },
    appendEntry: (type: string, data: any) => entries.push({ type, data }),
    sendMessage: (message: any, options: any) => sent.push({ message, options }),
  };
  return { pi, handlers, commands, counts: () => ({ onCount, cmdCount }) };
}

function fakePaddock(model: string) {
  const bin = join(dir, "paddock-bin");
  writeFileSync(
    bin,
    `#!/bin/sh\nIN=$(cat)\ncase "$IN" in *'"tier":"standard"'*) M=gw/big; T=standard;; *'"review":true'*) M=${model}; T=fixed:reviewer;; *) M=${model}; T=routine;; esac\necho "{\\"model\\":\\"$M\\",\\"tier\\":\\"$T\\",\\"policy\\":\\"uniform\\",\\"stats\\":{}}"\n`,
  );
  chmodSync(bin, 0o755);
  return bin;
}

describe("shared hook and command lists", () => {
  test("guard impl hooks match GUARD_HOOKS and deployed loader registers the exact same hooks", async () => {
    const noopPi = { appendEntry: () => {} };
    const inst = createGuard(noopPi, {
      block: { intervention: "guard.block/1", version: "aaaaaaaaaaaa", enabled: true },
      reduce: { intervention: "guard.reduce/1", version: "bbbbbbbbbbbb", enabled: true },
      brief: { intervention: "guard.brief/1", version: "cccccccccccc", agents: ["sonic"] },
    });
    expect(Object.keys(inst.hooks).sort()).toEqual([...GUARD_HOOKS].sort());

    const agentDir = join(dir, "agent-guard");
    mkdirSync(join(agentDir, "extensions"), { recursive: true });
    mkdirSync(join(agentDir, "paddock"), { recursive: true });
    copyFileSync(join(import.meta.dir, "paddock-reload.ts"), join(agentDir, "paddock", "paddock-reload.ts"));
    copyFileSync(join(import.meta.dir, "paddock-guard.ts"), join(agentDir, "paddock", "guard.impl.ts"));
    copyFileSync(join(import.meta.dir, "paddock-guard-loader.ts"), join(agentDir, "extensions", "paddock-guard.ts"));
    writeFileSync(
      join(agentDir, "paddock", "guard.json"),
      JSON.stringify({
        block: { intervention: "guard.block/1", version: "111111111111", enabled: true },
        reduce: { intervention: "guard.reduce/1", version: "222222222222", enabled: true },
        brief: { intervention: "guard.brief/1", version: "333333333333", agents: ["sonic"] },
      }),
    );

    const loader = (await import(join(agentDir, "extensions", "paddock-guard.ts"))).default;
    const entries: any[] = [];
    const mounted = fakePi(entries);
    loader(mounted.pi);
    expect(Object.keys(mounted.handlers).sort()).toEqual([...GUARD_HOOKS].sort());
    expect(mounted.counts()).toEqual({ onCount: GUARD_HOOKS.length, cmdCount: 0 });

    const cwd = join(dir, "work");
    mkdirSync(cwd, { recursive: true });
    writeFileSync(join(cwd, "a.txt"), "hi\n");
    const r = await mounted.handlers.tool_call(
      { toolName: "bash", toolCallId: "c1", input: { command: "cat a.txt" } },
      { cwd, agent: { kind: "main", id: "M", name: "main" }, sessionManager: {} },
    );
    expect(r).toEqual({ block: true, reason: "Use the read tool, not bash: read a.txt" });
    expect(entries[0].data.version).toBe("111111111111");
  });

  test("route impl hooks and commands match ROUTE_HOOKS/ROUTE_COMMANDS and deployed loader registers them", async () => {
    const noopPi = { appendEntry: () => {}, sendMessage: () => {} };
    const inst = createRoute(noopPi, {
      paddock: "/bin/paddock",
      intervention: "route/1",
      version: "eeeeeeeeeeee",
      agents: ["task"],
      classifier: "@router",
      floor: 0.7,
      timeout_ms: 2000,
      order: ["routine", "standard"],
      tiers: { routine: ["gw/small"], standard: ["gw/big"] },
    });
    expect(Object.keys(inst.hooks).sort()).toEqual([...ROUTE_HOOKS].sort());
    expect(Object.keys(inst.commands).sort()).toEqual(Object.keys(ROUTE_COMMANDS).sort());

    const agentDir = join(dir, "agent-route");
    mkdirSync(join(agentDir, "extensions"), { recursive: true });
    mkdirSync(join(agentDir, "paddock"), { recursive: true });
    copyFileSync(join(import.meta.dir, "paddock-reload.ts"), join(agentDir, "paddock", "paddock-reload.ts"));
    copyFileSync(join(import.meta.dir, "paddock-route.ts"), join(agentDir, "paddock", "route.impl.ts"));
    copyFileSync(join(import.meta.dir, "paddock-route-loader.ts"), join(agentDir, "extensions", "paddock-route.ts"));
    writeFileSync(
      join(agentDir, "paddock", "route.json"),
      JSON.stringify({
        paddock: fakePaddock("gw/small"),
        intervention: "route/1",
        version: "444444444444",
        agents: ["task"],
        classifier: "@router",
        floor: 0.7,
        timeout_ms: 2000,
        order: ["routine", "standard"],
        tiers: { routine: ["gw/small"], standard: ["gw/big"] },
        fixed: { reviewer: ["gw/small"] },
      }),
    );

    const loader = (await import(join(agentDir, "extensions", "paddock-route.ts"))).default;
    const entries: any[] = [];
    const mounted = fakePi(entries);
    loader(mounted.pi);
    expect(Object.keys(mounted.handlers).sort()).toEqual([...ROUTE_HOOKS].sort());
    expect(Object.keys(mounted.commands).sort()).toEqual(Object.keys(ROUTE_COMMANDS).sort());
    expect(mounted.counts()).toEqual({ onCount: ROUTE_HOOKS.length, cmdCount: Object.keys(ROUTE_COMMANDS).length });

    await mounted.handlers.tool_call({
      toolName: "task",
      toolCallId: "t1",
      input: { agent: "reviewer", name: "Rev", task: "check" },
    });
    const res = await mounted.handlers.before_subagent_spawn(
      { type: "before_subagent_spawn", agent: "reviewer", invocationKind: "task", spawnKey: "Rev", parentToolCallId: "t1", itemIndex: 0 },
      { agent: { kind: "main", id: "M", name: "main" }, sessionManager: {} },
    );
    expect(res.model).toBe("gw/small");
    expect(entries[0].data.version).toBe("444444444444");
  });

  test("bindHooks and bindCommands reject undeclared names", () => {
    expect(() => bindHooks(["tool_call"], { tool_call: () => {}, rogue_hook: () => {} })).toThrow("unregistered hook: rogue_hook");
    expect(() => bindCommands({ route: "desc" }, { route: () => {}, rogue: () => {} })).toThrow("unregistered command: rogue");
  });
});

describe("hot reload", () => {
  test("route: picks up changed impl without re-registering hooks and links v1 decision to v2 child outcome", async () => {
    const paddockDir = join(dir, "paddock");
    mkdirSync(paddockDir, { recursive: true });
    copyFileSync(join(import.meta.dir, "paddock-reload.ts"), join(paddockDir, "paddock-reload.ts"));
    const implPath = join(paddockDir, "route.impl.ts");
    const configPath = join(paddockDir, "route.json");
    const routeSrc = readFileSync(join(import.meta.dir, "paddock-route.ts"), "utf8");
    writeFileSync(implPath, routeSrc);

    const bin = fakePaddock("gw/small");
    const baseCfg = {
      paddock: bin,
      intervention: "route/1",
      version: "111111111111",
      agents: ["task"],
      classifier: "@router",
      floor: 0.7,
      timeout_ms: 2000,
      order: ["routine", "standard"],
      tiers: { routine: ["gw/small"], standard: ["gw/big"] },
    };
    writeFileSync(configPath, JSON.stringify(baseCfg));

    const shared = createRouteShared();
    const complete = async () => ({
      stopReason: "stop",
      content: [{ type: "text", text: JSON.stringify({ items: [{ index: 0, confidence: 0.95 }] }) }],
    });

    const loader = createHotLoader({
      name: "paddock-route",
      implPath,
      configPath,
      hooks: ROUTE_HOOKS,
      commands: ROUTE_COMMANDS,
      createState: () => ({ ...createRouteState(shared), deps: { complete } }),
      now: () => nowMs,
    });

    const entries: { type: string; data: any }[] = [];
    const parent = fakePi(entries);
    const child = fakePi(entries);
    loader(parent.pi);
    loader(child.pi);
    const initialParentCounts = parent.counts();
    const initialChildCounts = child.counts();

    const parentCtx = {
      agent: { kind: "main", id: "Main", name: "main" },
      models: { resolve: () => ({ provider: "gw", id: "router" }) },
      modelRegistry: { resolver: () => "key" },
      sessionManager: { getSessionId: () => "s1", getBranch: () => [] },
    };

    // Decision D1 made by impl v1.
    await parent.handlers.tool_call({ toolName: "task", toolCallId: "c1", input: { agent: "task", name: "Worker", task: "fix it" } });
    const r1 = await parent.handlers.before_subagent_spawn(
      { type: "before_subagent_spawn", agent: "task", invocationKind: "task", spawnKey: "Worker", parentToolCallId: "c1", itemIndex: 0 },
      parentCtx,
    );
    expect(r1.model).toBe("gw/small");
    expect(r1.note).toContain("Routed to the routine tier");
    const d1 = entries.find((e) => e.type === "paddock.decision")!.data;
    expect(d1.version).toBe("111111111111");

    // Child starts under impl v1.
    const childCtx = {
      agent: { kind: "sub", id: "Worker-1", name: "task", parentId: "Main" },
      sessionManager: {
        getBranch: () => [{ type: "message", message: { role: "user", content: "fix it" } }],
      },
    };
    await child.handlers.agent_start({}, childCtx);

    // Swap in impl v2 (distinct note string) and config v2 (new version).
    writeFileSync(implPath, routeSrc.replace("Routed ${where}", "HotRoutedV2 ${where}"));
    writeFileSync(configPath, JSON.stringify({ ...baseCfg, version: "222222222222" }));

    // Before 1000ms elapses, throttle skips checking disk.
    nowMs += 500;
    await parent.handlers.tool_call({ toolName: "task", toolCallId: "c_early", input: { agent: "task", name: "Early", task: "early" } });
    const rEarly = await parent.handlers.before_subagent_spawn(
      { type: "before_subagent_spawn", agent: "task", invocationKind: "task", spawnKey: "Early", parentToolCallId: "c_early", itemIndex: 0 },
      parentCtx,
    );
    expect(rEarly.note).toContain("Routed to the routine tier");
    expect(entries.filter((e) => e.type === "paddock.decision").at(-1)!.data.version).toBe("111111111111");

    // Once 1000ms elapses, reload picks up impl v2 + config v2 without re-registering hooks.
    nowMs += 600;
    await child.handlers.agent_end(
      { messages: [{ role: "assistant", provider: "gw", model: "small", stopReason: "stop", usage: { input: 10, output: 5, cacheWrite: 0, cost: { total: 0.01 } } }] },
      childCtx,
    );

    const childOutcomes = entries.filter((e) => e.type === "paddock.outcome");
    expect(childOutcomes).toHaveLength(1);
    expect(childOutcomes[0].data.decision).toBe(d1.id);
    expect(childOutcomes[0].data.signals.model).toBe("gw/small");

    // Parent's next spawn runs on impl v2 with version 222222222222.
    await parent.handlers.tool_call({ toolName: "task", toolCallId: "c2", input: { agent: "task", name: "Worker2", task: "fix two" } });
    const r2 = await parent.handlers.before_subagent_spawn(
      { type: "before_subagent_spawn", agent: "task", invocationKind: "task", spawnKey: "Worker2", parentToolCallId: "c2", itemIndex: 0 },
      parentCtx,
    );
    expect(r2.note).toContain("HotRoutedV2 to the routine tier");
    const d2 = entries.filter((e) => e.type === "paddock.decision").at(-1)!.data;
    expect(d2.version).toBe("222222222222");

    // Parent records a failed async job under v2 -> sets retry counter & settled dedupe.
    await parent.handlers.tool_result(
      { toolName: "task", toolCallId: "c2", details: { progress: [{ id: "Worker2", index: 0, agent: "task" }], results: [] } },
      parentCtx,
    );
    const failJob = {
      toolName: "wait",
      toolCallId: "w1",
      details: { jobs: [{ type: "task", agentId: "Worker2", status: "failed", exitCode: 1, durationMs: 5, resultText: "boom" }] },
    };
    const retryPrompt = await parent.handlers.tool_result(failJob, parentCtx);
    expect(retryPrompt.additionalContext).toContain("Worker2~2");

    // Reload to impl v3: dedupe (`shared.settled`) prevents duplicate outcome, and `retries` escalates Worker2~2!
    writeFileSync(implPath, routeSrc.replace("Routed ${where}", "HotRoutedV3 ${where}"));
    writeFileSync(configPath, JSON.stringify({ ...baseCfg, version: "333333333333" }));
    nowMs += 1500;
    const outcomesBefore = entries.filter((e) => e.type === "paddock.outcome").length;
    expect(await parent.handlers.tool_result(failJob, parentCtx)).toBeUndefined();
    expect(entries.filter((e) => e.type === "paddock.outcome")).toHaveLength(outcomesBefore);

    await parent.handlers.tool_call({ toolName: "task", toolCallId: "c3", input: { agent: "task", name: "Worker2~2", task: "fix two" } });
    const r3 = await parent.handlers.before_subagent_spawn(
      { type: "before_subagent_spawn", agent: "task", invocationKind: "task", spawnKey: "Worker2~2", parentToolCallId: "c3", itemIndex: 0 },
      parentCtx,
    );
    expect(r3.note).toContain("HotRoutedV3 to the standard tier");
    const d3 = entries.filter((e) => e.type === "paddock.decision").at(-1)!.data;
    expect(d3.version).toBe("333333333333");
    expect(d3.links.retry_of).toBe(d2.id);

    // Hooks and commands were registered only once on each binding.
    expect(parent.counts()).toEqual(initialParentCounts);
    expect(child.counts()).toEqual(initialChildCounts);
  });

  test("guard: watches and pendingBlocks survive reload and new decisions use new version", async () => {
    const paddockDir = join(dir, "paddock-guard");
    mkdirSync(paddockDir, { recursive: true });
    copyFileSync(join(import.meta.dir, "paddock-reload.ts"), join(paddockDir, "paddock-reload.ts"));
    const implPath = join(paddockDir, "guard.impl.ts");
    const configPath = join(paddockDir, "guard.json");
    const guardSrc = readFileSync(join(import.meta.dir, "paddock-guard.ts"), "utf8");
    writeFileSync(implPath, guardSrc);

    const cfgV1 = {
      block: { intervention: "guard.block/1", version: "aaaaaaaaaaaa", enabled: true },
      reduce: { intervention: "guard.reduce/1", version: "bbbbbbbbbbbb", enabled: true },
      brief: { intervention: "guard.brief/1", version: "cccccccccccc", agents: ["sonic"] },
    };
    writeFileSync(configPath, JSON.stringify(cfgV1));

    const cwd = join(dir, "repo");
    mkdirSync(cwd, { recursive: true });
    writeFileSync(join(cwd, "a.go"), "package a\n");
    writeFileSync(join(cwd, "b.go"), "package b\n");

    const loader = createHotLoader({
      name: "paddock-guard",
      implPath,
      configPath,
      hooks: GUARD_HOOKS,
      createState: createGuardState,
      now: () => nowMs,
    });
    const entries: { type: string; data: any }[] = [];
    const mounted = fakePi(entries);
    loader(mounted.pi);

    const ctx = {
      cwd,
      agent: { kind: "main", id: "Main", name: "main" },
      sessionManager: {
        getSessionId: () => "s1",
        saveArtifact: async () => "7",
        getArtifactPath: async () => join(dir, "7.log"),
      },
    };

    // v1 blocks `cat a.go` (records pendingBlock) and reduces a large go test log (records watch).
    const block1 = await mounted.handlers.tool_call({ toolName: "bash", toolCallId: "b1", input: { command: "cat a.go" } }, ctx);
    expect(block1.block).toBe(true);
    const bigGoLog = `=== RUN TestA\n${"line of verbose test output padding\n".repeat(200)}--- FAIL: TestA (0.01s)\n    a_test.go:12: expected 1 got 2\nFAIL\tpkg/alpha\t0.100s\nFAIL\n`;
    const red = await mounted.handlers.tool_result(
      { toolName: "bash", toolCallId: "r1", input: { command: "go test ./..." }, content: [{ type: "text", text: bigGoLog }], isError: false },
      ctx,
    );
    expect(red.content[0].text).toContain("local://7.log:raw");

    // Advance one turn under v1, then reload v2 impl + config.
    await mounted.handlers.turn_start({}, ctx);
    writeFileSync(implPath, guardSrc.replace("Use the read tool, not bash:", "V2 read tool:"));
    writeFileSync(
      configPath,
      JSON.stringify({ ...cfgV1, block: { ...cfgV1.block, version: "999999999999" } }),
    );
    nowMs += 1500;

    // Under v2, reading local://7.log settles BOTH the v1 pendingBlock and the v1 refetch watch!
    await mounted.handlers.tool_call({ toolName: "read", toolCallId: "b2", input: { path: "local://7.log:raw" } }, ctx);
    const outcomes = entries.filter((e) => e.type === "paddock.outcome").map((e) => e.data);
    const [blockDec, reduceDec] = entries.filter((e) => e.type === "paddock.decision").map((e) => e.data);
    expect(outcomes).toEqual([
      { v: 1, decision: blockDec.id, kind: "guard.block", signals: { next_tool: "read", blocked_then: "local://7.log:raw" } },
      { v: 1, decision: reduceDec.id, kind: "guard.reduce", signals: { refetch: true, turns_after: 1 } },
    ]);

    // And a new block under v2 carries v2's reason and version.
    const block2 = await mounted.handlers.tool_call({ toolName: "bash", toolCallId: "b3", input: { command: "cat b.go" } }, ctx);
    expect(block2).toEqual({ block: true, reason: "V2 read tool: read b.go" });
    expect(entries.filter((e) => e.type === "paddock.decision").at(-1)!.data.version).toBe("999999999999");
  });

  test("broken impl v2 (syntax error or throw at init) keeps v1 running and logs once, then recovers on v3", async () => {
    const implPath = join(dir, "impl.ts");
    const configPath = join(dir, "config.json");
    writeFileSync(
      implPath,
      `export function create(_pi, cfg, state) {
        return { hooks: { tool_call: () => ({ v: "v1", tag: cfg.tag, n: ++state.count }) } };
      }`,
    );
    writeFileSync(configPath, JSON.stringify({ tag: "c1" }));

    const errors: string[] = [];
    const loader = createHotLoader({
      name: "test-ext",
      implPath,
      configPath,
      hooks: ["tool_call"],
      createState: () => ({ count: 0 }),
      now: () => nowMs,
      logError: (m) => errors.push(m),
    });
    const mounted = fakePi();
    loader(mounted.pi);

    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v1", tag: "c1", n: 1 });
    expect(errors).toEqual([]);

    // Broken syntax in v2 -> keeps v1 running, logs once across multiple intervals.
    writeFileSync(implPath, "export function create( { this is invalid syntax");
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v1", tag: "c1", n: 2 });
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v1", tag: "c1", n: 3 });
    expect(errors).toHaveLength(1);
    expect(errors[0]).toContain("test-ext: reload failed, keeping previous impl");

    // Valid syntax but throws at init -> keeps v1 running, logs once.
    writeFileSync(implPath, `export function create() { throw new Error("boom at init"); }`);
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v1", tag: "c1", n: 4 });
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v1", tag: "c1", n: 5 });
    expect(errors).toHaveLength(2);
    expect(errors[1]).toContain("boom at init");

    // Valid v3 recovers and preserves loader-owned state.count!
    writeFileSync(
      implPath,
      `export function create(_pi, cfg, state) {
        return { hooks: { tool_call: () => ({ v: "v3", tag: cfg.tag, n: ++state.count }) } };
      }`,
    );
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ v: "v3", tag: "c1", n: 6 });
    expect(errors).toHaveLength(2);
  });

  test("config change alone re-reads config without re-importing impl", async () => {
    const implPath = join(dir, "impl.ts");
    const configPath = join(dir, "config.json");
    const markerPath = join(dir, "imports.log");
    writeFileSync(
      implPath,
      `import { appendFileSync } from "node:fs";
      appendFileSync(${JSON.stringify(markerPath)}, "1\\n");
      export function create(_pi, cfg, state) {
        return { hooks: { tool_call: () => ({ version: cfg.version, seen: ++state.seen }) } };
      }`,
    );
    writeFileSync(configPath, JSON.stringify({ version: "aaaa" }));

    const loader = createHotLoader({
      name: "cfg-only",
      implPath,
      configPath,
      hooks: ["tool_call"],
      createState: () => ({ seen: 0 }),
      now: () => nowMs,
    });
    const mounted = fakePi();
    loader(mounted.pi);

    expect(await mounted.handlers.tool_call({}, {})).toEqual({ version: "aaaa", seen: 1 });
    expect(readFileSync(markerPath, "utf8").trim().split("\n")).toHaveLength(1);

    // Update ONLY config.json.
    writeFileSync(configPath, JSON.stringify({ version: "bbbb" }));
    nowMs += 1500;
    expect(await mounted.handlers.tool_call({}, {})).toEqual({ version: "bbbb", seen: 2 });
    // Module was imported only once!
    expect(readFileSync(markerPath, "utf8").trim().split("\n")).toHaveLength(1);
  });
});
