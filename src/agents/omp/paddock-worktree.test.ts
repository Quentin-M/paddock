import { execFileSync } from "node:child_process";
import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { mkdtempSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import paddockWorktree, {
	detectFromTranscript,
	extractBashPaths,
	extractPathsFromToolInput,
	extractPrFromToolResult,
	findLinkedWorktreeRoot,
} from "./paddock-worktree";

let root: string;
let mainDir: string;
let wtAlpha: string;
let wtBeta: string;

function git(cwd: string, ...args: string[]) {
	execFileSync("git", ["-C", cwd, ...args], { stdio: "ignore" });
}

beforeEach(() => {
	root = realpathSync(mkdtempSync(join(tmpdir(), "paddock-wt-")));
	mainDir = join(root, "repo");
	wtAlpha = join(root, "wt-alpha");
	wtBeta = join(root, "wt-beta");
	execFileSync("git", ["init", "-b", "master", mainDir], { stdio: "ignore" });
	git(mainDir, "config", "user.email", "test@example.com");
	git(mainDir, "config", "user.name", "Test");
	writeFileSync(join(mainDir, "README.md"), "hello\n");
	git(mainDir, "add", "README.md");
	git(mainDir, "commit", "-m", "init");
	git(mainDir, "worktree", "add", "-b", "feat/alpha", wtAlpha);
	git(mainDir, "worktree", "add", "-b", "fix/beta", wtBeta);
});

afterEach(() => {
	rmSync(root, { recursive: true, force: true });
});

describe("worktree & PR extraction", () => {
	test("finds linked worktree root from nested file paths and ignores main repo", () => {
		expect(findLinkedWorktreeRoot(join(wtAlpha, "src/index.ts:10-20"), mainDir)).toBe(wtAlpha);
		expect(findLinkedWorktreeRoot("../wt-beta/README.md", mainDir)).toBe(wtBeta);
		expect(findLinkedWorktreeRoot(join(mainDir, "README.md"), mainDir)).toBeUndefined();
		expect(findLinkedWorktreeRoot("skill://homelab", mainDir)).toBeUndefined();
	});

	test("extracts paths from bash cd, git -C, and git worktree add", () => {
		expect(extractBashPaths("git worktree add -b feat/x ../wt-alpha origin/master")).toEqual(["../wt-alpha"]);
		expect(extractBashPaths(`cd '${wtBeta}' && git status`)).toEqual([wtBeta]);
		expect(extractBashPaths(`git -C "${wtAlpha}" diff`)).toEqual([wtAlpha]);
	});

	test("extracts paths from edit hashline headers and grep/glob lists", () => {
		expect(extractPathsFromToolInput("edit", { input: `[${wtAlpha}/a.ts#1A2B]\nPUT 1.=1:\n+x` })).toEqual([
			`${wtAlpha}/a.ts`,
		]);
		expect(extractPathsFromToolInput("grep", { path: `${wtAlpha}/src/**/*.ts;!node_modules` })).toEqual([
			`${wtAlpha}/src`,
		]);
	});

	test("extracts PR URLs only from gh pr create (same repo) and git push, never from inspecting other PRs", () => {
		const url = "https://github.com/example/app/pull/12300";
		expect(extractPrFromToolResult("bash", { command: "gh pr create --fill" }, `Created ${url}\n`)).toEqual({
			number: 12300,
			url,
		});
		expect(
			extractPrFromToolResult("bash", { command: "git push -u origin feat/alpha" }, `remote: ${url}\n`),
		).toEqual({ number: 12300, url });
		expect(extractPrFromToolResult("bash", { command: "gh pr view 12300" }, `url: ${url}`)).toBeUndefined();
		expect(extractPrFromToolResult("bash", { command: "gh pr status" }, `open: ${url}`)).toBeUndefined();
		expect(extractPrFromToolResult("bash", { command: "gh pr create -R other/repo" }, url)).toBeUndefined();
		expect(extractPrFromToolResult("bash", { command: "cat CHANGELOG.md" }, `Fixed in ${url}`)).toBeUndefined();
		expect(extractPrFromToolResult("github", {}, `Opened ${url}`)).toBeUndefined();
	});
});

describe("extension lifecycle", () => {
	type EventHandler = (event: Record<string, unknown>, ctx: Record<string, unknown>) => Promise<void> | void;
	type CommandDef = {
		description: string;
		handler: (args: string, ctx: Record<string, unknown>) => Promise<void> | void;
	};
	type VcsOverride = { cwd?: string; pr?: { number: number; url: string } | null } | undefined;

	function setup() {
		const handlers: Record<string, EventHandler> = {};
		const commands: Record<string, CommandDef> = {};
		const overrides: VcsOverride[] = [];
		const notices: Array<[string, string]> = [];
		paddockWorktree({
			on: (name: string, fn: EventHandler) => (handlers[name] = fn),
			registerCommand: (name: string, def: CommandDef) => (commands[name] = def),
		});
		const makeCtx = (entries: unknown[] = [], agent?: { kind: string; id?: string }) => ({
			cwd: mainDir,
			agent,
			sessionManager: { getBranch: () => entries },
			ui: {
				setVcsOverride: (o: VcsOverride) => overrides.push(o),
				notify: (msg: string, level: string) => notices.push([msg, level]),
			},
		});
		return { handlers, commands, overrides, notices, makeCtx };
	}

	test("restores latest worktree and its PR from transcript on session_start", async () => {
		const { handlers, overrides, makeCtx } = setup();
		const prUrl = "https://github.com/org/repo/pull/12300";
		const entries = [
			{
				type: "message",
				message: {
					role: "assistant",
					content: [{ type: "toolCall", id: "c1", name: "read", arguments: { path: `${wtAlpha}/README.md` } }],
				},
			},
			{
				type: "message",
				message: {
					role: "assistant",
					content: [{ type: "toolCall", id: "c2", name: "bash", arguments: { command: "gh pr create --fill" } }],
				},
			},
			{
				type: "message",
				message: {
					role: "toolResult",
					toolCallId: "c2",
					toolName: "bash",
					content: [{ type: "text", text: `${prUrl}\n` }],
				},
			},
		];

		await handlers.session_start({}, makeCtx(entries));
		expect(overrides.at(-1)).toEqual({ cwd: wtAlpha, pr: { number: 12300, url: prUrl } });
	});

	test("detects newly created worktree on tool_result and clears stale PR when switching worktrees", async () => {
		const { handlers, overrides, makeCtx } = setup();
		const ctx = makeCtx();
		await handlers.session_start({}, ctx);

		// Touch wtAlpha and create a PR
		await handlers.tool_call({ toolName: "read", input: { path: `${wtAlpha}/README.md` } }, ctx);
		expect(overrides.at(-1)).toEqual({ cwd: wtAlpha });

		const prUrl = "https://github.com/org/repo/pull/12300";
		await handlers.tool_result(
			{ toolName: "bash", input: { command: "gh pr create" }, content: [{ type: "text", text: prUrl }] },
			ctx,
		);
		expect(overrides.at(-1)).toEqual({ cwd: wtAlpha, pr: { number: 12300, url: prUrl } });

		// Switch to wtBeta: PR from wtAlpha must not leak into wtBeta
		await handlers.tool_call({ toolName: "edit", input: { input: `[${wtBeta}/README.md#1A2B]\nPUT 1.=1:\n+x` } }, ctx);
		expect(overrides.at(-1)).toEqual({ cwd: wtBeta });

		// Newly created worktree via git worktree add
		const wtGamma = join(root, "wt-gamma");
		git(mainDir, "worktree", "add", "-b", "feat/gamma", wtGamma);
		await handlers.tool_result(
			{ toolName: "bash", input: { command: `git worktree add -b feat/gamma ${wtGamma}` }, content: [] },
			ctx,
		);
		expect(overrides.at(-1)).toEqual({ cwd: wtGamma });
	});

	test("subagents never override main session status line", async () => {
		const { handlers, overrides, makeCtx } = setup();
		const subCtx = makeCtx([], { kind: "sub", id: "0-Sub" });
		await handlers.tool_call({ toolName: "read", input: { path: `${wtAlpha}/README.md` } }, subCtx);
		expect(overrides).toEqual([]);
	});

	test("/worktree pin and reset commands work", async () => {
		const { commands, overrides, makeCtx } = setup();
		const ctx = makeCtx();
		await commands.worktree.handler(wtBeta, ctx);
		expect(overrides.at(-1)).toEqual({ cwd: wtBeta });
		await commands.worktree.handler("reset", ctx);
		expect(overrides.at(-1)).toBeUndefined();
	});

	test("detectFromTranscript ignores removed worktrees", () => {
		const ghost = join(root, "wt-deleted");
		const res = detectFromTranscript(
			[
				{
					type: "message",
					message: {
						role: "assistant",
						content: [{ type: "toolCall", id: "c1", name: "read", arguments: { path: `${ghost}/a.ts` } }],
					},
				},
			],
			mainDir,
		);
		expect(res.cwd).toBeUndefined();
	});
});
