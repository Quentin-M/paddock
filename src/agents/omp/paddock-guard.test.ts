import { beforeEach, describe, expect, mock, test } from "bun:test";
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

let completion: (...a: any[]) => Promise<any>;
mock.module("@oh-my-pi/pi-ai", () => ({ completeSimple: (...a: any[]) => completion(...a) }));

const BASE = {
  block: { intervention: "guard.block/1", version: "aaaaaaaaaaaa", enabled: true },
  reduce: { intervention: "guard.reduce/1", version: "bbbbbbbbbbbb", enabled: true },
  digest: { intervention: "guard.digest/1", version: "cccccccccccc", role: "@digest", share: 0.5, min_bytes: 8192, main_only: true, timeout_ms: 200, tools: ["bash"] },
  brief: { intervention: "guard.brief/1", version: "dddddddddddd", agents: ["sonic"] },
};

let dir: string;
let cwd: string;
let handlers: Record<string, (...a: any[]) => any>;
let entries: { type: string; data: any }[];
let artifacts: string[];

async function load(config: any = BASE) {
  const source = readFileSync(join(import.meta.dir, "paddock-guard.ts"), "utf8").replace("__PADDOCK__", JSON.stringify("/bin/paddock")).replace("__GUARD__", JSON.stringify(config));
  const file = join(dir, `ext-${Math.random().toString(36).slice(2)}.ts`);
  writeFileSync(file, source);
  handlers = {};
  (await import(file)).default({
    on: (name: string, fn: any) => (handlers[name] = fn),
    appendEntry: (type: string, data: any) => entries.push({ type, data }),
  });
}

function ctxOf(agent: any = { kind: "main", id: "Main", name: "main", depth: 0 }, extra: any = {}) {
  return {
    cwd,
    agent,
    models: { resolve: () => ({ id: "digest-model" }) },
    modelRegistry: { resolver: () => "key" },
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
  completion = async () => ({ stopReason: "stop", content: [{ type: "text", text: "digest text" }] });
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
});

describe("digest A/B", () => {
  const big = "line of output\n".repeat(900);
  const cfgFor = (share: number) => ({ ...BASE, digest: { ...BASE.digest, share } });
  const fraction = (id: string) => new Bun.CryptoHasher("sha256").update(id).digest().readUInt32BE(0) / 2 ** 32;

  test("the variant is a pure function of the call id and share", async () => {
    const ids = Array.from({ length: 40 }, (_, i) => `call-${i}`);
    const run = async () => {
      entries = [];
      for (const id of ids) await handlers.tool_result(resultOf("bash", id, big, { command: "ls", i: "list files" }), ctxOf());
      return decisions("guard.digest").map((d) => [d.links.tool_call_id, d.variant]);
    };
    const first = await run();
    expect(first).toEqual(ids.map((id) => [id, fraction(id) < 0.5 ? "digest" : "cap"]));
    expect(await run()).toEqual(first);
    expect(new Set(first.map((x) => x[1]))).toEqual(new Set(["digest", "cap"]));
  });

  test("digest variant replaces the content with the digest and a pointer", async () => {
    await load(cfgFor(1));
    let sent: any;
    completion = async (_model, req) => {
      sent = req;
      return { stopReason: "stop", content: [{ type: "text", text: "3 files: a, b, c" }] };
    };
    const r = await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls -la", i: "find the config files" }), ctxOf());
    expect(r).toEqual({ content: text(`3 files: a, b, c\n[paddock digest of ${Buffer.byteLength(big)} bytes. Full output: local://0.log:raw]`) });
    expect(sent.messages[0].content).toContain("Intent: find the config files");
    expect(sent.messages[0].content).toContain("line of output");
    expect(artifacts).toEqual([big]);
    expect(decisions("guard.digest")).toEqual([
      {
        v: 1,
        id: expect.stringMatching(/^[0-9a-f]{16}$/),
        kind: "guard.digest",
        intervention: "guard.digest/1",
        version: "cccccccccccc",
        variant: "digest",
        agent: { kind: "main", id: "Main", name: "main" },
        input: { tool: "bash", call: "ls -la", intent: "find the config files", bytes: Buffer.byteLength(big) },
        action: { digest: true, bytes_in: Buffer.byteLength(big), digest_bytes: 16, log: "local://0.log" },
        links: { tool_call_id: "c1" },
      },
    ]);
  });

  test("the digest is capped at 1 KB", async () => {
    await load(cfgFor(1));
    completion = async () => ({ stopReason: "stop", content: [{ type: "text", text: "x".repeat(5000) }] });
    const r = await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf());
    expect(decisions("guard.digest")[0].action.digest_bytes).toBe(1024);
    expect(r.content[0].text.startsWith("x".repeat(1024) + "\n[paddock digest")).toBe(true);
  });

  test("cap variant leaves the content alone and logs the arm", async () => {
    await load(cfgFor(0));
    expect(await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf())).toBeUndefined();
    expect(decisions("guard.digest")[0]).toMatchObject({ variant: "cap", action: { digest: false, log: "local://0.log" } });
  });

  test("ranged reads and greps are never digested", async () => {
    await load(cfgFor(1));
    completion = async () => ({ stopReason: "stop", content: [{ type: "text", text: "summary" }] });
    expect(await handlers.tool_result(resultOf("read", "r1", big, { path: "a.yaml:1-165,252-360" }), ctxOf())).toBeUndefined();
    expect(await handlers.tool_result(resultOf("grep", "g1", big, { pattern: "x" }), ctxOf())).toBeUndefined();
    expect(decisions("guard.digest")).toEqual([]);
  });

  test("a digest timeout falls back to the cap", async () => {
    await load(cfgFor(1));
    completion = () => new Promise(() => {});
    const started = Date.now();
    expect(await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf())).toBeUndefined();
    expect(Date.now() - started).toBeLessThan(2000);
    expect(decisions("guard.digest")[0].action).toMatchObject({ digest: false, fallback: "cap", reason: "digest timed out after 200ms" });
  });

  test("a model error falls back to the cap", async () => {
    await load(cfgFor(1));
    completion = async () => ({ stopReason: "error", content: [] });
    expect(await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf())).toBeUndefined();
    expect(decisions("guard.digest")[0].action.fallback).toBe("cap");
  });

  test("small results, subagents and other tools are skipped", async () => {
    await load(cfgFor(1));
    expect(await handlers.tool_result(resultOf("bash", "c1", "short"), ctxOf())).toBeUndefined();
    expect(await handlers.tool_result(resultOf("bash", "c2", big, { command: "ls" }), ctxOf({ kind: "sub", id: "0-X", name: "task", depth: 1 }))).toBeUndefined();
    expect(await handlers.tool_result(resultOf("edit", "c3", big), ctxOf())).toBeUndefined();
    expect(decisions()).toEqual([]);
  });

  test("omp's own spill pointer is reused instead of saving again", async () => {
    await load(cfgFor(1));
    writeFileSync(join(dir, "7.log"), "RAW FULL OUTPUT\n" + big);
    let sent: any;
    completion = async (_m, req) => ((sent = req), { stopReason: "stop", content: [{ type: "text", text: "d" }] });
    const body = big + "[raw output: local://7.log:raw]";
    const r = await handlers.tool_result(resultOf("bash", "c1", body, { command: "ls" }), ctxOf());
    expect(artifacts).toEqual([]);
    expect(r.content[0].text).toContain("Full output: local://7.log:raw]");
    expect(sent.messages[0].content).toContain("RAW FULL OUTPUT");
  });

  describe("omp-truncated results", () => {
    const rawLines = Array.from({ length: 1963 }, (_, i) => String(i + 1));
    const raw = rawLines.join("\n") + "\n";
    const inline = [
      ...rawLines.slice(0, 500),
      "",
      "[Showing lines 1-500 and 1464-1963 of 1963; 963 middle lines (4.2KB) elided. Read local://2.log for full output]",
      ...rawLines.slice(1463),
      "[raw output: local://1.log:raw]",
    ].join("\n");

    test("eligibility uses the original size, not the capped inline text", async () => {
      await load(cfgFor(1));
      writeFileSync(join(dir, "1.log"), raw);
      expect(Buffer.byteLength(inline)).toBeLessThan(8192);
      expect(Buffer.byteLength(raw)).toBeGreaterThan(8192);
      let sent: any;
      completion = async (_m, req) => ((sent = req), { stopReason: "stop", content: [{ type: "text", text: "lines 1-1963" }] });
      const r = await handlers.tool_result(resultOf("bash", "c1", inline, { command: "seq 1 1963", i: "count the lines" }), ctxOf());
      expect(r).toEqual({ content: text(`lines 1-1963\n[paddock digest of ${Buffer.byteLength(raw)} bytes. Full output: local://1.log:raw]`) });
      expect(sent.messages[0].content).toContain("\n1000\n");
      expect(artifacts).toEqual([]);
      expect(decisions("guard.digest")[0]).toMatchObject({
        variant: "digest",
        input: { tool: "bash", call: "seq 1 1963", intent: "count the lines", bytes: Buffer.byteLength(raw) },
        action: { digest: true, bytes_in: Buffer.byteLength(raw), digest_bytes: 12, log: "local://1.log" },
      });
    });

    test("with two pointers the raw footer wins over the spill of the capped text", async () => {
      await load(cfgFor(1));
      const capped = inline.slice(0, inline.indexOf("\n[raw output"));
      writeFileSync(join(dir, "1.log"), raw);
      writeFileSync(join(dir, "2.log"), `${rawLines.slice(0, 500).join("\n")}\n[…10196B elided…]\n${rawLines.slice(1463).join("\n")}\n`);
      const event = {
        ...resultOf("bash", "c1", inline, { command: "seq 1 1963" }),
        details: { meta: { truncation: { direction: "middle", truncatedBy: "middle", totalBytes: Buffer.byteLength(capped), artifactId: "2" } } },
      };
      let sent: any;
      completion = async (_m, req) => ((sent = req), { stopReason: "stop", content: [{ type: "text", text: "d" }] });
      const r = await handlers.tool_result(event, ctxOf());
      expect(sent.messages[0].content).toContain("\n1000\n");
      expect(sent.messages[0].content).not.toContain("elided…");
      expect(decisions("guard.digest")[0]).toMatchObject({
        input: { bytes: Buffer.byteLength(raw) },
        action: { digest: true, bytes_in: Buffer.byteLength(raw), log: "local://1.log" },
      });
      expect(r.content[0].text).toContain("Full output: local://1.log:raw]");
    });

    test("the size comes from the result details when omp exposes it", async () => {
      await load(cfgFor(1));
      writeFileSync(join(dir, "2.log"), raw);
      const event = {
        ...resultOf("bash", "c1", inline.replace("local://1.log:raw", "local://2.log:raw"), { command: "seq 1 1963" }),
        details: { meta: { truncation: { direction: "middle", truncatedBy: "middle", totalBytes: 99999, totalLines: 1963, artifactId: "2" } } },
      };
      await handlers.tool_result(event, ctxOf());
      expect(decisions("guard.digest")[0].input.bytes).toBe(99999);
      expect(decisions("guard.digest")[0].action.log).toBe("local://2.log");
    });

    test("the cap arm leaves omp's result unchanged and logs the original size", async () => {
      await load(cfgFor(0));
      writeFileSync(join(dir, "1.log"), raw);
      expect(await handlers.tool_result(resultOf("bash", "c1", inline, { command: "seq 1 1963" }), ctxOf())).toBeUndefined();
      expect(decisions("guard.digest")[0]).toMatchObject({
        variant: "cap",
        input: { bytes: Buffer.byteLength(raw) },
        action: { digest: false, log: "local://1.log" },
      });
    });

    test("a capped result whose original is below min_bytes is skipped", async () => {
      await load(cfgFor(1));
      writeFileSync(join(dir, "1.log"), "short\n");
      const body = "short\n[raw output: local://1.log:raw]";
      expect(await handlers.tool_result(resultOf("bash", "c1", body, { command: "echo" }), ctxOf())).toBeUndefined();
      expect(decisions()).toEqual([]);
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

  test("refetch within 10 turns reports turns_after; the refetched read is not digested again", async () => {
    await load(cfgFor(1));
    await handlers.turn_start({}, ctxOf());
    await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf());
    const id = decisions("guard.digest")[0].id;
    await handlers.turn_start({}, ctxOf());
    await handlers.turn_start({}, ctxOf());
    await handlers.tool_call({ toolName: "grep", toolCallId: "g1", input: { pattern: "x", path: "local://0.log" } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "guard.digest", signals: { refetch: true, turns_after: 2 } }]);
    expect(await handlers.tool_result(resultOf("grep", "g1", big, { pattern: "x", path: "local://0.log" }), ctxOf())).toBeUndefined();
    expect(decisions("guard.digest")).toHaveLength(1);
  });

  test("no refetch after 10 turns settles as refetch false, and a late read is not counted", async () => {
    await load(cfgFor(0));
    await handlers.tool_result(resultOf("bash", "c1", big, { command: "ls" }), ctxOf());
    const id = decisions("guard.digest")[0].id;
    for (let i = 0; i < 11; i++) await handlers.turn_start({}, ctxOf());
    await handlers.tool_call({ toolName: "read", toolCallId: "r1", input: { path: "local://0.log" } }, ctxOf());
    expect(outcomes()).toEqual([{ v: 1, decision: id, kind: "guard.digest", signals: { refetch: false } }]);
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
      handlers = {};
      const source = readFileSync(join(import.meta.dir, "paddock-guard.ts"), "utf8").replace("__PADDOCK__", JSON.stringify("/bin/paddock")).replace("__GUARD__", JSON.stringify(BASE));
      const file = join(dir, "throwing.ts");
      writeFileSync(file, source);
      (await import(file)).default({
        on: (name: string, fn: any) => (handlers[name] = fn),
        appendEntry: () => {
          throw new Error("disk full");
        },
      });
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
