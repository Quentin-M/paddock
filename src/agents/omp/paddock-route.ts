// Written by paddock at every launch; edits are lost.
// Route: a task spawn runs on the cheapest tier that fits. A classifier on the router role answers facts
// about the call's items in one request, `paddock route pick` places each in a tier and draws the model,
// and the child's and the parent's hooks write the outcome next to the decision in the session
// transcript. A review runs on a reviewer outside its authors' family. Any failure leaves omp's model.
// @ts-nocheck

import { execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { relative, resolve } from "node:path";
import {
  ROUTE_COMMANDS,
  ROUTE_HOOKS,
  bindCommands,
  bindHooks,
  commandRunner,
  createRouteShared,
  createRouteState,
} from "./paddock-reload.ts";
const TEXT_CAP = 4000;
const CLASSIFIER_TIMEOUT_MS = 30000;
const CLASSIFIER_MAX_TOKENS = 8192;
const RETRY_NAME = /^(.+)~(\d+)$/;
const REWORK_TURNS = 5;
const SELECTOR = /(?::(?:raw|[-+\d,]+))+$/;
const FACTS = ["review", "security", "design", "code", "mutates"];
const REVIEW_TIER = "fixed:reviewer";
const FILE_REF = /[\w.-]+\/[\w.-]|\b[\w-]+\.[a-z][a-z0-9]{0,4}\b/i;

/** Replaceable seams: tests swap the model call. */
export const deps = {
  complete: async (model, context, options) => {
    // omp bundles pi-ai; it resolves only inside omp's runtime, not from this file's directory.
    const { completeSimple } = await import("@oh-my-pi/pi-ai");
    return completeSimple(model, context, options);
  },
};

/** Routed spawns of this process. Parent and child bindings share it; a child finds its own record here. */
export const shared = createRouteShared();

const REVIEWERS = { reviewer: true, verifier: true, "security-reviewer": true };
const EDIT_TOOLS = { edit: true, write: true, ast_edit: true };
const DISCOVERY_TOOLS = { read: true, grep: true, glob: true, find: true };
const SEARCH_TOOLS = { grep: true, glob: true, find: true };
const FIRST_LINE_VERDICT = /^[\s*_#>`]*(?:[Vv]erdict:\s*[*_`]*)?(PASS|CHANGES_NEEDED)\b/;
const VERDICT_LINE = /^[\s*_#>`]*[Vv]erdict:\s*[*_`]*(PASS|CHANGES_NEEDED)\b/m;

function run(paddock, args, input, timeout) {
  const { promise, resolve } = Promise.withResolvers();
  const child = execFile(paddock, args, { timeout, maxBuffer: 1 << 20 }, (err, stdout) =>
    resolve(err ? null : String(stdout)),
  );
  child.on("error", () => resolve(null));
  child.stdin?.on("error", () => {});
  child.stdin?.end(input);
  return promise;
}

function cap(text) {
  const s = typeof text === "string" ? text : "";
  return s.length > TEXT_CAP ? s.slice(0, TEXT_CAP) : s;
}

function withTimeout(promise, ms, label, onTimeout) {
  const { promise: timeout, reject } = Promise.withResolvers();
  const timer = setTimeout(() => {
    reject(new Error(`${label} timed out after ${ms} ms`));
    onTimeout?.();
  }, ms);
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

function textOf(message) {
  return (message?.content ?? [])
    .filter(part => part?.type === "text")
    .map(part => part.text)
    .join("");
}

function parseFacts(reply) {
  const body = reply.trim().replace(/^```(?:json)?\s*/i, "").replace(/\s*```$/, "");
  const parsed = JSON.parse(body);
  const byIndex = new Map();
  for (const entry of parsed.items ?? []) {
    if (!Number.isInteger(entry?.index)) continue;
    const confidence = Number(entry.confidence);
    const facts = { confidence: confidence >= 0 && confidence <= 1 ? confidence : 0 };
    for (const fact of FACTS) facts[fact] = entry[fact] === true;
    byIndex.set(entry.index, facts);
  }
  return byIndex;
}

function taskItems(input) {
  if (Array.isArray(input?.tasks)) return input.tasks.map(item => ({ ...item, shared: input.context }));
  return [{ ...input, shared: input?.context }];
}

function explicitModel(item) {
  return typeof item.model === "string" ? item.model.trim() !== "" : Array.isArray(item.model) && item.model.length > 0;
}

function sumUsage(messages) {
  const total = { tokens: 0, cost: 0, requests: 0, model: "", stopReason: "" };
  for (const m of messages ?? []) {
    if (m?.role !== "assistant") continue;
    total.requests++;
    const u = m.usage ?? {};
    total.tokens += (u.input ?? 0) + (u.output ?? 0) + (u.cacheWrite ?? 0);
    total.cost += u.cost?.total ?? 0;
    if (m.model) total.model = m.provider ? `${m.provider}/${m.model}` : m.model;
    total.stopReason = m.stopReason ?? "";
  }
  return total;
}

/** Why a finished child counts as failed, or "". The parent and the child judge by the same rules. */
function failureOf({ exitCode = 0, aborted = false, retryFailure = false, yieldStatus = "" }) {
  if (aborted) return "aborted";
  if (retryFailure) return "retries gave up";
  if (exitCode !== 0) return `exit ${exitCode}`;
  if (yieldStatus === "aborted") return "yield aborted";
  return "";
}

function failureSignals(failure, exitCode, aborted) {
  return { exit_code: failure ? exitCode || 1 : 0, aborted: aborted || failure === "yield aborted" };
}

/** The absolute paths an editing call (edit, write, ast_edit, or a bash/eval run that changed files) wrote. */
function changedPaths(event, cwd) {
  if (event.isError) return [];
  const d = event.details ?? {};
  const raw = [];
  if (event.toolName === "edit") {
    raw.push(d.path, d.move);
    for (const f of d.perFileResults ?? []) if (!f?.isError) raw.push(f?.path, f?.move);
  } else if (event.toolName === "write" && !d.touchesNoFiles) {
    raw.push(d.resolvedPath ?? event.input?.path);
  } else if (event.toolName === "ast_edit" && d.applied) {
    for (const f of d.fileReplacements ?? []) raw.push(f?.path);
  }
  for (const c of Array.isArray(d.changes) ? d.changes : []) {
    if (c?.tool === "edit" || c?.tool === "write") raw.push(c.inner?.path ?? c.inner?.resolvedPath ?? c.args?.path);
  }
  const base = d.cwd ?? cwd;
  return raw.filter(p => typeof p === "string" && p !== "" && !p.includes("://")).map(p => resolve(base, p));
}

/** The worktree paths a read or search call names, without line selectors; the cwd itself names nothing. */
function namedPaths(spec, cwd) {
  return String(spec ?? "")
    .split(";")
    .map(p => p.trim())
    .filter(p => p !== "" && !p.startsWith("!") && !p.includes("://"))
    .map(p => resolve(cwd, p.replace(SELECTOR, "")))
    .filter(p => p !== cwd);
}

function checkOf(event, command) {
  const exit = event.details?.exitCode ?? (event.isError ? 1 : 0);
  return { ran: true, passed: exit === 0, command: command.slice(0, 200) };
}

const sanitized = name =>
  String(name ?? "")
    .trim()
    .replace(/[^A-Za-z0-9_-]+/g, "")
    .slice(0, 48)
    .toLowerCase();
const escaped = text => text.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
const normalized = text => String(text ?? "").replace(/\r\n?/g, "\n").trim();

function promptOf(ctx) {
  for (const entry of ctx.sessionManager.getBranch?.() ?? []) {
    const message = entry?.type === "message" ? entry.message : undefined;
    if (message?.role !== "user") continue;
    if (typeof message.content === "string") return normalized(message.content);
    return normalized((message.content ?? []).map(part => part?.text ?? "").join(""));
  }
  return "";
}

function verdictOf(text) {
  const body = String(text ?? "");
  const open = /<output>\s*/.exec(body) ?? /<task-result>\s*/.exec(body);
  const result = (open ? body.slice(open.index + open[0].length) : body).trimStart();
  return FIRST_LINE_VERDICT.exec(result.split("\n", 1)[0])?.[1] ?? VERDICT_LINE.exec(body)?.[1] ?? "";
}

const SETTLED_JOB = { completed: true, failed: true, cancelled: true };

function settledJobs(details) {
  const jobs = [...(Array.isArray(details?.jobs) ? details.jobs : []), ...(Array.isArray(details?.proc?.jobs) ? details.proc.jobs : [])];
  return jobs
    .filter(job => job?.type === "task" && Object.hasOwn(SETTLED_JOB, job.status))
    .map(job => ({
      agentId: job.agentUrlId ?? job.agentId ?? job.id,
      status: job.status,
      exitCode: job.exitCode,
      durationMs: job.durationMs ?? 0,
      model: job.resolvedModel ?? "",
      text: String(job.resultText ?? ""),
    }))
    .filter(job => job.agentId);
}

function jobText(text, job, jobs) {
  if (jobs.length < 2) return text;
  return String(text).split(/── Job /).find(part => part.startsWith(job.jobId)) ?? "";
}

export function create(pi, config, state = createRouteState(shared)) {
  const paddock = config.paddock ?? "";
  const proc = state.shared;
  proc.edits ??= new Map();
  const { items, batches, retries, failed, decisions } = state;

  const log = data => {
    const entry = { v: 1, ...data };
    decisions.set(entry.id, entry);
    pi.appendEntry("paddock.decision", entry);
  };
  const outcome = (decision, signals) => pi.appendEntry("paddock.outcome", { v: 1, decision, kind: "route", signals });

  const bySlot = (callId, index) => proc.records.findLast(r => r.callId === callId && r.index === index);
  const byAgent = id => (id ? proc.records.findLast(r => r.agentId === id) : undefined);

  /** A routed child that returned cleanly is graded by what its parent does next: within REWORK_TURNS parent
   * turns, touching the files it changed, a failing first check, or redoing its discovery fails it. */
  function openWindow(record) {
    if (record.paths && !record.window && !record.graded) record.window = { turns: 0, checked: false };
  }

  function closeWindow(record, signals) {
    record.window = null;
    record.graded = true;
    outcome(record.decision, signals);
  }

  const windowsOf = ctx => proc.records.filter(r => r.window && r.parent === (ctx.agent.id ?? ""));

  function tick(ctx) {
    for (const r of windowsOf(ctx)) {
      if (++r.window.turns > REWORK_TURNS) closeWindow(r, r.paths.size > 0 ? { rework: "pass" } : { rediscovery: "pass" });
    }
  }

  function watchParent(ctx, event) {
    const open = windowsOf(ctx);
    if (open.length === 0) return;
    const cwd = ctx.cwd ?? process.cwd();
    const changed = changedPaths(event, cwd);
    const command = event.toolName === "bash" ? String(event.input?.command ?? "") : "";
    const check = command !== "" && commandRunner(command) !== null;
    const searched = Object.hasOwn(SEARCH_TOOLS, event.toolName) ? namedPaths(event.input?.path, cwd) : [];
    for (const r of open) {
      if (r.paths.size > 0) {
        const touched = changed.find(p => r.paths.has(p));
        if (touched) closeWindow(r, { rework: "fail", reworked: touched });
        else if (check && !r.window.checked) {
          r.window.checked = true;
          outcome(r.decision, { tests: checkOf(event, command) });
        }
        continue;
      }
      const again = searched.find(p => r.seen.has(p));
      if (again) closeWindow(r, { rediscovery: "fail", rediscovered: again });
    }
  }

  function watchChild(ctx, event) {
    const record = claim(ctx);
    if (!record) return;
    const cwd = ctx.cwd ?? process.cwd();
    const changed = changedPaths(event, cwd);
    if (changed.length > 0 || (Object.hasOwn(EDIT_TOOLS, event.toolName) && !event.isError)) {
      record.edited = true;
      state.tests = null;
    }
    if (!record.paths) return;
    for (const p of changed) record.paths.add(p);
    if (event.toolName === "bash" && record.edited) {
      const command = String(event.input?.command ?? "");
      if (commandRunner(command) !== null) state.tests = checkOf(event, command);
    }
    if (Object.hasOwn(DISCOVERY_TOOLS, event.toolName)) {
      for (const p of namedPaths(event.input?.path, cwd)) record.seen.add(p);
    }
  }

  /** The record of the routed child this session runs. omp allocates the child's id after the spawn hook, so
   * the id can differ from the spawn key: the id, the child's name and its first prompt identify it. */
  function claim(ctx) {
    if (state.mine) return state.mine;
    const id = ctx.agent.id;
    const bound = byAgent(id);
    if (bound) return (state.mine = bound);
    const prompt = promptOf(ctx);
    const lowered = String(id).toLowerCase();
    let best;
    let top = 0;
    for (const r of proc.records) {
      if (r.agentId || r.agent !== ctx.agent.name) continue;
      if (r.parent && ctx.agent.parentId && r.parent !== ctx.agent.parentId) continue;
      const base = sanitized(r.spawnKey);
      const named = base !== "" && (lowered === base || new RegExp(`^${escaped(base)}-\\d+$`).test(lowered));
      const score = (r.spawnKey === id ? 4 : 0) + (named ? 2 : 0) + (r.task && prompt.includes(r.task) ? 1 : 0);
      if (score > top) [best, top] = [r, score];
    }
    if (best) {
      best.agentId = id;
      state.mine = best;
    }
    return state.mine;
  }

  function retryLine(record, reason) {
    if (record.tier.startsWith("fixed:")) return "";
    const name = record.name || record.agentId;
    const prior = RETRY_NAME.exec(name);
    const next = `${prior ? prior[1] : name}~${prior ? Number(prior[2]) + 1 : 2}`;
    failed.add(record.decision);
    retries.set(next, { decision: record.decision, tier: record.tier, name });
    return `task ${name} failed (${reason}); retry it as name ${next} to run it one tier up.`;
  }

  function reviewTarget(ctx, assignment, reviewer) {
    const own = proc.records.filter(r => r.parent === (ctx.agent.id ?? "") && r !== reviewer);
    const ids = String(assignment).match(/\b[0-9a-f]{16}\b/g) ?? [];
    const lowered = String(assignment).toLowerCase();
    const mentions = n => Boolean(n) && new RegExp(`(?<![\\w~-])${escaped(n.toLowerCase())}(?![\\w~-])`).test(lowered);
    const nameLength = r => Math.max(0, ...[r.name, r.agentId].map(n => (mentions(n) ? n.length : 0)));
    let best;
    let top = 0;
    for (const r of own) {
      const length = nameLength(r);
      if (length > 0 && (length > top || (length === top && (r.edited || !best.edited)))) [best, top] = [r, length];
    }
    return own.findLast(r => ids.includes(r.decision)) ?? best ?? own.findLast(r => r.edited);
  }

  function review(ctx, info, text, reviewer) {
    const verdict = verdictOf(text);
    if (!verdict || !info || !Object.hasOwn(REVIEWERS, info.agent)) return;
    const target = reviewTarget(ctx, info.text, reviewer);
    if (target) outcome(target.decision, { reviewer: verdict });
    if (reviewer) outcome(reviewer.decision, { reviewer: verdict, reviewed: target?.decision ?? "" });
  }

  function taskOf(agentId) {
    const lowered = String(agentId).toLowerCase();
    const known = proc.tasks.get(agentId);
    const spawned =
      proc.named.findLast(n => lowered === n.base) ??
      proc.named.findLast(n => new RegExp(`^${escaped(n.base)}-\\d+$`).test(lowered));
    if (!known && !spawned) return undefined;
    return {
      agent: known?.agent ?? spawned?.agent,
      text: [known?.text, spawned?.text].filter(Boolean).join("\n"),
    };
  }

  /** Outcomes and retry lines for task jobs that settled, from any source: a wait result or an async-result message. */
  function settle(ctx, jobs) {
    const lines = [];
    for (const job of jobs) {
      const key = `${job.agentId}:${job.status}`;
      if (proc.settled.has(key)) continue;
      proc.settled.add(key);
      const task = taskOf(job.agentId);
      const agent = task?.agent ?? /<task-result[^>]*\sagent="([^"]*)"/.exec(job.text)?.[1] ?? "";
      const record = byAgent(job.agentId);
      review(ctx, { agent, text: task?.text ?? "" }, job.text, record);
      if (!record) continue;
      const attr = /<task-result[^>]*\sstatus="([^"]*)"/.exec(job.text)?.[1] ?? "completed";
      const aborted = job.status === "cancelled" || attr === "aborted";
      const reason = aborted ? "aborted" : job.status === "completed" && attr === "completed" ? "" : `exit ${job.exitCode || 1}`;
      outcome(record.decision, {
        ...failureSignals(reason, job.exitCode ?? 0, aborted),
        duration_ms: job.durationMs ?? 0,
        ...(job.model ? { model: job.model } : {}),
      });
      if (reason) {
        const line = retryLine(record, reason);
        if (line) lines.push(line);
      } else openWindow(record);
    }
    return lines;
  }

  async function classify(callId, ctx) {
    const eligible = [...items.entries()]
      .filter(([key, item]) => key.startsWith(`${callId}:`) && config.agents.includes(item.agent) && !explicitModel(item) && !item.retryOf)
      .map(([key, item]) => ({ index: Number(key.slice(callId.length + 1)), item }));
    const model = ctx.models.resolve(config.classifier);
    if (!model) throw new Error(`classifier ${config.classifier} resolves to no model`);
    const user = `<assignments>${JSON.stringify({
      context: cap(eligible[0]?.item.shared),
      items: eligible.map(({ index, item }) => ({
        index,
        agent: item.agent,
        task: cap(item.task),
        solutionSpace: cap(item.solutionSpace),
      })),
    })}</assignments>`;
    const started = Date.now();
    const budget = config.classifier_timeout_ms ?? CLASSIFIER_TIMEOUT_MS;
    const request = new AbortController();
    const complete = state.deps?.complete ?? deps.complete;
    const message = await withTimeout(
      complete(
        model,
        { systemPrompt: [config.prompt], messages: [{ role: "user", content: user, timestamp: started }] },
        {
          apiKey: ctx.modelRegistry.resolver(model, ctx.sessionManager.getSessionId()),
          // The gateway rejects the "minimal" effort that completeSimple sends when none is set.
          reasoning: "low",
          maxTokens: CLASSIFIER_MAX_TOKENS,
          signal: request.signal,
        },
      ),
      budget,
      "classifier",
      () => request.abort(),
    );
    if (message.stopReason === "error" || message.stopReason === "aborted") {
      throw new Error(`classifier ${message.stopReason}: ${message.errorMessage ?? ""}`.trim());
    }
    const batch = {
      model: `${model.provider}/${model.id}`,
      prompt: `${config.prompt}\n\n${user}`,
      reply: textOf(message),
      stop_reason: message.stopReason ?? "",
      output_tokens: message.usage?.output ?? null,
      latency_ms: Date.now() - started,
      byIndex: new Map(),
      error: "",
    };
    try {
      batch.byIndex = parseFacts(batch.reply);
    } catch (err) {
      batch.error = `classifier reply unreadable (stop ${batch.stop_reason || "unknown"}): ${err?.message ?? err}`;
    }
    return batch;
  }

  /** The models that wrote what a review item names: this agent's routed children whose name, decision or
   * edited paths the item mentions, plus this agent's own model when it edited those paths. An item naming
   * no child and no file reviews this agent's whole diff: every edited child, plus this agent if it edited.
   * Unknown when nothing matches or a matched author's model is unknown, so the reviewer falls back to the default. */
  function authorsOf(ctx, item) {
    const text = [item?.shared, item?.task].filter(Boolean).join("\n");
    const lowered = text.toLowerCase();
    const cwd = ctx.cwd ?? process.cwd();
    const named = p => text.includes(p) || text.includes(relative(cwd, p));
    const mentions = n => Boolean(n) && new RegExp(`(?<![\\w~-])${escaped(n.toLowerCase())}(?![\\w~-])`).test(lowered);
    const self = ctx.agent.id ?? "";
    const children = proc.records.filter(r => r.parent === self && r.edited && !Object.hasOwn(REVIEWERS, r.agent));
    const own = [...(proc.edits.get(self) ?? [])];
    const byText = children.filter(
      r => text.includes(r.decision) || mentions(r.name) || mentions(r.agentId) || [...r.paths].some(named),
    );
    const paths = new Set(byText.flatMap(r => [...r.paths]));
    const ownNamed = own.some(p => paths.has(p) || named(p));
    const whole = byText.length === 0 && !ownNamed && !FILE_REF.test(text);
    const matched = whole ? children : byText;
    const selfWrote = whole ? own.length > 0 : ownNamed;
    if ((matched.length === 0 && !selfWrote) || matched.some(r => !r.model) || (selfWrote && !ctx.model)) return [];
    const models = matched.map(r => r.model);
    if (selfWrote) models.push(`${ctx.model.provider}/${ctx.model.id}`);
    return [...new Set(models)];
  }

  function classified(callId, ctx) {
    if (!batches.has(callId)) {
      const pending = classify(callId, ctx);
      pending.catch(() => {});
      batches.set(callId, pending);
    }
    return batches.get(callId);
  }

  /** Draws the model: `place` is a given tier and its arms, or facts for `paddock route pick` to place. */
  async function pick(seed, place) {
    if (place.arms?.length === 0) throw new Error(`tier ${place.tier} has no models`);
    const out = await run(paddock, ["route", "pick"], JSON.stringify({ intervention: config.intervention, seed, ...place }), config.timeout_ms);
    if (out === null) throw new Error("paddock route pick failed");
    const picked = JSON.parse(out);
    const arms = place.arms ?? (picked.tier === REVIEW_TIER ? config.fixed?.reviewer : config.tiers[picked.tier]) ?? [];
    if (!arms.includes(picked.model)) throw new Error(`route pick returned ${picked.model}, not one of the arms`);
    return picked;
  }

  const hooks = bindHooks(ROUTE_HOOKS, {
    tool_call: event => {
      if (event.toolName !== "task") return;
      try {
        taskItems(event.input).forEach((item, index) => {
          const name = typeof item.name === "string" ? item.name : "";
          proc.named.push({
            base: sanitized(name),
            agent: item.agent ?? "task",
            text: [item.shared, item.task].filter(Boolean).join("\n"),
          });
          items.set(`${event.toolCallId}:${index}`, {
            agent: item.agent ?? "task",
            name,
            task: item.task,
            solutionSpace: item.solutionSpace,
            shared: item.shared,
            model: item.model,
            retryOf: retries.get(name),
          });
        });
      } catch {}
    },

    before_subagent_spawn: async (event, ctx) => {
      const reviewer = Object.hasOwn(REVIEWERS, event.agent) && (config.fixed?.reviewer ?? []).length > 0;
      const fixed = !reviewer && !config.agents.includes(event.agent) && Object.hasOwn(config.fixed ?? {}, event.agent);
      if (!paddock || event.invocationKind !== "task" || !(reviewer || fixed || config.agents.includes(event.agent))) return;
      const callId = event.parentToolCallId;
      if (!callId) return;
      const index = event.itemIndex ?? 0;
    const item = items.get(`${callId}:${index}`);
    if (item && explicitModel(item)) return;

    const id = randomBytes(8).toString("hex");
    const spawnKey = event.spawnKey ?? `${callId}:${index}`;
    const links = { tool_call_id: callId, parent_tool_call_id: callId, item_index: index, spawn_key: spawnKey };
    const input = {
      task: item?.task ?? "",
      solutionSpace: item?.solutionSpace ?? "",
      context: item?.shared ?? "",
      name: item?.name ?? "",
      agent: event.agent,
    };
    const base = {
      id,
      kind: "route",
      intervention: config.intervention,
      version: config.version,
      agent: { kind: ctx.agent.kind, id: ctx.agent.id ?? "", name: ctx.agent.name ?? "main" },
      input,
      links,
    };
    let classifier;
    let tier = "";
    const track = model => {
      proc.records.push({
        decision: id,
        tier,
        model,
        agent: event.agent,
        name: item?.name ?? "",
        callId,
        index,
        spawnKey,
        parent: ctx.agent.id ?? "",
        task: normalized(item?.task),
        agentId: "",
        edited: false,
        paths: new Set(),
        seen: new Set(),
        window: null,
        graded: false,
      });
      if (item?.retryOf && failed.has(item.retryOf.decision)) {
        outcome(item.retryOf.decision, { rejected_by: id });
      }
    };
    try {
      if (!item && !fixed && !reviewer) throw new Error("task text was not seen");
      let place;
      let basis;
      if (reviewer) {
        place = { facts: { review: true, security: false, design: false, code: false, mutates: false, confidence: 1 } };
      } else if (fixed) {
        place = { tier: `fixed:${event.agent}`, arms: config.fixed[event.agent] };
        basis = `fixed arms for ${event.agent}`;
      } else if (item.retryOf) {
        const up = item.retryOf.tier ? Math.min(config.order.indexOf(item.retryOf.tier) + 1, config.order.length - 1) : config.order.indexOf("standard");
        place = { tier: config.order[up], arms: config.tiers[config.order[up]] ?? [] };
        basis = `retry of ${item.retryOf.name}, one tier above ${item.retryOf.tier || "the default model"}`;
        links.retry_of = item.retryOf.decision;
      } else {
        const batch = await classified(callId, ctx);
        const facts = batch.byIndex.get(index);
        classifier = {
          model: batch.model,
          prompt: batch.prompt,
          reply: batch.reply,
          stop_reason: batch.stop_reason,
          output_tokens: batch.output_tokens,
          latency_ms: batch.latency_ms,
          facts: facts ?? null,
        };
        if (batch.error) throw new Error(batch.error);
        if (!facts) throw new Error("classifier reply has no facts for this item");
        place = { facts };
      }
      if (place.facts) {
        const authors = place.facts.review ? authorsOf(ctx, item) : [];
        Object.assign(place, { floor: config.floor, tiers: config.tiers, reviewers: config.fixed?.reviewer ?? [], authors });
      }
      const picked = await pick(spawnKey, place);
      tier = picked.tier;
      basis ??= picked.basis;
      log({
        ...base,
        variant: picked.model,
        classifier,
        action: { model: picked.model, tier, policy: picked.policy, stats: picked.stats, basis },
      });
      track(picked.model);
      const where = tier.startsWith("fixed:") ? `to ${picked.model}` : `to the ${tier} tier`;
      return { model: picked.model, note: `Routed ${where} by ${picked.policy} pick (${basis}).` };
    } catch (err) {
      log({
        ...base,
        variant: "",
        classifier,
        action: { model: "", fail_open: true, reason: String(err?.message ?? err) },
      });
      track("");
    }
    },

    tool_result: (event, ctx) => {
      try {
        if (ctx.agent.kind === "sub") {
          if (event.toolName === "yield" && event.details?.status) state.yieldStatus = event.details.status;
          watchChild(ctx, event);
        }
        const edited = changedPaths(event, ctx.cwd ?? process.cwd());
        if (edited.length > 0) {
          const self = ctx.agent.id ?? "";
          if (!proc.edits.has(self)) proc.edits.set(self, new Set());
          for (const p of edited) proc.edits.get(self).add(p);
        }
        watchParent(ctx, event);
        if (event.toolName !== "task") {
          const lines = settle(ctx, settledJobs(event.details));
          return lines.length > 0 ? { additionalContext: lines.join("\n") } : undefined;
        }
        const lines = [];
        for (const row of event.details?.progress ?? []) {
          if (!row?.id) continue;
          proc.tasks.set(row.id, { agent: row.agent, text: row.assignment ?? row.task ?? "" });
        const record = bySlot(event.toolCallId, row.index);
        if (record) record.agentId = row.id;
      }
      for (const result of event.details?.results ?? []) {
        if (typeof result?.exitCode !== "number") continue;
        const record = bySlot(event.toolCallId, result.index) ?? byAgent(result.id);
        const yielded = result.extractedToolData?.yield?.at(-1)?.status ?? "";
        if (Object.hasOwn(REVIEWERS, result.agent)) {
          review(ctx, { agent: result.agent, text: result.assignment ?? result.task ?? "" }, result.output, record);
        }
        if (!record) continue;
        record.agentId = result.id;
        const reason = failureOf({
          exitCode: result.exitCode,
          aborted: Boolean(result.aborted),
          retryFailure: Boolean(result.retryFailure),
          yieldStatus: yielded,
        });
        outcome(record.decision, {
          ...failureSignals(reason, result.exitCode, Boolean(result.aborted)),
          ...(result.retryFailure ? { retry_failure: true, retry_error: String(result.retryFailure.errorMessage ?? "") } : {}),
          ...(yielded ? { yield_status: yielded } : {}),
          cost_usd: result.usage?.cost?.total ?? 0,
          tokens: result.tokens ?? 0,
          requests: result.requests ?? 0,
          duration_ms: result.durationMs ?? 0,
          model: result.resolvedModel ?? record.model,
        });
        if (reason) {
          const line = retryLine(record, reason);
          if (line) lines.push(line);
        } else openWindow(record);
      }
      if (lines.length > 0) return { additionalContext: lines.join("\n") };
    } catch {}
    },

    message_end: (event, ctx) => {
      const message = event.message;
      if (message?.role === "assistant") {
        try {
          tick(ctx);
        } catch {}
        return;
      }
      if (message?.role !== "custom" || message.customType !== "async-result") return;
      try {
        const text = typeof message.content === "string" ? message.content : textOf(message);
        const jobs = (message.details?.jobs ?? []).filter(job => job?.type === "task" && job.agentId);
        const lines = settle(
          ctx,
          jobs.map(job => ({
            agentId: job.agentId,
            status: job.status,
            exitCode: job.exitCode,
            durationMs: job.durationMs ?? 0,
            model: "",
            text: jobText(text, job, jobs),
          })),
        );
        if (lines.length > 0) {
          pi.sendMessage({ customType: "paddock-route", content: lines.join("\n"), display: false }, { deliverAs: "aside" });
        }
      } catch {}
    },

    agent_start: (_event, ctx) => {
      if (ctx.agent.kind === "sub" && !state.startedAt) state.startedAt = Date.now();
    },

    agent_end: (event, ctx) => {
      if (ctx.agent.kind !== "sub" || event.willContinue || event.awaitingAsyncWork) return;
      try {
        const record = claim(ctx);
        if (!record) return;
        const total = sumUsage(event.messages);
        const exitCode = total.stopReason === "error" ? 1 : 0;
        const aborted = total.stopReason === "aborted";
        const reason = failureOf({ exitCode, aborted, yieldStatus: state.yieldStatus });
        outcome(record.decision, {
          ...failureSignals(reason, exitCode, aborted),
          ...(state.yieldStatus ? { yield_status: state.yieldStatus } : {}),
          ...(state.tests ? { tests: state.tests } : {}),
          cost_usd: total.cost,
          tokens: total.tokens,
          requests: total.requests,
          duration_ms: state.startedAt ? Date.now() - state.startedAt : 0,
          model: total.model || record.model,
        });
      } catch {}
    },
  });
  function find(ctx, query) {
    const known = new Map(decisions);
    for (const entry of ctx.sessionManager.getBranch?.() ?? []) {
      const data = entry?.customType === "paddock.decision" ? entry.data : null;
      if (data?.kind === "route" && !known.has(data.id)) known.set(data.id, data);
    }
    const list = [...known.values()].filter(d => d.action?.model);
    if (!query) return list.at(-1);
    const wanted = query.toLowerCase();
    return (
      list.findLast(d => d.id === query) ??
      list.findLast(d => [d.input?.name, d.links?.spawn_key].some(n => typeof n === "string" && n.toLowerCase() === wanted))
    );
  }

  const commands = bindCommands(ROUTE_COMMANDS, {
    route: async (args, ctx) => {
      const [verb, ...rest] = args.trim().split(/\s+/);
      const query = rest.join(" ");
      if (verb !== "reject" && verb !== "accept") {
        ctx.ui.notify("usage: /route reject|accept [decision id or agent name]", "error");
        return;
      }
      const decision = find(ctx, query);
      if (!decision) {
        ctx.ui.notify(query ? `no routed decision matches ${query}` : "no routed decision yet", "error");
        return;
      }
      outcome(decision.id, { manual: verb });
      ctx.ui.notify(`marked ${decision.id} ${verb === "reject" ? "rejected" : "accepted"}`, "info");
    },
  });

  return { hooks, commands };
}
