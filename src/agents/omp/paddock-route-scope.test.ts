import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as route from "./paddock-route";

let root: string;
let verdict: string;
let judged: string[];

const user = { role: "user" };
const calling = { role: "assistant", stopReason: "toolUse" };
const answered = { role: "assistant", stopReason: "stop" };

function transcript(id: string, ...messages: object[]) {
	const entries = [
		{ type: "session_init", task: `brief of ${id}` },
		...messages.map((message) => ({ type: "message", message })),
		{ type: "custom", customType: "session_exit" },
	];
	writeFileSync(join(root, "session", `${id}.jsonl`), entries.map((entry) => JSON.stringify(entry)).join("\n"));
}

let complete: (model: unknown, context: any) => Promise<object>;

function context(kind: string) {
	return {
			agent: { kind },
			models: { resolve: () => ({}) },
			modelRegistry: { resolver: () => "key" },
			sessionManager: {
				getSessionFile: () => (kind === "sub" ? join(root, "session", "Me.jsonl") : join(root, "session.jsonl")),
				getSessionId: () => "s",
			},
	};
}
const call = async (toolName: string, input: object, kind = "main") => {
	const { hooks } = route.create({ appendEntry() {} }, { agents: [] });
	route.deps.complete = complete as typeof route.deps.complete;
	return hooks.tool_call({ toolName, toolCallId: "1", input }, context(kind));
};
const send = (id: string, kind?: string) => call("write", { path: `agent://${id}`, content: "do this" }, kind);

beforeEach(() => {
	root = mkdtempSync(join(tmpdir(), "paddock-scope-"));
	mkdirSync(join(root, "session"));
	transcript("Done", user, answered);
	transcript("Yielded", user, calling, { role: "toolResult", toolName: "yield" });
	transcript("Busy", user, answered, user, calling, { role: "toolResult", toolName: "wait" });
	transcript("Crashed", user, { role: "assistant", stopReason: "error" });
	verdict = "SAME";
	judged = [];
	complete = async (_model, context) => {
		judged.push(context.messages[0].content);
		return { content: [{ type: "text", text: verdict }], stopReason: "stop" };
	};
});

afterEach(() => rmSync(root, { recursive: true, force: true }));

describe("a finished subagent", () => {
	test("takes no message from anyone, whatever the judge would say", async () => {
		for (const id of ["Done", "Yielded"]) {
			expect((await send(id))?.block).toBe(true);
			expect((await send(id, "sub"))?.block).toBe(true);
		}
		expect((await call("bash", { command: "echo more > agent://Done" }))?.block).toBe(true);
		expect(judged).toEqual([]);
	});
});

describe("a running subagent", () => {
	test("takes a message about its own task, judged against its brief", async () => {
		expect(await send("Busy")).toBeUndefined();
		expect(await send("Crashed")).toBeUndefined();
		expect(judged[0]).toContain("brief of Busy");
		expect(judged[0]).toContain("do this");
	});

	test("takes no new task", async () => {
		verdict = "NEW";
		expect((await send("Busy"))?.block).toBe(true);
	});

	test("gets nothing the judge could not check", async () => {
		verdict = "maybe";
		expect((await send("Busy"))?.block).toBe(true);
		complete = async () => {
			throw new Error("gateway down");
		};
		expect((await send("Busy"))?.reason).toContain("gateway down");
	});
});

test("refuses a broadcast, by write or redirect", async () => {
	expect((await send("all"))?.block).toBe(true);
	expect((await call("bash", { command: "echo next > agent://all" }))?.block).toBe(true);
});

test("leaves unknown recipients, settings, reads and kills alone", async () => {
	expect(await send("Main", "sub")).toBeUndefined();
	expect(await call("write", { path: "agent://Done/model" })).toBeUndefined();
	expect(await call("write", { path: "proc://Done/kill" })).toBeUndefined();
	expect(await call("read", { path: "agent://Done" })).toBeUndefined();
	expect(await call("bash", { command: "cat agent://Done > out.txt" })).toBeUndefined();
});

test("the judge reads the whole message, so no task hides past a prefix", async () => {
	const content = `${"same task. ".repeat(2000)}and also migrate auth`;
	await call("write", { path: "agent://Busy", content });
	expect(judged[0]).toContain("and also migrate auth");
});
