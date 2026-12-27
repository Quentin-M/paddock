import { afterEach, beforeEach, describe, expect, setSystemTime, test } from "bun:test";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, utimesSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { create as createGuard } from "./paddock-guard.ts";
import { createGuardState } from "./paddock-reload.ts";

const BASE = {
  block: { intervention: "guard.block/1", version: "aaaaaaaaaaaa", enabled: true },
  reduce: { intervention: "guard.reduce/1", version: "bbbbbbbbbbbb", enabled: true },
  brief: { intervention: "guard.brief/1", version: "dddddddddddd", agents: ["sonic"] },
};

let dir: string;
let cwd: string;
let handlers: Record<string, (...a: any[]) => any>;
let entries: { type: string; data: any }[];
let artifacts: string[];

function load(config: any = BASE) {
  const instance = createGuard(
    { appendEntry: (type: string, data: any) => entries.push({ type, data }) },
    config,
    createGuardState(),
  );
  handlers = instance.hooks;
}

function ctxOf(agent: any = { kind: "main", id: "Main", name: "main", depth: 0 }, extra: any = {}) {
  return {
    cwd,
    agent,
    sessionManager: {
      getSessionId: () => "sess",
      saveArtifact: async (text: string) => String(artifacts.push(text) - 1),
      getArtifactPath: async (id: string) => join(dir, `${id}.log`),
    },
    ...extra,
  };
}

const bashCall = (command: string, id = "c1") => ({ toolName: "bash", toolCallId: id, input: { command } });
const decisions = (kind?: string) => entries.filter((e) => e.type === "paddock.decision" && (!kind || e.data.kind === kind)).map((e) => e.data);
const outcomes = () => entries.filter((e) => e.type === "paddock.outcome").map((e) => e.data);
const text = (s: string) => [{ type: "text", text: s }];
const resultOf = (toolName: string, toolCallId: string, body: string, input: any = {}) => ({
  toolName,
  toolCallId,
  input,
  content: text(body),
  isError: false,
});

beforeEach(async () => {
  dir = mkdtempSync(join(tmpdir(), "guard-ext-"));
  cwd = join(dir, "work");
  mkdirSync(join(cwd, "src"), { recursive: true });
  writeFileSync(join(cwd, "src/a.go"), "package a\n");
  writeFileSync(join(cwd, "b.txt"), "b\n");
  entries = [];
  artifacts = [];
  await load();
});

describe("read enforcement", () => {
  const blocked: [string, string][] = [
    ["cat src/a.go", "read src/a.go"],
    ["cat -n src/a.go", "read src/a.go"],
    ["cat src/a.go b.txt", "read src/a.go, read b.txt"],
    ["sed -n '10,20p' src/a.go", "read src/a.go:10-20"],
    ["sed -n 5p src/a.go", "read src/a.go:5"],
    ["head -n 30 src/a.go", "read src/a.go:1-30"],
    ["head -n30 src/a.go", "read src/a.go:1-30"],
    ["tail -n 15 b.txt", "read b.txt:-15"],
    ["nl src/a.go", "read src/a.go"],
    [`cat ${"\u0027"}src/a.go${"\u0027"}`, "read src/a.go"],
  ];
  for (const [command, replacement] of blocked) {
    test(`blocks ${command}`, async () => {
      const r = await handlers.tool_call(bashCall(command), ctxOf());
      expect(r).toEqual({ block: true, reason: `Use the read tool, not bash: ${replacement}` });
      expect(decisions("guard.block")).toEqual([
        {
          v: 1,
          id: expect.stringMatching(/^[0-9a-f]{16}$/),
          kind: "guard.block",
          intervention: "guard.block/1",
          version: "aaaaaaaaaaaa",
          variant: "block",
          agent: { kind: "main", id: "Main", name: "main" },
          input: { tool: "bash", command },
          action: { blocked: true, reason: `Use the read tool, not bash: ${replacement}`, replacement },
          links: { tool_call_id: "c1" },
        },
      ]);
    });
  }

  const allowed = [
    "git log | sed -n 1,20p",
    "go test ./... | head -n 20",
    "cat <<EOF\nhello\nEOF",
    "cat <<'EOF' > src/a.go\nx\nEOF",
    "cat > src/new.go",
    "cat src/a.go b.txt > c.txt",
    "git show HEAD:src/a.go",
    "git diff src/a.go",
    "cat /proc/cpuinfo",
    "head -n 5 /dev/urandom",
    "cat /etc/hosts",
    "cat ../outside.txt",
    "cat *.nothing",
    "cat src/*.go",
    "cat missing.txt",
    "cat src",
    "cd src && cat a.go",
    "cat src/a.go && echo done",
    "cat $FILE",
    "cat -",
    "cat",
    "sed -n 's/a/b/p' src/a.go",
    "sed -i 's/a/b/' src/a.go",
    "tail -f src/a.go",
    "head -n 5",
    "cat src/a.go | wc -l",
  ];
  for (const command of allowed) {
    test(`allows ${JSON.stringify(command)}`, async () => {
      expect(await handlers.tool_call(bashCall(command), ctxOf())).toBeUndefined();
      expect(decisions()).toEqual([]);
    });
  }

  test("blocks in subagent sessions and names the agent", async () => {
    await handlers.tool_call(bashCall("cat b.txt"), ctxOf({ kind: "sub", id: "0-Sonic", name: "sonic", depth: 1 }));
    expect(decisions("guard.block")[0].agent).toEqual({ kind: "sub", id: "0-Sonic", name: "sonic" });
  });

  test("disabled leaves the command alone", async () => {
    await load({ ...BASE, block: { intervention: "guard.block/1", version: "aaaaaaaaaaaa", enabled: false } });
    expect(await handlers.tool_call(bashCall("cat b.txt"), ctxOf())).toBeUndefined();
  });

  test("the next tool call is logged as the outcome", async () => {
    await handlers.tool_call(bashCall("cat b.txt", "c1"), ctxOf());
    const id = decisions("guard.block")[0].id;
    await handlers.tool_call({ toolName: "read", toolCallId: "c2", input: { path: "b.txt" } }, ctxOf());
    await handlers.tool_call({ toolName: "read", toolCallId: "c3", input: { path: "src/a.go" } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "guard.block", signals: { next_tool: "read", blocked_then: "b.txt" } }]);
  });

  test("a bash retry after a block shows as a false positive candidate", async () => {
    await handlers.tool_call(bashCall("cat b.txt", "c1"), ctxOf());
    await handlers.tool_call(bashCall("cat b.txt | cat", "c2"), ctxOf());
    expect(outcomes()[0].signals).toEqual({ next_tool: "bash", blocked_then: "cat b.txt | cat" });
  });
});

const GO_PASS = Array.from({ length: 120 }, (_, i) => `ok  \tgithub.com/acme/app/pkg${i}\t0.${i % 10}12s`).join("\n");
const GO_FAIL = [
  "=== RUN   TestAdd",
  "--- PASS: TestAdd (0.00s)",
  "=== RUN   TestTotal",
  "    total_test.go:42: got 3, want 4",
  "--- FAIL: TestTotal (0.01s)",
  "=== RUN   TestParse",
  "    parse_test.go:17: unexpected token \"}\"",
  "    --- FAIL: TestParse/nested (0.00s)",
  "        parse_test.go:25: nested depth 3 != 2",
  "--- FAIL: TestParse (0.00s)",
  "FAIL",
  "FAIL\tgithub.com/acme/app/calc\t0.321s",
  "FAIL",
].join("\n");

const PYTEST = [
  "============================= test session starts ==============================",
  "platform linux -- Python 3.12.1, pytest-8.1.1",
  "collected 400 items",
  "",
  "tests/test_a.py " + ".".repeat(60) + " [ 15%]",
  "tests/test_b.py " + ".".repeat(60) + " [ 30%]",
  "tests/test_c.py ....F..E" + ".".repeat(60) + " [ 50%]",
  ...Array.from({ length: 80 }, (_, i) => `tests/test_x${i}.py::test_ok PASSED   [ ${i}%]`),
  "=================================== FAILURES ===================================",
  "_______________________________ test_total ____________________________________",
  "",
  "    def test_total():",
  ">       assert total([1, 2]) == 4",
  "E       assert 3 == 4",
  "E        +  where 3 = total([1, 2])",
  "",
  "tests/test_c.py:12: AssertionError",
  "_______________________________ test_parse ____________________________________",
  ">       parse('}')",
  "E       ValueError: unexpected token",
  "tests/test_c.py:30: ValueError",
  "=========================== short test summary info ============================",
  "FAILED tests/test_c.py::test_total - assert 3 == 4",
  "FAILED tests/test_c.py::test_parse - ValueError: unexpected token",
  "========================= 2 failed, 398 passed in 3.21s ========================",
].join("\n");

const JEST = [
  ...Array.from({ length: 120 }, (_, i) => `PASS src/mod${i}.test.ts (0.${i % 9}s)`),
  "FAIL src/total.test.ts",
  "  ● total › adds items",
  "",
  "    expect(received).toBe(expected) // Object.is equality",
  "",
  "    Expected: 4",
  "    Received: 3",
  "",
  "      10 |   it('adds items', () => {",
  "    >  11 |     expect(total([1, 2])).toBe(4);",
  "         |                            ^",
  "      at Object.<anonymous> (src/total.test.ts:11:28)",
  "",
  "  ● parse › rejects braces",
  "",
  "    TypeError: Cannot read properties of undefined (reading 'x')",
  "      at parse (src/parse.ts:9:3)",
  "",
  "Test Suites: 1 failed, 120 passed, 121 total",
  "Tests:       2 failed, 400 passed, 402 total",
  "Time:        4.2 s",
].join("\n");

describe("test output reducer", () => {
  const reduce = async (command: string, body: string) => handlers.tool_result(resultOf("bash", "r1", body, { command }), ctxOf());

  test("go test keeps every failure and the summary, drops passing packages", async () => {
    const out = GO_PASS + "\n" + GO_FAIL;
    const r = await reduce("go test ./...", out);
    const kept = r.content[0].text;
    for (const line of [
      "--- FAIL: TestTotal (0.01s)",
      "    total_test.go:42: got 3, want 4",
      "    --- FAIL: TestParse/nested (0.00s)",
      "        parse_test.go:25: nested depth 3 != 2",
      "--- FAIL: TestParse (0.00s)",
      "FAIL\tgithub.com/acme/app/calc\t0.321s",
    ])
      expect(kept).toContain(line);
    expect(kept).not.toContain("pkg5");
    expect(kept).not.toContain("--- PASS");
    expect(kept).toContain("Full log: local://0.log:raw]");
    expect(artifacts).toEqual([out]);
    const [d] = decisions("guard.reduce");
    expect(d.intervention).toBe("guard.reduce/1");
    expect(d.version).toBe("bbbbbbbbbbbb");
    expect(d.input).toEqual({ tool: "bash", command: "go test ./...", runner: "go", bytes: Buffer.byteLength(out) });
    expect(d.action).toMatchObject({ bytes_in: Buffer.byteLength(out), log: "local://0.log" });
    expect(d.action.bytes_out).toBeLessThan(d.action.bytes_in / 4);
  });

  test("pytest keeps failure names, E lines and the summary", async () => {
    const r = await reduce("pytest -q", PYTEST);
    const kept = r.content[0].text;
    for (const line of [
      "_______________________________ test_total ____________________________________",
      "E       assert 3 == 4",
      "E        +  where 3 = total([1, 2])",
      "tests/test_c.py:12: AssertionError",
      "E       ValueError: unexpected token",
      "FAILED tests/test_c.py::test_total - assert 3 == 4",
      "FAILED tests/test_c.py::test_parse - ValueError: unexpected token",
      "========================= 2 failed, 398 passed in 3.21s ========================",
    ])
      expect(kept).toContain(line);
    expect(kept).not.toContain("test_x5.py");
    expect(kept).not.toContain("platform linux");
  });

  test("jest keeps failing names, expected/received lines and totals", async () => {
    const r = await reduce("npx jest", JEST);
    const kept = r.content[0].text;
    for (const line of [
      "  ● total › adds items",
      "    Expected: 4",
      "    Received: 3",
      "  ● parse › rejects braces",
      "    TypeError: Cannot read properties of undefined (reading 'x')",
      "Test Suites: 1 failed, 120 passed, 121 total",
      "Tests:       2 failed, 400 passed, 402 total",
    ])
      expect(kept).toContain(line);
    expect(kept).not.toContain("PASS src/mod7");
  });

  test("detects the runner from output shape when the command hides it", async () => {
    const r = await reduce("make check", PYTEST);
    expect(r.content[0].text).toContain("E       assert 3 == 4");
  });

  test("cargo test keeps panics and the result line", async () => {
    const body = [
      ...Array.from({ length: 200 }, (_, i) => `test tests::case_${i} ... ok`),
      "test tests::total ... FAILED",
      "",
      "failures:",
      "",
      "---- tests::total stdout ----",
      "thread 'tests::total' panicked at src/lib.rs:12:9:",
      "assertion `left == right` failed",
      "  left: 3",
      " right: 4",
      "",
      "failures:",
      "    tests::total",
      "",
      "test result: FAILED. 200 passed; 1 failed; 0 ignored",
    ].join("\n");
    const kept = (await reduce("cargo test", body)).content[0].text;
    for (const line of ["test tests::total ... FAILED", "thread 'tests::total' panicked at src/lib.rs:12:9:", "  left: 3", " right: 4", "    tests::total", "test result: FAILED. 200 passed; 1 failed; 0 ignored"])
      expect(kept).toContain(line);
    expect(kept).not.toContain("case_7 ... ok");
  });

  describe("only runner invocations reduce", () => {
    const diff = [
      "diff --git a/mordor-distro/build.gradle b/mordor-distro/build.gradle",
      "--- a/mordor-distro/build.gradle",
      "+++ b/mordor-distro/build.gradle",
      ...Array.from({ length: 300 }, (_, i) => `+    implementation 'org.example:lib${i}:1.${i}.0'`),
      "BUILD SUCCESSFUL in 3s",
    ].join("\n");
    const grepOut = Array.from({ length: 250 }, (_, i) => `abtest/Case${i}.java:${i + 1}:  async-profiler.sample(${i});`).join("\n");
    const show = ["package abtest;", "", ...Array.from({ length: 200 }, (_, i) => `// test result: line ${i} of distro`), ""].join("\n");
    const untouched: [string, string][] = [
      ['git diff -U2 "$b" "$s" -- mordor-distro/build.gradle | rg implementation', diff],
      ["git diff --check \"$b\" \"$s\"; git grep -nE 'async-profiler.*sample'", grepOut],
      ['git show "$s:tijuana/tooling/chronicle-cmdtools/abtest/distro.java"', show],
      ["cat build.gradle", diff],
      ["rg -n FAIL -- test.go", diff],
      ["go test ./... | tee out.log", GO_PASS + "\n" + GO_FAIL],
    ];
    for (const [command, body] of untouched) {
      test(`${command.slice(0, 50)} is not reduced`, async () => {
        expect(Buffer.byteLength(body)).toBeGreaterThan(4096);
        expect(await reduce(command, body)).toBeUndefined();
        expect(decisions("guard.reduce")).toEqual([]);
      });
    }

    const GRADLE = [
      ...Array.from({ length: 150 }, (_, i) => `> Task :mod${i}:compileJava UP-TO-DATE`),
      "> Task :x:test FAILED",
      "",
      "com.acme.TotalTest > adds items FAILED",
      "    org.opentest4j.AssertionFailedError: expected: <4> but was: <3>",
      "        at com.acme.TotalTest.adds(TotalTest.java:21)",
      "",
      "FAILURE: Build failed with an exception.",
      "* What went wrong:",
      "Execution failed for task ':x:test'.",
      "BUILD FAILED in 9s",
    ].join("\n");

    test("./gradlew :x:test still reduces and keeps the failure", async () => {
      const r = await reduce("cd app && ./gradlew :x:test --info", GRADLE);
      expect(r.content[0].text).toContain("com.acme.TotalTest > adds items FAILED");
      expect(r.content[0].text).toContain("BUILD FAILED in 9s");
      expect(r.content[0].text).not.toContain("compileJava UP-TO-DATE");
      expect(decisions("guard.reduce")[0]).toMatchObject({ variant: "reduce", input: { runner: "gradle" } });
    });

    test("env prefixes, timeout and redirections keep the runner", async () => {
      const out = GO_PASS + "\n" + GO_FAIL;
      for (const command of ["CGO_ENABLED=0 timeout 300 go test ./... 2>&1", "time go test -run X ./pkg", "gotestsum ./..."]) {
        entries = [];
        expect((await reduce(command, out)).content[0].text).toContain("--- FAIL: TestTotal (0.01s)");
      }
    });

    test("runner output with no recognisable summary passes through and logs a skip", async () => {
      const noise = Array.from({ length: 150 }, (_, i) => `   Downloading artifact-${i}.jar (12 kB)`).join("\n");
      expect(await reduce("./gradlew build", noise)).toBeUndefined();
      expect(decisions("guard.reduce")).toEqual([
        {
          v: 1,
          id: expect.stringMatching(/^[0-9a-f]{16}$/),
          kind: "guard.reduce",
          intervention: "guard.reduce/1",
          version: "bbbbbbbbbbbb",
          variant: "skip",
          agent: { kind: "main", id: "Main", name: "main" },
          input: { tool: "bash", command: "./gradlew build", runner: "gradle", bytes: Buffer.byteLength(noise) },
          action: { reduced: false, reason: "no summary or failure lines recognised", bytes_in: Buffer.byteLength(noise), bytes_out: 0 },
          links: { tool_call_id: "r1" },
        },
      ]);
      expect(artifacts).toEqual([]);
    });

    test("a reduction under 64 bytes of a large output is skipped", async () => {
      const body = "[INFO] BUILD SUCCESS\n" + Array.from({ length: 100 }, () => "y".repeat(60)).join("\n");
      expect(await reduce("mvn test", body)).toBeUndefined();
      expect(decisions("guard.reduce")[0]).toMatchObject({ variant: "skip", action: { reduced: false, reason: "reduction of 20 bytes is too small" } });
    });
  });

  test("short passing output is untouched", async () => {
    expect(await reduce("go test ./...", "ok  \tgithub.com/acme/app\t0.1s")).toBeUndefined();
    expect(decisions()).toEqual([]);
  });

  test("long output from a non-runner command is untouched by the reducer", async () => {
    expect(await reduce("ls -R", "x\n".repeat(3000))).toBeUndefined();
    expect(decisions("guard.reduce")).toEqual([]);
  });

  test("reading the log afterwards is a refetch", async () => {
    await reduce("go test ./...", GO_PASS + "\n" + GO_FAIL);
    const id = decisions("guard.reduce")[0].id;
    await handlers.turn_start({}, ctxOf());
    await handlers.turn_start({}, ctxOf());
    await handlers.tool_call({ toolName: "read", toolCallId: "c9", input: { path: "local://0.log:raw" } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "guard.reduce", signals: { refetch: true, turns_after: 2 } }]);
  });

  test("no refetch after 10 turns settles as refetch false, and a late read is not counted", async () => {
    await reduce("go test ./...", GO_PASS + "\n" + GO_FAIL);
    const id = decisions("guard.reduce")[0].id;
    for (let i = 0; i < 11; i++) await handlers.turn_start({}, ctxOf());
    await handlers.tool_call({ toolName: "read", toolCallId: "r1", input: { path: "local://0.log" } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "guard.reduce", signals: { refetch: false } }]);
  });

  test("the reducer finds failures that omp elided from the middle", async () => {
    const passing = Array.from({ length: 900 }, (_, i) => `ok  \tgithub.com/acme/app/pkg${i}\t0.1s`);
    const full = [...passing, "--- FAIL: TestHidden (0.01s)", "    hidden_test.go:9: got 1, want 2", "FAIL\tgithub.com/acme/app/hidden\t0.2s", ...passing, "FAIL"].join("\n");
    writeFileSync(join(dir, "1.log"), full);
    const capped = [...passing.slice(0, 60), "[Showing lines 1-60 and 1800-1860 of 1860; 1740 middle lines (60KB) elided. Read local://1.log for full output]", ...passing.slice(-60), "FAIL", "[raw output: local://1.log:raw]"].join("\n");
    const r = await handlers.tool_result(resultOf("bash", "c1", capped, { command: "go test ./..." }), ctxOf());
    expect(r.content[0].text).toContain("--- FAIL: TestHidden (0.01s)");
    expect(r.content[0].text).toContain("    hidden_test.go:9: got 1, want 2");
    expect(r.content[0].text).toContain("Full log: local://1.log:raw]");
    expect(decisions("guard.reduce")[0].action.bytes_in).toBe(Buffer.byteLength(full));
  });
});

describe("narrow brief", () => {
  const BRIEF =
    "Run exactly the command(s) below. Return counts, failing test names and their assertion lines. Do not read source, edit files or diagnose.";

  test("flat task for a listed agent gets the template", async () => {
    const input = { agent: "sonic", task: "go test ./...", solutionSpace: "n/a" };
    const r = await handlers.tool_call({ toolName: "task", toolCallId: "t1", input }, ctxOf());
    expect(r).toEqual({ input: { agent: "sonic", task: `${BRIEF}\n\ngo test ./...`, solutionSpace: "n/a" } });
    expect(decisions("guard.brief")).toEqual([
      {
        v: 1,
        id: expect.stringMatching(/^[0-9a-f]{16}$/),
        kind: "guard.brief",
        intervention: "guard.brief/1",
        version: "dddddddddddd",
        variant: "brief",
        agent: { kind: "main", id: "Main", name: "main" },
        input: { tool: "task", agents: ["sonic"], items: 1 },
        action: { template: BRIEF, item_indexes: [0] },
        links: { tool_call_id: "t1" },
      },
    ]);
  });

  test("batch tasks: only listed agents change, the rest stay identical", async () => {
    const input = {
      context: "ctx",
      tasks: [
        { agent: "sonic", task: "bun test", solutionSpace: "s" },
        { agent: "explore", task: "find usages", solutionSpace: "s" },
        { task: "default agent", solutionSpace: "s" },
        { agent: "Sonic", task: "pytest", solutionSpace: "s" },
      ],
    };
    const r = await handlers.tool_call({ toolName: "task", toolCallId: "t1", input }, ctxOf());
    expect(r.input.tasks.map((t: any) => t.task)).toEqual([`${BRIEF}\n\nbun test`, "find usages", "default agent", `${BRIEF}\n\npytest`]);
    expect(r.input.context).toBe("ctx");
    expect(decisions("guard.brief")[0].action.item_indexes).toEqual([0, 3]);
    expect(input.tasks[0].task).toBe("bun test");
  });

  test("unlisted agents and already-briefed tasks produce no revision and no decision", async () => {
    expect(await handlers.tool_call({ toolName: "task", toolCallId: "t1", input: { agent: "explore", task: "x", solutionSpace: "s" } }, ctxOf())).toBeUndefined();
    expect(await handlers.tool_call({ toolName: "task", toolCallId: "t2", input: { agent: "sonic", task: `${BRIEF}\n\nx`, solutionSpace: "s" } }, ctxOf())).toBeUndefined();
    expect(decisions()).toEqual([]);
  });
});

describe("main model decision", () => {
  const decision = {
    v: 1,
    id: "0123456789abcdef",
    kind: "main.model",
    intervention: "main.model/1",
    version: "ffffffffffff",
    variant: "agentgateway/gemini-4-neon",
    agent: { kind: "main", id: "", name: "main" },
    input: { arms: ["a", "b"] },
    action: { model: "agentgateway/gemini-4-neon" },
  };

  test("appended once in the main session, verbatim", async () => {
    process.env.PADDOCK_MAIN_DECISION = JSON.stringify(decision);
    try {
      await handlers.session_start({}, ctxOf());
      await handlers.session_start({}, ctxOf());
      expect(entries).toEqual([{ type: "paddock.decision", data: decision }]);
    } finally {
      delete process.env.PADDOCK_MAIN_DECISION;
    }
  });

  test("subagents and invalid JSON append nothing", async () => {
    process.env.PADDOCK_MAIN_DECISION = JSON.stringify(decision);
    try {
      await handlers.session_start({}, ctxOf({ kind: "sub", id: "0-X", name: "task", depth: 1 }));
      process.env.PADDOCK_MAIN_DECISION = JSON.stringify({ ...decision, kind: "route" });
      await handlers.session_start({}, ctxOf());
      process.env.PADDOCK_MAIN_DECISION = "{nope";
      await handlers.session_start({}, ctxOf());
      expect(entries).toEqual([]);
    } finally {
      delete process.env.PADDOCK_MAIN_DECISION;
    }
  });
});

describe("fail open", () => {
  test("a throwing appendEntry never blocks or breaks the tool, and is logged once", async () => {
    const seen: string[] = [];
    const original = console.error;
    console.error = (m: string) => seen.push(m);
    try {
      handlers = createGuard(
        {
          appendEntry: () => {
            throw new Error("disk full");
          },
        },
        BASE,
        createGuardState(),
      ).hooks;
      expect(await handlers.tool_call(bashCall("cat b.txt"), ctxOf())).toBeUndefined();
      expect(await handlers.tool_call(bashCall("cat b.txt"), ctxOf())).toBeUndefined();
      expect(seen).toHaveLength(1);
      expect(seen[0]).toContain("disk full");
    } finally {
      console.error = original;
    }
  });

  test("a result with an image block is left alone", async () => {
    const event = { ...resultOf("bash", "c1", "x"), content: [{ type: "image", data: "", mimeType: "image/png" }] };
    expect(await handlers.tool_result(event, ctxOf())).toBeUndefined();
  });
});

describe("interactive handoffs and timeouts", () => {
  let sent: { message: any; options: any }[];
  let leaf: any;
  let idle: boolean;

  function loadSending() {
    sent = [];
    const instance = createGuard(
      {
        appendEntry: (type: string, data: any) => entries.push({ type, data }),
        sendMessage: (message: any, options: any) => sent.push({ message, options }),
      },
      BASE,
      createGuardState(),
    );
    handlers = instance.hooks;
  }

  const live = () =>
    ctxOf(undefined, {
      isIdle: () => idle,
      sessionManager: { getSessionId: () => "sess", getLeafEntry: () => leaf },
    });
  const assistant = (body: string, extra: any[] = []) => ({
    message: { role: "assistant", content: [{ type: "text", text: body }, ...extra] },
  });
  const bang = (command: string, exitCode: number | undefined, cancelled = false) => ({
    type: "message",
    message: { role: "bashExecution", command, exitCode, cancelled, timestamp: Date.now() + 1 },
  });
  const settle = () => new Promise((r) => setTimeout(r, 450));
  const timedOut = (command: string, id: string) => ({
    ...resultOf("bash", id, "partial output", { command }),
    details: { timedOut: true },
  });

  beforeEach(() => {
    loadSending();
    leaf = undefined;
    idle = true;
  });

  test("a `!` handoff sends the agent back to run it with pty, once per Q message", async () => {
    await handlers.message_end(assistant("Run `! bash /tmp/login.sh` then tell me."), live());
    await handlers.message_end(assistant("Please run `! bash /tmp/other.sh`."), live());
    expect(sent).toEqual([
      {
        message: { customType: "paddock-run-it", content: expect.stringContaining("`pty: true`"), display: true },
        options: { deliverAs: "followUp", triggerTurn: true },
      },
    ]);
    await handlers.input({ type: "input", text: "ok", source: "interactive" }, live());
    await handlers.message_end(assistant("```\n! bash /tmp/third.sh\n```"), live());
    expect(sent).toHaveLength(2);
  });

  test("messages with tool calls, subagents and `!=` code are not handoffs", async () => {
    await handlers.message_end(assistant("running `! bash x.sh`", [{ type: "toolCall", id: "t", name: "bash" }]), live());
    await handlers.message_end(assistant("`! bash x.sh`"), ctxOf({ kind: "sub", id: "S", name: "s" }));
    await handlers.message_end(assistant("use `a != b` and `!x`"), live());
    expect(sent).toEqual([]);
  });

  test("a failing `!` run starts a turn with the exit code", async () => {
    await handlers.user_bash({ type: "user_bash", command: "bash /tmp/login.sh", excludeFromContext: false, cwd }, live());
    leaf = bang("bash /tmp/login.sh", 2);
    await settle();
    expect(sent).toEqual([
      {
        message: {
          customType: "paddock-bang",
          content: expect.stringContaining("Q ran `!bash /tmp/login.sh` and it exited 2."),
          display: true,
        },
        options: { triggerTurn: true },
      },
    ]);
  });

  test("a passing `!` run starts a turn only when the agent asked for it", async () => {
    await handlers.user_bash({ type: "user_bash", command: "ls", excludeFromContext: false, cwd }, live());
    leaf = bang("ls", 0);
    await settle();
    expect(sent).toEqual([]);

    await handlers.message_end(assistant("Run `! bash /tmp/login.sh`."), live());
    await handlers.user_bash({ type: "user_bash", command: "bash /tmp/login.sh", excludeFromContext: false, cwd }, live());
    leaf = bang("bash /tmp/login.sh", 0);
    await settle();
    expect(sent.map((s) => s.message.content)).toEqual([
      expect.stringContaining("`pty: true`"),
      "Q ran `!bash /tmp/login.sh` as you asked and it exited 0. Continue.",
    ]);
  });

  test("`!!`, cancelled runs and a turn Q starts meanwhile send nothing", async () => {
    await handlers.user_bash({ type: "user_bash", command: "false", excludeFromContext: true, cwd }, live());
    await handlers.user_bash({ type: "user_bash", command: "false", excludeFromContext: false, cwd }, live());
    leaf = bang("false", 130, true);
    await settle();
    await handlers.user_bash({ type: "user_bash", command: "false", excludeFromContext: false, cwd }, live());
    idle = false;
    leaf = bang("false", 1);
    await settle();
    expect(sent).toEqual([]);
  });

  test("three timeouts in a row block the command until Q writes again", async () => {
    const command = "aws sso login";
    for (const id of ["t1", "t2"]) {
      expect(await handlers.tool_call(bashCall(command, id), live())).toBeUndefined();
      expect(await handlers.tool_result(timedOut(command, id), live())).toBeUndefined();
    }
    expect(await handlers.tool_call(bashCall(command, "t3"), live())).toBeUndefined();
    const third = await handlers.tool_result(timedOut(command, "t3"), live());
    expect(third.content[0]).toEqual({ type: "text", text: "partial output" });
    expect(third.content[1].text).toContain("`aws sso login` timed out 3 times in a row.");
    const blocked = await handlers.tool_call(bashCall(` ${command} `, "t4"), live());
    expect(blocked).toEqual({ block: true, reason: third.content[1].text });
    expect(await handlers.tool_call(bashCall("aws sts get-caller-identity", "t5"), live())).toBeUndefined();

    await handlers.input({ type: "input", text: "logged in", source: "interactive" }, live());
    expect(await handlers.tool_call(bashCall(command, "t6"), live())).toBeUndefined();
  });

  test("a run that finishes resets the strike count", async () => {
    const command = "make slow";
    await handlers.tool_result(timedOut(command, "a"), live());
    await handlers.tool_result(timedOut(command, "b"), live());
    await handlers.tool_result(resultOf("bash", "c", "done", { command }), live());
    await handlers.tool_result(timedOut(command, "d"), live());
    expect(await handlers.tool_call(bashCall(command, "e"), live())).toBeUndefined();
  });
});

describe("timeouts of backgrounded bash runs", () => {
  test("three job timeouts in a row send the stop note and block the next run", async () => {
    const sent: any[] = [];
    handlers = createGuard(
      { appendEntry: () => {}, sendMessage: (message: any, options: any) => sent.push({ message, options }) },
      BASE,
      createGuardState(),
    ).hooks;
    const command = "aws sso login";
    for (const n of [1, 2, 3]) {
      expect(await handlers.tool_call(bashCall(command, `t${n}`), ctxOf())).toBeUndefined();
      const bg = `[backgrounded as sleep-${n}, deadline 1s total; result arrives as follow-up; never poll]`;
      await handlers.tool_result(resultOf("bash", `t${n}`, bg, { command }), ctxOf());
      await handlers.message_end(
        {
          message: {
            role: "custom",
            customType: "async-result",
            content: `<system-notice>\nBackground job sleep-${n} (${command}) has completed.\n[timed out after 1s]\n</system-notice>`,
            details: { jobs: [{ jobId: `sleep-${n}`, type: "bash", status: "failed", label: command }] },
          },
        },
        ctxOf(),
      );
    }
    expect(sent).toEqual([
      {
        message: { customType: "paddock-strikes", content: expect.stringContaining("`aws sso login` timed out 3 times in a row."), display: true },
        options: { deliverAs: "aside" },
      },
    ]);
    expect(await handlers.tool_call(bashCall(command, "t4"), ctxOf())).toEqual({ block: true, reason: sent[0].message.content });
  });
});

describe("guardrails", () => {
  let sent: { message: any; options: any }[];
  let home: string | undefined;

  function mount(config: any = BASE) {
    sent = [];
    handlers = createGuard(
      {
        appendEntry: (type: string, data: any) => entries.push({ type, data }),
        sendMessage: (message: any, options: any) => sent.push({ message, options }),
      },
      config,
      createGuardState(),
    ).hooks;
  }

  const main = () => ctxOf();
  const sub = () => ctxOf({ kind: "sub", id: "S", name: "task", depth: 1 });
  const wait = (ctx = main(), id = "w") => handlers.tool_call({ toolName: "wait", toolCallId: id, input: {} }, ctx);
  const waited = (body = "## Still Running (1)\n- `a`", ctx = main()) => handlers.tool_result(resultOf("wait", "w", body), ctx);
  const advisor = (severity = "blocker", ctx = main()) =>
    handlers.message_end({ message: { role: "custom", customType: "advisor", details: { notes: [{ note: "n", severity }] } } }, ctx);
  const says = (body: string, extra: any[] = [], ctx = main()) =>
    handlers.message_end({ message: { role: "assistant", content: [...text(body), ...extra] } }, ctx);
  const call = { type: "toolCall" };

  beforeEach(() => {
    home = process.env.HOME;
    process.env.HOME = dir;
    mount();
  });
  afterEach(() => {
    process.env.HOME = home;
  });

  describe("keep working while a job runs", () => {
    const jobs = (...ids: string[]) => ({ getAsyncJobSnapshot: () => ({ running: ids.map((id) => ({ id })) }) });
    const running = (...ids: string[]) => ctxOf(undefined, jobs(...ids));

    for (const [who, ctx] of [["main", main], ["subagent", sub], ["headless", () => ctxOf(undefined, { hasUI: false })]] as const) {
      test(`a still-running wait carries the note once per job for a ${who} agent`, async () => {
        const first = await waited(undefined, ctx());
        expect(first.content[0]).toEqual({ type: "text", text: "## Still Running (1)\n- `a`" });
        expect(first.content[1].text).toContain("[paddock: a still running");
        expect(await waited(undefined, ctx())).toBeUndefined();
        expect((await waited("## Still Running (2)\n- `a`\n- `b`", ctx())).content[1].text).toContain("[paddock: b still running");
        expect(await wait(ctx())).toBeUndefined();
        expect(decisions("guard.pace").map((d) => d.input)).toEqual([{ at: "wait", jobs: ["a"] }, { at: "wait", jobs: ["b"] }]);
      });
    }

    test("a wait that delivered a result carries no note", async () => {
      expect(await waited("## Completed (1)\n## Still Running (1)\n- `a`")).toBeUndefined();
    });

    test("ending a turn beside a running job starts one more turn, and re-arming a watcher does not", async () => {
      await says("CI is running, I'll report when it finishes.", [], running("ci-1"));
      await says("Nothing else.", [], running("ci-1"));
      await says("Re-armed.", [], running("ci-2"));
      expect(sent).toHaveLength(1);
      expect(sent[0].message.customType).toBe("paddock-keep-working");
      expect(sent[0].message.content).toContain("ci-1");
      expect(sent[0].options).toEqual({ deliverAs: "followUp", triggerTurn: true });
    });

    const work: [string, () => any][] = [
      ["an edit", () => handlers.tool_call({ toolName: "edit", toolCallId: "e", input: { input: "" } }, main())],
      ["Q writing", () => handlers.input({ text: "go" }, main())],
    ];
    for (const [name, act] of work) {
      test(`${name} re-arms the turn-end note for the next job`, async () => {
        await says("CI is running.", [], running("ci-1"));
        await act();
        await says("CI is running.", [], running("ci-2"));
        expect(sent).toHaveLength(2);
      });
    }

    test("no job, a mid-turn message, an aborted turn, a subagent and a disabled guard get nothing", async () => {
      await says("Done.", [], running());
      await says("Working.", [call], running("j"));
      await handlers.message_end({ message: { role: "assistant", stopReason: "aborted", content: text("x") } }, running("j"));
      await says("Done.", [], ctxOf({ kind: "sub", id: "S", name: "task", depth: 1 }, jobs("j")));
      expect(sent).toEqual([]);
      mount({ ...BASE, keepWorking: false });
      await says("Done.", [], running("j"));
      expect(await waited()).toBeUndefined();
      expect(sent).toEqual([]);
    });

    test("an advisor blocker goes first, and only one follow-up is sent", async () => {
      await advisor();
      await says("Done.", [], running("j"));
      expect(sent.map((s) => s.message.customType)).toEqual(["paddock-blocker-ack"]);
    });
  });

  describe("proof before a push or a pass claim", () => {
    const edit = (path = "src/a.go") => handlers.tool_result(resultOf("edit", "e", "ok", { input: `[${path}#1A2B]\nPUT 1.=1:\n+x` }), main());
    const ran = (command: string, isError = false, body = "ok") => handlers.tool_result({ ...resultOf("bash", "b", body, { command }), isError }, main());
    const push = (command = "git push origin HEAD") => handlers.tool_call(bashCall(command), main());

    test("an unchecked edit holds the push once, then lets it through", async () => {
      await edit();
      expect(await push()).toEqual({ block: true, reason: expect.stringContaining("a.go changed after the last passing check") });
      expect(await push()).toBeUndefined();
      expect(decisions("guard.push")).toHaveLength(1);
    });

    for (const command of [
      "go test ./...",
      "pnpm --dir apps/web test src/a.spec.ts",
      "bash scripts/lab-test.sh :app:test",
      "ssh box 'cd /w && ./gradlew :app:test'",
      "tsc --noEmit",
      "make test",
      "python3 -m pytest -q",
    ]) {
      test(`a passing \`${command}\` clears the edit`, async () => {
        await edit();
        await ran(command);
        expect(await push()).toBeUndefined();
      });
    }

    for (const command of ["git commit -m 'fix tests'", "ls test", "test -f src/a.go", "make clean", "./gradlew --version", "gh pr view 12", "gh pr checks 12", "gh run watch 7 --exit-status"]) {
      test(`\`${command}\` proves nothing`, async () => {
        await edit();
        await ran(command);
        expect((await push()).block).toBe(true);
      });
    }

    test("a failed check holds the push until one passes", async () => {
      await edit();
      await ran("go test ./...", true);
      expect((await push("cd x && git -C y push")).reason).toContain("the last check failed: `go test ./...`");
      await ran("go test ./...");
      expect(await push()).toBeUndefined();
    });

    for (const [command, output] of [
      ["go test ./... | tail -6", "--- FAIL: TestA (0.00s)\nFAIL\tx/y\t0.1s"],
      ["go test ./...; true", "FAIL"],
      ["bun test 2>&1 | tail -4", " 229 pass\n 1 fail"],
      ["./gradlew :app:test | tail", "12 tests completed, 1 failed\nBUILD FAILED in 3s"],
    ]) {
      test(`\`${command}\` that exits 0 over a failure is a failed check`, async () => {
        await edit();
        await ran(command, false, output);
        expect((await push()).reason).toContain("the last check failed");
      });
    }

    test("a clean summary behind a pipe still passes", async () => {
      await edit();
      await ran("bun test 2>&1 | tail -4", false, " 230 pass\n 0 fail\nTests: 0 failed, 12 passed");
      expect(await push()).toBeUndefined();
    });

    for (const command of ["go test ./...; true", "go test ./... || true", "go test ./... &", "ssh box 'go test ./... | tail -1'", "bash -c 'go test ./...; date'", "go test ./... 2>&1 | grep ok; date"]) {
      test(`\`${command}\` can hide a failure, so silence proves nothing`, async () => {
        await edit();
        await ran(command, false, command.includes("grep") ? "ok  \tx/y\t0.1s" : "");
        expect((await push()).reason).toContain("could fail and still exit 0");
      });
    }

    for (const command of ["go test ./... | tail -1", "set -e\ngo test ./...\ndate", "go vet ./... && go test ./...", "go test ./... || exit 1", "ssh box 'set -o pipefail; go test ./... | tail -1'"]) {
      test(`\`${command.replace(/\n/g, "; ")}\` reports its failure, so exit 0 is a pass`, async () => {
        await edit();
        await ran(command, false, "");
        expect(await push()).toBeUndefined();
      });
    }

    test("a visible pass before a trailing command counts", async () => {
      await edit();
      await ran("go test ./...; date", false, "ok  \tx/y\t0.1s\nMon");
      expect(await push()).toBeUndefined();
    });

    test("a key=value summary is read by its own count", async () => {
      await edit();
      await ran("./lab-test.sh :app:test", false, "LAB-TEST FAIL tests=57 failed=2 skipped=0");
      expect((await push()).reason).toContain("the last check failed");
      await ran("./lab-test.sh :app:test", false, "LAB-TEST PASS tests=57 failed=0 skipped=0");
      expect(await push()).toBeUndefined();
    });

    test("comments and heredoc text are neither checks, pushes nor options", async () => {
      await edit();
      expect(await push("cat > notes.md <<'EOF'\ngit push\nEOF\nls")).toBeUndefined();
      expect(await push("ls # git push")).toBeUndefined();
      await ran("paddock swarm notes - <<'EOF'\ngo test ./...\nEOF");
      await ran("go test ./... # set -e\ntrue", false, "");
      expect((await push("cat <<-X\n\thi\n\tX\ngit push")).reason).toContain("could fail and still exit 0");
    });

    test("a foreground check does not prove an edit made while it ran", async () => {
      await handlers.tool_call(bashCall("go test ./...", "b"), main());
      await edit();
      await ran("go test ./...");
      expect((await push()).reason).toContain("a.go changed");
    });

    test("proven code whose next check fails is held, until it is pushed", async () => {
      await edit();
      await ran("go test ./...");
      await ran("go test ./...", true);
      expect((await push()).reason).toContain("the last check failed");
      await ran("go test ./...");
      expect(await push()).toBeUndefined();
      await ran("go test ./...", true);
      expect(await push()).toBeUndefined();
    });

    describe("changes no edit tool made, seen in git", () => {
      let repo: string;
      let clock: number;
      const git = (...args: string[]) =>
        execFileSync("git", ["-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", ...args], { stdio: "pipe" });
      const at = () => ctxOf(undefined, { cwd: repo });
      const tick = () => setSystemTime(new Date((clock += 1000)));
      const put = (name: string, body: string) => {
        tick();
        writeFileSync(join(repo, name), body);
        utimesSync(join(repo, name), clock / 1000, clock / 1000);
        tick();
      };
      const pushFrom = (command = "git push", ctx = at()) => handlers.tool_call(bashCall(command, "p"), ctx);
      const shell = async (act: () => void) => {
        await handlers.tool_call(bashCall("python3 gen.py", "s"), at());
        act();
        await handlers.tool_result(resultOf("bash", "s", "", { command: "python3 gen.py" }), at());
        tick();
      };

      beforeEach(() => {
        clock = 1_800_000_000_000;
        tick();
        repo = join(dir, "repo");
        execFileSync("git", ["init", "-q", "--bare", join(dir, "remote")]);
        execFileSync("git", ["init", "-q", "-b", "main", repo]);
        put("a.go", "package a\n");
        put("old.go", "package a\n");
        git("add", ".");
        git("commit", "-qm", "base", "--no-verify");
        git("remote", "add", "origin", join(dir, "remote"));
        git("push", "-qu", "origin", "main", "--no-verify");
        mount();
      });
      afterEach(() => {
        setSystemTime();
      });

      test("a script edit, committed or not, holds the push once until tests pass", async () => {
        await shell(() => put("a.go", "package a // 1\n"));
        expect((await pushFrom("git commit -am x && git push")).reason).toContain("a.go changed after the last passing check");
        git("commit", "-qam", "x", "--no-verify");
        expect(await pushFrom()).toBeUndefined();
        await shell(() => put("new.go", "package a\n"));
        expect((await pushFrom()).reason).toContain("new.go");
        await handlers.tool_result(resultOf("bash", "t", "ok  \tx\t0.1s", { command: "go test ./..." }), at());
        expect(await pushFrom()).toBeUndefined();
      });

      test("follows cd, variables and git -C to the pushed repo", async () => {
        await shell(() => put("a.go", "package a // 2\n"));
        const before = clock - 60_000;
        for (const command of [`cd ${repo} && git push`, `X=y cd ${repo} && git push`, `WT=${repo}\ncd "$WT"\ngit push`, `git -C ${repo} push`, `git -C ${dir} -C repo push`]) {
          setSystemTime(new Date(before));
          mount();
          tick();
          expect((await pushFrom(command, main()))?.reason).toContain("a.go");
        }
        setSystemTime(new Date(before));
        mount();
        expect(await pushFrom('cd "$UNKNOWN" && git push', main())).toBeUndefined();
      });

      test("two pushes at once are held once", async () => {
        await shell(() => put("a.go", "package a // 5\n"));
        const held = (await Promise.all([pushFrom(), pushFrom()])).filter(Boolean);
        expect(held).toHaveLength(1);
      });

      test("a push from eval is held too", async () => {
        await shell(() => put("a.go", "package a // 3\n"));
        const code = 'print(sh("git push origin HEAD"))';
        expect((await handlers.tool_call({ toolName: "eval", toolCallId: "v", input: { code } }, at())).reason).toContain("a.go");
      });

      test("docs, pushed code and changes from before the session hold nothing", async () => {
        await shell(() => put("README.md", "x\n"));
        expect(await pushFrom()).toBeUndefined();
        await shell(() => put("a.go", "package a // 4\n"));
        git("commit", "-qam", "x", "--no-verify");
        git("push", "-q", "--no-verify");
        expect(await pushFrom()).toBeUndefined();
        put("old.go", "package a // before\n");
        mount();
        expect(await pushFrom()).toBeUndefined();
      });

      test("a pass claim is questioned over this session's script edit, not another writer's", async () => {
        put("a.go", "package a // other\n");
        await shell(() => {});
        await says("All 12 tests pass.", [], at());
        expect(sent).toEqual([]);
        await shell(() => put("a.go", "package a // mine\n"));
        await says("All 12 tests pass.", [], at());
        expect(sent.map((s) => s.message.customType)).toEqual(["paddock-unproven"]);
      });

      for (const [order, held] of [["edit, test", false], ["test, edit", true]] as const) {
        test(`one batch of ${order} ${held ? "holds" : "allows"} the push`, async () => {
          const change = { toolName: "edit", toolCallId: "e", input: { input: "[a.go#1A2B]\nPUT 1.=1:\n+x" } };
          const check = bashCall("go test ./...", "t");
          for (const call of held ? [check, change] : [change, check]) await handlers.tool_call(call, at());
          put("a.go", "package a // batched\n");
          await handlers.tool_result(resultOf("edit", "e", "ok", { input: change.input }), at());
          tick();
          await handlers.tool_result(resultOf("bash", "t", "ok  \tx\t0.1s", { command: "go test ./..." }), at());
          tick();
          expect((await pushFrom()) !== undefined).toBe(held);
        });
      }

      test("a second script edit is questioned again, a repeated claim is not", async () => {
        for (const body of ["package a // 6\n", "package a // 7\n"]) {
          await shell(() => put("a.go", body));
          await says("All 12 tests pass.", [], at());
          tick();
          await says("All 12 tests pass.", [], at());
        }
        expect(sent).toHaveLength(2);
      });

      test("a formatter in front of the tests does not leave its own writes unproven", async () => {
        const command = "prettier --write . && go test ./...";
        await handlers.tool_call(bashCall(command, "f"), at());
        put("a.go", "package a // formatted\n");
        await handlers.tool_result(resultOf("bash", "f", "ok  \tx\t0.1s", { command }), at());
        tick();
        expect(await pushFrom()).toBeUndefined();
      });
    });

    test("a failed check without edits of its own holds nothing", async () => {
      await ran("go test ./...", true);
      await says("PR 12: CI green.");
      expect(await push()).toBeUndefined();
      expect(sent).toEqual([]);
    });

    describe("a background check counts when its job settles", () => {
      const start = async () => {
        await edit();
        await ran("go test ./...", false, "[backgrounded as go-1, deadline 60s total; result arrives as follow-up; never poll]");
      };
      const deliver = (status: string) =>
        handlers.message_end({ message: { role: "custom", customType: "async-result", content: "", details: { jobs: [{ jobId: "go-1", status }] } } }, main());

      test("still running holds the push", async () => {
        await start();
        expect((await push()).reason).toContain("a.go changed");
      });
      test("delivered as completed clears it", async () => {
        await start();
        await deliver("completed");
        expect(await push()).toBeUndefined();
      });
      test("delivered as failed names the check", async () => {
        await start();
        await deliver("failed");
        expect((await push()).reason).toContain("the last check failed");
      });
      test("a wait that shows it completed clears it", async () => {
        await start();
        await waited("## Completed (1)\n\n### go-1 [bash] — completed");
        expect(await push()).toBeUndefined();
      });
      test("an edit made while it ran stays unproven", async () => {
        await start();
        await edit("src/b.go");
        await deliver("completed");
        expect((await push()).reason).toContain("Push held once: b.go changed");
      });
    });

    test("docs, scratch files, dry runs and a push that runs the tests itself pass", async () => {
      await edit("README.md");
      await edit("/tmp/x.go");
      expect(await push()).toBeUndefined();
      await edit();
      expect(await push("git push --dry-run")).toBeUndefined();
      expect((await push("git push && go test ./...")).block).toBe(true);
    });

    for (const [command, held] of [
      ["go test ./... && git push", false],
      ["go test ./... | tail -3 && git push", false],
      ["go test ./... || exit 1\ngit push", false],
      ["set -e\ngo test ./...\ngit push", false],
      ["set -e\ngo test ./... || false\ngit push", false],
      ["go test ./...; git push", true],
      ["go test ./...\ngit push", true],
      ["go test ./... || git push", true],
      ["go test ./... || true && git push", true],
      ["go test ./... & git push", true],
      ["go test ./...; go vet ./... && git push", true],
      ["set -e; set +e\ngo test ./...\ngit push", true],
      ["set -o errexit\ngo test ./...\ngit push", false],
      ["set +o pipefail; go test ./... | tail -3 && git push", true],
      ["set +o pipefail\nset -euo pipefail\ngo test ./... | tail -3\ngit push", false],
      ["set -e\ngo test ./... && echo ok\ngit push", true],
      ["bash -c 'go test ./... | tail -3' && git push", true],
    ] as const) {
      test(`\`${command.replace(/\n/g, "⏎")}\` ${held ? "is held" : "goes through"}`, async () => {
        await edit();
        expect((await push(command)) !== undefined).toBe(held);
      });
    }

    test("a write to a tagged path counts as an edit", async () => {
      await handlers.tool_result(resultOf("write", "w", "ok", { path: "[src/a.go#1A2B]", content: "x" }), main());
      expect((await push()).reason).toContain("a.go changed");
    });

    test("a pass claim over an unchecked edit is questioned once", async () => {
      await edit();
      await says("All 12 tests pass.");
      await says("All 12 tests pass.");
      expect(sent).toHaveLength(1);
      expect(sent[0].message.customType).toBe("paddock-unproven");
      expect(sent[0].message.content).toContain("All 12 tests pass.");
    });

    test("a hedged claim, a proven claim and a disabled gate are left alone", async () => {
      await edit();
      await says("I'll merge once tests pass.");
      await ran("go test ./...");
      await says("All 12 tests pass.");
      expect(sent).toEqual([]);
      mount({ ...BASE, proofGate: false });
      await edit();
      await says("All 12 tests pass.");
      expect(await push()).toBeUndefined();
      expect(sent).toEqual([]);
    });
  });

  describe("advisor blocker ack", () => {
    test("refuses only once per blocker", async () => {
      await advisor();
      expect((await wait()).reason).toContain("B1");
      expect(await wait()).toBeUndefined();
      await says("Done.");
      expect(sent).toEqual([]);
      expect(decisions("guard.blocker_ack")).toHaveLength(1);
    });

    test("an unanswered final answer is nudged once", async () => {
      await advisor();
      await says("Done.");
      await says("Done.");
      expect(sent).toHaveLength(1);
      expect(sent[0].options).toEqual({ deliverAs: "followUp", triggerTurn: true });
      expect(await wait()).toBeUndefined();
    });

    for (const ack of ["B1: fixed now.", "Rebutting: the path is unused."]) {
      test(`"${ack}" clears it`, async () => {
        await advisor();
        await says(ack, [call]);
        expect(await wait()).toBeUndefined();
      });
    }

    test("thinking is not an answer; input, lower severity and subagents never block", async () => {
      await advisor();
      await handlers.message_end({ message: { role: "assistant", content: [{ type: "thinking", thinking: "B1 accept" }, call] } }, main());
      expect((await wait()).block).toBe(true);
      await advisor();
      await handlers.input({ text: "stop" }, main());
      expect(await wait()).toBeUndefined();
      await advisor("concern");
      await advisor("blocker", sub());
      expect(await wait()).toBeUndefined();
    });
  });

  describe("gradlew redirect", () => {
    const run = "./gradlew :app:test --tests com.x.FooTest";
    const gradle = (command = run) => handlers.tool_call(bashCall(command), main());
    const fastTest = () => {
      mkdirSync(join(cwd, "gradle"), { recursive: true });
      writeFileSync(join(cwd, "gradle/fast-test.sh"), "");
    };

    test("redirects a single-target test only where fast-test.sh exists", async () => {
      expect(await gradle()).toBeUndefined();
      fastTest();
      for (const command of [run, `${run} 2>&1`, "./gradlew test --tests=a.B.c --offline"]) {
        expect((await gradle(command)).reason).toContain("gradle/fast-test.sh <Target>");
      }
      for (const command of [`${run} && ls`, `${run} | tail`, `${run} build`, "./gradlew :a:cucumberTest --tests X", "./gradlew :a:test", `${run} --tests Other`]) {
        expect(await gradle(command)).toBeUndefined();
      }
      expect(decisions("guard.gradle")).toHaveLength(3);
    });

    test("an override runs and is logged", async () => {
      fastTest();
      expect(await gradle(`ALLOW_GRADLE_TEST=1 ${run}`)).toBeUndefined();
      expect(decisions("guard.gradle")).toMatchObject([{ variant: "override" }]);
    });

    test("STALE_CLASSES lets exactly the next gradlew call through", async () => {
      fastTest();
      await handlers.tool_result(resultOf("bash", "f", "STALE_CLASSES", { command: "gradle/fast-test.sh FooTest" }), main());
      expect(await gradle()).toBeUndefined();
      expect((await gradle()).block).toBe(true);
    });
  });

  describe("read-only kubectl guard", () => {
    let kubeconfig: string | undefined;
    beforeEach(() => {
      kubeconfig = process.env.KUBECONFIG;
      delete process.env.KUBECONFIG;
      load({ ...BASE, kubectlReadOnly: { contexts: ["prod-cluster"], safeKubeconfigSuffix: "dev-only.yaml" } });
    });
    afterEach(() => {
      if (kubeconfig === undefined) delete process.env.KUBECONFIG;
      else process.env.KUBECONFIG = kubeconfig;
    });

    const blocked = [
      "kubectl --context=prod-cluster delete pod x",
      "kubectl -n ns apply -f a.yaml --context prod-cluster",
      "kubectl -n get rollout restart deploy/x",
      "kubectl get pods && kubectl --context prod-cluster exec p -- ls",
      "KUBECONFIG=/k/all.yaml kubectl scale deploy x --replicas=0",
      "echo x | xargs kubectl --context prod-cluster delete pod",
      "kubectl config use-context prod-cluster",
      "kubectl config set-context prod-cluster --namespace=engine",
      "bash -c 'kubectl --context prod-cluster delete pod x'",
    ];
    for (const command of blocked) {
      test(`blocks ${command}`, async () => {
        expect((await handlers.tool_call(bashCall(command), main())).reason).toContain("read-only kubectl");
        expect(decisions("guard.kubectl_readonly")).toHaveLength(1);
      });
    }

    const allowed = [
      "kubectl --context prod-cluster get pods -o yaml",
      "kubectl logs -n ns p --context=prod-cluster",
      "kubectl config get-contexts",
      "kubectl config current-context",
      "bash -c 'kubectl --context prod-cluster get pods'",
      "kubectl --context dev-cluster delete pod x",
      "KUBECONFIG=~/.kube/dev-only.yaml kubectl delete pod x",
      "export KUBECONFIG=/k/dev-only.yaml; kubectl apply -f a.yaml",
      "echo kubectl delete",
    ];
    for (const command of allowed) {
      test(`allows ${command}`, async () => {
        expect(await handlers.tool_call(bashCall(command), sub())).toBeUndefined();
      });
    }
  });

  describe("AGENTS.md reload", () => {
    test("announces each changed file once, as an aside", async () => {
      mkdirSync(join(dir, ".omp/agent"), { recursive: true });
      writeFileSync(join(cwd, "AGENTS.md"), "a");
      writeFileSync(join(dir, ".omp/agent/AGENTS.md"), "g");
      await handlers.session_start({}, main());
      await handlers.turn_start({}, main());
      expect(sent).toEqual([]);
      writeFileSync(join(cwd, "AGENTS.md"), "b");
      await handlers.turn_start({}, main());
      await handlers.turn_start({}, main());
      expect(sent).toHaveLength(1);
      expect(sent[0].message.customType).toBe("paddock-agents-reload");
      expect(sent[0].message.content).toContain(join(cwd, "AGENTS.md"));
      expect(sent[0].message.content).not.toContain(".omp");
      expect(sent[0].options).toEqual({ deliverAs: "aside" });
    });
  });
});
