import { afterEach, beforeEach, expect, test } from "bun:test";
import { chmodSync, existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

type Ctx = { hasUI: boolean; agent?: { kind: string; id: string }; sessionManager: { getSessionId: () => string } };
type Handler = (event: { toolName?: string; input?: { command: string } }, ctx?: Ctx) => void;

let dir: string;
let handlers: Record<string, Handler>;
let messages: [message: object, options: object][];

const runs = () => (existsSync(join(dir, "argv")) ? readFileSync(join(dir, "argv"), "utf8").trim().split("\n") : []);
const ctxOf = (id: string, extra: Partial<Ctx> = {}): Ctx => ({
	hasUI: true,
	sessionManager: { getSessionId: () => id },
	...extra,
});
const bash = (command: string) => handlers.tool_result({ toolName: "bash", input: { command } }, ctxOf("sess-1"));

// Polls real time: the extension talks to a real child process.
async function until(ok: () => boolean) {
	for (let i = 0; i < 200 && !ok(); i++) await Bun.sleep(10);
	expect(ok()).toBe(true);
}

// The fake push is attached once `attached` exists: it prints one batch, then runs until killed.
beforeEach(async () => {
	dir = mkdtempSync(join(tmpdir(), "queens-ext-"));
	handlers = {};
	messages = [];
	const bin = join(dir, "paddock.sh");
	writeFileSync(
		bin,
		`#!/bin/sh\necho "$@" >> "${dir}/argv"\n[ -e "${dir}/attached" ] || exit 0\necho '{"text":"peer asks"}'\nexec cat\n`,
	);
	chmodSync(bin, 0o755);
	const file = join(dir, "ext.ts");
	const source = readFileSync(join(import.meta.dir, "paddock-queens.ts"), "utf8");
	writeFileSync(file, source.replace("__PADDOCK__", JSON.stringify(bin)));
	// Dynamic: the module is generated above, as paddock's sync does.
	(await import(file)).default({
		on: (name: string, fn: Handler) => (handlers[name] = fn),
		sendMessage: (message: object, options: object) => messages.push([message, options]),
	});
});

afterEach(() => handlers.session_shutdown({}));

test("a session that attaches mid-way gets pushes that start a turn", async () => {
	handlers.session_start({}, ctxOf("sess-1"));
	await until(() => runs().length === 1);
	expect(messages).toEqual([]);

	writeFileSync(join(dir, "attached"), "");
	bash("ls");
	bash("paddock swarm attach team");
	await until(() => messages.length === 1);
	expect(messages[0]).toEqual([
		{ customType: "paddock-queens", content: "peer asks", display: true },
		{ deliverAs: "aside", triggerTurn: true },
	]);

	bash("paddock swarm hubs");
	handlers.session_switch({}, ctxOf("sess-2"));
	await until(() => messages.length === 2);
	expect(runs()).toEqual([
		"swarm push --session sess-1",
		"swarm push --session sess-1",
		"swarm push --session sess-2",
	]);
});

test("headless sessions and subagents never run a push", async () => {
	writeFileSync(join(dir, "attached"), "");
	handlers.session_start({}, ctxOf("headless", { hasUI: false }));
	handlers.session_start({}, ctxOf("sub", { agent: { kind: "sub", id: "0-Sub" } }));
	handlers.session_start({}, ctxOf("main"));
	await until(() => messages.length === 1);
	expect(runs()).toEqual(["swarm push --session main"]);
});
