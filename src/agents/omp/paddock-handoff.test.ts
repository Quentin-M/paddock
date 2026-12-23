import { beforeEach, describe, expect, test } from "bun:test";
import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const WARN_AT = 380_000;
const SUB_WARN_AT = 160_000;

let dir: string;
let handlers: Record<string, (...a: any[]) => any>;
let messages: any[];
let tools: string[];

async function load(binary: string) {
	const source = readFileSync(join(import.meta.dir, "paddock-handoff.ts"), "utf8")
		.replace("__PADDOCK__", JSON.stringify(binary))
		.replace("__SUB_WARN_AT__", String(SUB_WARN_AT))
		.replace("__WARN_AT__", String(WARN_AT));
	const file = join(dir, `ext-${Math.random().toString(36).slice(2)}.ts`);
	writeFileSync(file, source);
	const extension = (await import(file)).default;
	extension({
		on: (name: string, fn: any) => (handlers[name] = fn),
		sendMessage: (m: any, o: any) => messages.push([m, o]),
		getActiveTools: () => tools,
	});
}

function fakeBinary(reply: string): string {
	const p = join(dir, "paddock.sh");
	writeFileSync(p, `#!/bin/sh\necho "$@" > "${dir}/argv"\ncat > "${dir}/stdin"\necho '${reply}'\n`);
	chmodSync(p, 0o755);
	return p;
}

const sent = () => JSON.parse(readFileSync(join(dir, "stdin"), "utf8"));
const argv = () => readFileSync(join(dir, "argv"), "utf8").trim();

function ctxOf(tokens: number, agent?: any) {
	return {
		cwd: "/work",
		agent,
		getContextUsage: () => ({ tokens }),
		sessionManager: { getSessionId: () => "sess-1" },
	};
}

beforeEach(() => {
	dir = mkdtempSync(join(tmpdir(), "handoff-ext-"));
	handlers = {};
	messages = [];
	tools = ["read", "bash", "write"];
});

describe("tool_result", () => {
	test("main thread below WARN_AT never runs paddock", async () => {
		await load(fakeBinary("warn"));
		expect(await handlers.tool_result({}, ctxOf(WARN_AT - 1))).toBeUndefined();
		expect(() => readFileSync(join(dir, "argv"))).toThrow();
	});

	test("main thread at WARN_AT sends the omp payload without agent_id", async () => {
		await load(fakeBinary("warn"));
		const r = await handlers.tool_result({}, ctxOf(WARN_AT, { kind: "main", id: "", name: "main", depth: 0 }));
		expect(r).toEqual({ additionalContext: "warn" });
		expect(argv()).toBe("handoff tool --text");
		expect(sent()).toEqual({ session_id: "sess-1", cwd: "/work", tokens: WARN_AT, harness: "omp" });
	});

	test("advisor calls never run paddock, even past both thresholds", async () => {
		await load(fakeBinary("warn"));
		const advisor = { kind: "sub", id: "advisor", name: "advisor", depth: 0, parentId: "Main" };
		expect(await handlers.tool_result({}, ctxOf(WARN_AT + 1, advisor))).toBeUndefined();
		expect(() => readFileSync(join(dir, "argv"))).toThrow();
	});

	test("subagent below SUB_WARN_AT never runs paddock", async () => {
		await load(fakeBinary("warn"));
		const agent = { kind: "sub", id: "0-Sub", name: "task", depth: 1, parentId: "0" };
		expect(await handlers.tool_result({}, ctxOf(SUB_WARN_AT - 1, agent))).toBeUndefined();
		expect(() => readFileSync(join(dir, "argv"))).toThrow();
	});

	test("subagent at SUB_WARN_AT sends its own session id and agent_id", async () => {
		await load(fakeBinary("note"));
		const agent = { kind: "sub", id: "0-Sub", name: "task", depth: 1, parentId: "0" };
		const r = await handlers.tool_result({}, ctxOf(SUB_WARN_AT, agent));
		expect(r).toEqual({ additionalContext: "note" });
		expect(sent()).toEqual({
			session_id: "sess-1",
			cwd: "/work",
			tokens: SUB_WARN_AT,
			harness: "omp",
			agent_id: "0-Sub",
		});
	});

	test("read-only subagent past SUB_WARN_AT is never asked for a note", async () => {
		await load(fakeBinary("note"));
		tools = ["read", "grep", "glob", "yield"];
		const agent = { kind: "sub", id: "0-Scout", name: "scout", depth: 1, parentId: "0" };
		expect(await handlers.tool_result({}, ctxOf(SUB_WARN_AT, agent))).toBeUndefined();
		expect(() => readFileSync(join(dir, "argv"))).toThrow();
	});
});

describe("session_compact", () => {
	test("restores through paddock with the subagent payload and no tokens", async () => {
		await load(fakeBinary("back"));
		const agent = { kind: "sub", id: "0-Sub", name: "task", depth: 1, parentId: "0" };
		await handlers.session_compact({}, ctxOf(500_000, agent));
		expect(argv()).toBe("handoff restore --text");
		expect(sent()).toEqual({ session_id: "sess-1", cwd: "/work", tokens: 0, harness: "omp", agent_id: "0-Sub" });
		expect(messages).toEqual([
			[{ customType: "paddock-handoff", content: "back", display: false }, { deliverAs: "aside" }],
		]);
	});

	test("passes the first and last five human prompts, without injected messages", async () => {
		await load(fakeBinary("back"));
		const user = (content: any, extra = {}) => ({ type: "message", message: { role: "user", content, ...extra } });
		const branch = [
			user("p1"),
			user("auto-continue", { synthetic: true }),
			user("advisor says", { attribution: "agent" }),
			user("[cache-warmer] Idle handoff"),
			{ type: "custom_message", customType: "paddock-handoff", content: "old" },
			{ type: "message", message: { role: "assistant", content: [{ type: "text", text: "reply" }] } },
			user("p2"),
			user("p3"),
			user("p4"),
			user([{ type: "text", text: "p5" }, { type: "image", data: "x" }]),
			user("p6"),
			user(`${"x".repeat(450)} do not deploy yet`, { attribution: "user" }),
		];
		const ctx = ctxOf(0);
		await handlers.session_compact({}, { ...ctx, sessionManager: { ...ctx.sessionManager, getBranch: () => branch } });
		expect(sent().user_prompts).toEqual(["p1", "p3", "p4", "p5", "p6", `${"x".repeat(450)} do not deploy yet`]);
	});

	test("preserves both head and trailing constraint on oversized prompts", async () => {
		await load(fakeBinary("back"));
		const longPrompt = `START ${"a".repeat(2500)} AWAIT_APPROVAL`;
		const branch = [{ type: "message", message: { role: "user", content: longPrompt } }];
		const ctx = ctxOf(0);
		await handlers.session_compact({}, { ...ctx, sessionManager: { ...ctx.sessionManager, getBranch: () => branch } });
		const [restored] = sent().user_prompts;
		expect(restored.startsWith("START ")).toBe(true);
		expect(restored.endsWith("AWAIT_APPROVAL")).toBe(true);
		expect(restored).toContain("[truncated]");
	});
});
