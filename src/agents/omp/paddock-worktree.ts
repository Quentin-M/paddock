// Written by paddock at every launch; edits are lost.
// Auto-detects the active git worktree and PR from live tool calls and session transcripts,
// then feeds them into omp's status line so the git and PR segments reflect the worktree.
// @ts-nocheck

import { execFile } from "node:child_process";
import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import { dirname, isAbsolute, resolve } from "node:path";

const PR_URL_RE = /https:\/\/github\.com\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+\/pull\/(\d+)/g;
const PR_CREATE_RE = /\bgh\s+pr\s+create\b/;
const PR_PUSH_RE = /\bgit\s+push\b/;
const GH_REPO_FLAG_RE = /(?:^|\s)(?:-R|--repo)(?:\s|=)/;
const HASHLINE_HEADER_RE = /^\[([^\]#]+)#([0-9A-Fa-f]{4})\]$/gm;
const SCHEME_RE = /^[a-z][a-z0-9+.-]*:\/\//i;
const WORKTREE_FLAGS_WITH_ARG = { "-b": true, "-B": true, "--reason": true, "--orphan": true };

function realOrResolve(p) {
	try {
		return realpathSync(p);
	} catch {
		return resolve(p);
	}
}

function stripReadSelector(raw) {
	if (!raw || SCHEME_RE.test(raw)) return "";
	return raw.replace(/(?::raw|:\d+(?:[-+]\d*)?(?:,\d+(?:[-+]\d*)?)*|:-\d+)+$/, "");
}

function stripGlobTail(raw) {
	const idx = raw.search(/[*?[{]/);
	if (idx < 0) return raw;
	const prefix = raw.slice(0, idx);
	const slash = prefix.lastIndexOf("/");
	return slash >= 0 ? prefix.slice(0, slash) : "";
}

function shellTokens(command) {
	const out = [];
	const re = /'([^']*)'|"((?:\\.|[^"\\])*)"|(\S+)/g;
	for (const m of command.matchAll(re)) {
		if (m[1] !== undefined) out.push(m[1]);
		else if (m[2] !== undefined) out.push(m[2].replace(/\\(.)/g, "$1"));
		else if (m[3] !== undefined) out.push(m[3]);
	}
	return out;
}

export function isLinkedWorktreeDir(dir) {
	const dotGit = resolve(dir, ".git");
	let st;
	try {
		st = statSync(dotGit);
	} catch {
		return false;
	}
	if (!st.isFile()) return false;
	try {
		const head = readFileSync(dotGit, "utf8").slice(0, 512);
		const m = /^gitdir:\s*(.+)$/m.exec(head);
		return Boolean(m && /[\\/]worktrees[\\/]/.test(m[1].trim()));
	} catch {
		return false;
	}
}

export function findLinkedWorktreeRoot(rawPath, baseCwd, knownWorktrees = []) {
	if (!rawPath || typeof rawPath !== "string") return undefined;
	const cleaned = stripReadSelector(rawPath.trim());
	if (!cleaned || SCHEME_RE.test(cleaned)) return undefined;
	const abs = isAbsolute(cleaned) ? resolve(cleaned) : resolve(baseCwd, cleaned);
	const normalized = realOrResolve(abs);

	let bestKnown;
	for (const wt of knownWorktrees) {
		if (normalized === wt || normalized.startsWith(`${wt}/`)) {
			if (!bestKnown || wt.length > bestKnown.length) bestKnown = wt;
		}
	}
	if (bestKnown && existsSync(bestKnown)) return bestKnown;

	let cur = normalized;
	try {
		if (existsSync(cur) && !statSync(cur).isDirectory()) cur = dirname(cur);
	} catch {
		cur = dirname(cur);
	}
	while (true) {
		const dotGit = resolve(cur, ".git");
		try {
			const st = statSync(dotGit);
			if (st.isFile()) {
				return isLinkedWorktreeDir(cur) ? realOrResolve(cur) : undefined;
			}
			if (st.isDirectory()) return undefined;
		} catch {}
		const parent = dirname(cur);
		if (parent === cur) return undefined;
		cur = parent;
	}
}

export function extractBashPaths(command, knownWorktrees = []) {
	if (!command || typeof command !== "string") return [];
	const paths = [];
	const tokens = shellTokens(command);
	for (let i = 0; i < tokens.length; i++) {
		const tok = tokens[i];
		if ((tok === "cd" || tok === "pushd") && tokens[i + 1] && !tokens[i + 1].startsWith("-")) {
			paths.push(tokens[i + 1]);
			continue;
		}
		if (tok === "git" && tokens[i + 1] === "-C" && tokens[i + 2]) {
			paths.push(tokens[i + 2]);
			continue;
		}
		if (tok === "git" && tokens[i + 1] === "worktree" && tokens[i + 2] === "add") {
			let j = i + 3;
			while (j < tokens.length) {
				const arg = tokens[j];
				if (arg === "--") {
					if (tokens[j + 1]) paths.push(tokens[j + 1]);
					break;
				}
				if (WORKTREE_FLAGS_WITH_ARG[arg]) {
					j += 2;
					continue;
				}
				if (arg.startsWith("-")) {
					j += 1;
					continue;
				}
				paths.push(arg);
				break;
			}
		}
	}
	for (const wt of knownWorktrees) {
		if (command.includes(wt)) paths.push(wt);
	}
	return paths;
}

export function extractPathsFromToolInput(toolName, input, knownWorktrees = []) {
	if (!input || typeof input !== "object") return [];
	if (toolName === "bash") return extractBashPaths(input.command, knownWorktrees);
	if (toolName === "read" || toolName === "write" || toolName === "find") {
		return typeof input.path === "string" ? [input.path] : [];
	}
	if (toolName === "grep" || toolName === "glob") {
		if (typeof input.path !== "string") return [];
		return input.path
			.split(";")
			.map(part => part.trim())
			.filter(part => part && !part.startsWith("!"))
			.map(stripGlobTail)
			.filter(Boolean);
	}
	if (toolName === "edit") {
		if (typeof input.input !== "string") return [];
		const out = [];
		HASHLINE_HEADER_RE.lastIndex = 0;
		for (const m of input.input.matchAll(HASHLINE_HEADER_RE)) {
			if (m[1]) out.push(m[1].trim());
		}
		return out;
	}
	if (toolName === "ast_grep" || toolName === "ast_edit") {
		if (typeof input.path === "string") return [input.path];
		if (Array.isArray(input.paths)) return input.paths.filter(p => typeof p === "string");
	}
	return [];
}

export function extractPrFromText(text) {
	if (!text || typeof text !== "string") return undefined;
	PR_URL_RE.lastIndex = 0;
	let last;
	for (const m of text.matchAll(PR_URL_RE)) {
		const number = Number(m[1]);
		if (Number.isInteger(number) && number > 0) last = { number, url: m[0] };
	}
	return last;
}

export function extractPrFromToolResult(toolName, input, resultText) {
	if (!resultText || toolName !== "bash") return undefined;
	const command = typeof input?.command === "string" ? input.command : "";
	if (PR_CREATE_RE.test(command) && !GH_REPO_FLAG_RE.test(command)) return extractPrFromText(resultText);
	if (PR_PUSH_RE.test(command)) return extractPrFromText(resultText);
	return undefined;
}

function contentToText(content) {
	if (typeof content === "string") return content;
	if (!Array.isArray(content)) return "";
	return content
		.filter(block => block && block.type === "text" && typeof block.text === "string")
		.map(block => block.text)
		.join("\n");
}

export function parsePorcelainWorktrees(stdout, baseCwd) {
	if (!stdout) return [];
	const normalizedBase = realOrResolve(baseCwd);
	const out = [];
	for (const line of stdout.split("\n")) {
		if (!line.startsWith("worktree ")) continue;
		const wt = realOrResolve(line.slice("worktree ".length).trim());
		if (wt && wt !== normalizedBase && isLinkedWorktreeDir(wt)) out.push(wt);
	}
	return out;
}

function listLinkedWorktrees(cwd) {
	const { promise, resolve: resolvePromise } = Promise.withResolvers();
	const child = execFile(
		"git",
		["-C", cwd, "worktree", "list", "--porcelain"],
		{ timeout: 2000, maxBuffer: 1 << 20 },
		(err, stdout) => resolvePromise(err ? [] : parsePorcelainWorktrees(String(stdout), cwd)),
	);
	child.on("error", () => resolvePromise([]));
	return promise;
}

export function detectFromTranscript(entries, baseCwd, knownWorktrees = []) {
	const normalizedBase = realOrResolve(baseCwd);
	const calls = new Map();
	let activeWorktree;
	const prByCwd = new Map();

	for (const entry of entries ?? []) {
		if (!entry || entry.type !== "message" || !entry.message) continue;
		const msg = entry.message;
		if (msg.role === "assistant" && Array.isArray(msg.content)) {
			for (const block of msg.content) {
				if (!block || block.type !== "toolCall") continue;
				const toolName = block.name;
				const input = block.arguments ?? {};
				if (block.id) calls.set(block.id, { toolName, input });
				for (const candidate of extractPathsFromToolInput(toolName, input, knownWorktrees)) {
					const wt = findLinkedWorktreeRoot(candidate, baseCwd, knownWorktrees);
					if (wt && wt !== normalizedBase && existsSync(wt)) activeWorktree = wt;
				}
			}
			continue;
		}
		if (msg.role === "toolResult") {
			const call = msg.toolCallId ? calls.get(msg.toolCallId) : undefined;
			const toolName = msg.toolName ?? call?.toolName;
			const input = call?.input ?? {};
			const text = contentToText(msg.content);
			if (toolName === "bash" && /\bworktree\b/.test(String(input.command ?? ""))) {
				for (const candidate of extractPathsFromToolInput("bash", input, knownWorktrees)) {
					const wt = findLinkedWorktreeRoot(candidate, baseCwd, knownWorktrees);
					if (wt && wt !== normalizedBase && existsSync(wt)) activeWorktree = wt;
				}
			}
			const pr = extractPrFromToolResult(toolName, input, text);
			if (pr) prByCwd.set(activeWorktree ?? normalizedBase, pr);
		}
	}

	if (activeWorktree && !existsSync(activeWorktree)) activeWorktree = undefined;
	return {
		cwd: activeWorktree,
		pr: prByCwd.get(activeWorktree ?? normalizedBase),
		prByCwd,
	};
}

export default function paddockWorktree(pi) {
	let knownWorktrees = [];
	let activeWorktree;
	let pinnedWorktree;
	let prByCwd = new Map();

	const apply = ctx => {
		if (ctx.agent?.kind === "sub") return;
		const baseCwd = realOrResolve(ctx.cwd);
		if (activeWorktree && !existsSync(activeWorktree)) activeWorktree = undefined;
		if (pinnedWorktree && !existsSync(pinnedWorktree)) pinnedWorktree = undefined;
		const cwd = pinnedWorktree ?? activeWorktree;
		const effectiveCwd = cwd && cwd !== baseCwd ? cwd : undefined;
		const pr = prByCwd.get(effectiveCwd ?? baseCwd);
		if (effectiveCwd || pr) {
			ctx.ui?.setVcsOverride?.({ ...(effectiveCwd ? { cwd: effectiveCwd } : {}), ...(pr ? { pr } : {}) });
		} else {
			ctx.ui?.setVcsOverride?.(undefined);
		}
	};

	const observeToolPaths = (toolName, input, ctx) => {
		if (pinnedWorktree) return;
		const baseCwd = realOrResolve(ctx.cwd);
		for (const candidate of extractPathsFromToolInput(toolName, input, knownWorktrees)) {
			const wt = findLinkedWorktreeRoot(candidate, ctx.cwd, knownWorktrees);
			if (wt && wt !== baseCwd && existsSync(wt)) {
				activeWorktree = wt;
				apply(ctx);
				return;
			}
		}
	};

	const syncFromSession = async ctx => {
		if (ctx.agent?.kind === "sub") return;
		pinnedWorktree = undefined;
		knownWorktrees = await listLinkedWorktrees(ctx.cwd);
		const entries = ctx.sessionManager?.getBranch?.() ?? [];
		const detected = detectFromTranscript(entries, ctx.cwd, knownWorktrees);
		activeWorktree = detected.cwd;
		prByCwd = detected.prByCwd;
		apply(ctx);
	};

	for (const event of ["session_start", "session_switch", "session_tree", "session_branch"]) {
		pi.on(event, async (_event, ctx) => {
			await syncFromSession(ctx);
		});
	}

	pi.on("tool_call", async (event, ctx) => {
		if (ctx.agent?.kind === "sub") return;
		observeToolPaths(event.toolName, event.input, ctx);
	});

	pi.on("tool_result", async (event, ctx) => {
		if (ctx.agent?.kind === "sub") return;
		const baseCwd = realOrResolve(ctx.cwd);
		const command = event.toolName === "bash" && typeof event.input?.command === "string" ? event.input.command : "";
		if (command && /\bworktree\b/.test(command)) {
			knownWorktrees = await listLinkedWorktrees(ctx.cwd);
			observeToolPaths("bash", event.input, ctx);
			if (activeWorktree && !existsSync(activeWorktree)) {
				activeWorktree = undefined;
				apply(ctx);
			}
		}
		const text = contentToText(event.content);
		const pr = extractPrFromToolResult(event.toolName, event.input, text);
		if (pr) {
			const key = (pinnedWorktree ?? activeWorktree) || baseCwd;
			prByCwd.set(key, pr);
			apply(ctx);
		}
	});

	pi.registerCommand("worktree", {
		description: "Show, pin, or reset the auto-detected git worktree for the status line",
		handler: async (args, ctx) => {
			const arg = (args ?? "").trim();
			if (!arg) {
				const cwd = pinnedWorktree ?? activeWorktree;
				const pr = prByCwd.get(cwd ?? realOrResolve(ctx.cwd));
				const parts = [cwd ? `worktree: ${cwd}${pinnedWorktree ? " (pinned)" : ""}` : "worktree: none (base cwd)"];
				if (pr) parts.push(`PR: #${pr.number} (${pr.url})`);
				ctx.ui.notify(parts.join(" · "), "info");
				return;
			}
			if (arg === "reset" || arg === "clear") {
				pinnedWorktree = undefined;
				activeWorktree = undefined;
				prByCwd.clear();
				ctx.ui?.setVcsOverride?.(undefined);
				ctx.ui.notify("Worktree status override cleared", "info");
				return;
			}
			const target = realOrResolve(isAbsolute(arg) ? arg : resolve(ctx.cwd, arg));
			if (!existsSync(target)) {
				ctx.ui.notify(`Worktree path not found: ${target}`, "error");
				return;
			}
			pinnedWorktree = target;
			apply(ctx);
			ctx.ui.notify(`Pinned status line worktree to ${target}`, "info");
		},
	});
}
