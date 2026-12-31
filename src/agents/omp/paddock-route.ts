// Written by paddock at every launch; edits are lost.
// Route: a task spawn runs on the cheapest tier that fits, and each tier is one model. A classifier on
// the router role answers facts about the call's items in one request, `paddock route place` puts each in
// a tier, and the child's and the parent's hooks write the outcome next to the decision in the session
// transcript. Reviewers, fixed kinds and retries take their model from the config. Any failure leaves
// omp's model.
// @ts-nocheck

import { execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { readFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { ROUTE_HOOKS, bindHooks, commandRunner, createRouteShared, createRouteState } from "./paddock-reload.ts";
const TEXT_CAP = 4000;
const CLASSIFIER_TIMEOUT_MS = 30000;
const CLASSIFIER_MAX_TOKENS = 8192;
const RETRY_NAME = /^(.+)~(\d+)$/;
const FACTS = ["review", "security", "design", "code", "mutates", "critical", "open"];
const REVIEW_TIER = "fixed:reviewer";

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

/** Whether an editing call (edit, write, ast_edit, or a bash/eval run that changed files) wrote a file. */
function wroteFiles(event) {
  if (event.isError) return false;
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
  return raw.some(p => typeof p === "string" && p !== "" && !p.includes("://"));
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

/** Everything the classifier reads about a task. */
const briefOf = item => JSON.stringify([item?.task, item?.solutionSpace, item?.shared].map(normalized));

function promptOf(ctx) {
  for (const entry of ctx.sessionManager.getBranch?.() ?? []) {
    const message = entry?.type === "message" ? entry.message : undefined;
    if (message?.role !== "user") continue;
    if (typeof message.content === "string") return normalized(message.content);
    return normalized((message.content ?? []).map(part => part?.text ?? "").join(""));
  }
  return "";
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

// One agent, one task: a finished subagent takes no more messages, and a running one takes no new
// task. Reused agents resend their whole context for work that shares none of it. This lives here
// because running sessions hot-reload this file.
// The provider's short prompt-cache lifetime: waking an agent idle longer pays for its context again.
const COLD_MS = 5 * 60_000;
// Subagents spawned before the rule keep the one they were briefed under.
const ENFORCE_FROM = Date.parse("2026-12-29T21:59:00Z");
const JUDGE_MODEL = "@judge";
const JUDGE_TIMEOUT_MS = 10_000;
const PROMPT = `A subagent was started with a BRIEF. While it works, someone sends it a MESSAGE.
Answer NEW if the message asks it to take on a deliverable the brief does not cover: another pull request, bug, component or topic, or extra work to do after or besides the brief.
Answer SAME if the message corrects, narrows or answers questions about the brief's own work, brings review findings on it, shares information, asks for status, or tells it to stop.
Reply with one word: SAME or NEW.`;

// `agent://<id>` is a message; `agent://<id>/model` and `/effort` are settings.
const MESSAGE_PATH = /^agent:\/\/([A-Za-z0-9_.-]+)$/;
const BASH_MESSAGE = />\s*["']?agent:\/\/([A-Za-z0-9_.-]+)(?![\w./-])/g;

function messages(toolName, input) {
  if (toolName === "write") {
    const id = MESSAGE_PATH.exec(input?.path ?? "")?.[1];
    return id ? [{ id, text: String(input.content ?? "") }] : [];
  }
  if (toolName !== "bash") return [];
  const command = String(input?.command ?? "");
  return Array.from(command.matchAll(BASH_MESSAGE), (match) => ({ id: match[1], text: command }));
}

// A subagent's transcript sits beside its siblings', in the folder named after the main session.
async function readAgent(ctx, id) {
  const session = ctx.sessionManager.getSessionFile();
  if (!session) return undefined;
  const folder = ctx.agent?.kind === "sub" ? dirname(session) : session.replace(/\.jsonl$/, "");
  let transcript;
  try {
    transcript = await readFile(join(folder, `${id}.jsonl`), "utf8");
  } catch (error) {
    if (error.code === "ENOENT") return undefined;
    throw error;
  }
  let brief = "";
  let spawned = 0;
  let last;
  for (const line of transcript.split("\n")) {
    if (line.startsWith('{"type":"session_init"')) {
      const init = JSON.parse(line);
      brief = init.task ?? "";
      spawned = Date.parse(init.timestamp);
    } else if (line.startsWith('{"type":"message"')) last = line;
  }
  if (!(spawned >= ENFORCE_FROM)) return undefined;
  const entry = last ? JSON.parse(last) : undefined;
  return { brief, finished: isFinal(entry?.message), cold: isCold(entry?.message, Date.parse(entry?.timestamp)) };
}

// A run that stopped, not one waiting on a long tool call, and past the cache lifetime.
function isCold(message, at) {
  const stopped = isFinal(message) || message?.stopReason === "error" || message?.stopReason === "aborted";
  return stopped && Date.now() - at >= COLD_MS;
}

// A run that was aborted or errored delivered nothing, so it may still be resumed.
function isFinal(message) {
  if (message?.role === "toolResult") return message.toolName === "yield";
  return message?.role === "assistant" && message.stopReason === "stop";
}

async function isNewTask(ctx, brief, text, complete) {
  const model = ctx.models.resolve(JUDGE_MODEL);
  if (!model) throw new Error(`${JUDGE_MODEL} resolves to no model`);
  const content = `<brief>${brief}</brief>\n<message>${text}</message>`;
  const reply = await complete(
    model,
    { systemPrompt: [PROMPT], messages: [{ role: "user", content, timestamp: Date.now() }] },
    {
      apiKey: ctx.modelRegistry.resolver(model, ctx.sessionManager.getSessionId()),
      // The gateway rejects the "minimal" effort that completeSimple sends when none is set.
      reasoning: "low",
      maxTokens: 2000,
      signal: AbortSignal.timeout(JUDGE_TIMEOUT_MS),
    },
  );
  const verdict = reply.content
    .filter((part) => part.type === "text")
    .map((part) => part.text)
    .join("")
    .trim()
    .toUpperCase();
  if (verdict.startsWith("SAME")) return false;
  if (verdict.startsWith("NEW")) return true;
  throw new Error(`judge replied ${JSON.stringify(verdict.slice(0, 80))} (${reply.stopReason}) ${reply.errorMessage ?? ""}`);
}

async function refusal(ctx, { id, text }, complete) {
  if (id === "all") return "[paddock: a broadcast reaches agents on unrelated tasks. Message each one by its id.]";
  const agent = await readAgent(ctx, id);
  if (!agent) return undefined;
  const fresh = `Spawn a fresh agent with a standalone brief and point it at history://${id}.`;
  if (agent.finished) return `[paddock: ${id} already delivered its result and takes no more messages. ${fresh}]`;
  if (agent.cold) return `[paddock: ${id} stopped over 5 minutes ago and its context is cold. ${fresh}]`;
  try {
    if (!(await isNewTask(ctx, agent.brief, text, complete))) return undefined;
  } catch (error) {
    return `[paddock: could not check that this message stays within ${id}'s task (${error.message}), so it was not sent. Retry, or stop ${id} with write proc://${id}/kill.]`;
  }
  return `[paddock: this asks ${id} for work outside its brief. One agent, one task. ${fresh}]`;
}

export function create(pi, config, state = createRouteState(shared)) {
  const paddock = config.paddock ?? "";
  const proc = state.shared;
  const { items, batches, retries } = state;

  const log = data => pi.appendEntry("paddock.decision", { v: 1, ...data });
  const outcome = (decision, signals) => pi.appendEntry("paddock.outcome", { v: 1, decision, kind: "route", signals });

  const bySlot = (callId, index) => proc.records.findLast(r => r.callId === callId && r.index === index);
  const byAgent = id => (id ? proc.records.findLast(r => r.agentId === id) : undefined);

  function watchChild(ctx, event) {
    const record = claim(ctx);
    if (!record) return;
    if (wroteFiles(event) || (Object.hasOwn(EDIT_TOOLS, event.toolName) && !event.isError)) {
      record.edited = true;
      state.tests = null;
    }
    if (event.toolName === "bash" && record.edited) {
      const command = String(event.input?.command ?? "");
      if (commandRunner(command) !== null) state.tests = checkOf(event, command);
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

  function retryName(name) {
    const prior = RETRY_NAME.exec(name);
    return `${prior ? prior[1] : name}~${prior ? Number(prior[2]) + 1 : 2}`;
  }

  /** Whether a retry carries a new brief: the same brief again is a step up, a new one is new work to route. */
  const rebriefed = item => Boolean(item.retryOf?.tier) && !item.retryOf.providerFailed && briefOf(item) !== item.retryOf.brief;

  /** Opens a settled task's retry name. Returns the line that offers it when the task failed; finished
   * work can still be wrong, and only the parent can tell. */
  function settled(record, reason, providerFailed = record.providerFailed) {
    if (record.tier.startsWith("fixed:")) return "";
    const name = record.name || record.agentId;
    const next = retryName(name);
    retries.set(next, { decision: record.decision, tier: record.tier, name, brief: record.brief, providerFailed: Boolean(reason && providerFailed) });
    if (!reason) return "";
    if (providerFailed) return `task ${name} failed (${reason}); the provider failed, not the work: retry it as name ${next} to run it on the same tier.`;
    return `task ${name} failed (${reason}); retry it as name ${next} to run it one tier up.`;
  }

  /** Outcomes and retry lines for task jobs that settled, from any source: a wait result or an async-result message. */
  function settle(jobs) {
    const lines = [];
    for (const job of jobs) {
      const key = `${job.agentId}:${job.status}`;
      if (proc.settled.has(key)) continue;
      proc.settled.add(key);
      const record = byAgent(job.agentId);
      if (!record) continue;
      const attr = /<task-result[^>]*\sstatus="([^"]*)"/.exec(job.text)?.[1] ?? "completed";
      const aborted = job.status === "cancelled" || attr === "aborted";
      const reason = aborted ? "aborted" : job.status === "completed" && attr === "completed" ? "" : `exit ${job.exitCode || 1}`;
      outcome(record.decision, {
        ...failureSignals(reason, job.exitCode ?? 0, aborted),
        duration_ms: job.durationMs ?? 0,
        ...(job.model ? { model: job.model } : {}),
      });
      const line = settled(record, reason);
      if (line) lines.push(line);
    }
    return lines;
  }

  async function classify(callId, ctx) {
    const eligible = [...items.entries()]
      .filter(([key, item]) => key.startsWith(`${callId}:`) && config.agents.includes(item.agent) && !explicitModel(item) && (!item.retryOf || rebriefed(item)))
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

  function classified(callId, ctx) {
    if (!batches.has(callId)) {
      const pending = classify(callId, ctx);
      pending.catch(() => {});
      batches.set(callId, pending);
    }
    return batches.get(callId);
  }

  /** The tier and model `paddock route place` gives a classified spawn's facts. */
  async function place(facts) {
    const reviewer = config.fixed?.reviewer ?? "";
    const input = JSON.stringify({ facts, floor: config.floor, tiers: config.tiers, reviewer });
    const out = await run(paddock, ["route", "place"], input, config.timeout_ms);
    if (out === null) throw new Error("paddock route place failed");
    const placed = JSON.parse(out);
    const model = placed.tier === REVIEW_TIER ? reviewer : config.tiers[placed.tier];
    if (!placed.model || placed.model !== model) {
      throw new Error(`route place returned ${placed.model}, not the model of tier ${placed.tier}`);
    }
    return placed;
  }

  const hooks = bindHooks(ROUTE_HOOKS, {
    tool_call: async (event, ctx) => {
      if (event.toolName !== "task") {
        const complete = state.deps?.complete ?? deps.complete;
        for (const message of messages(event.toolName, event.input)) {
          const reason = await refusal(ctx, message, complete);
          if (reason) return { block: true, reason };
        }
        return;
      }
      try {
        taskItems(event.input).forEach((item, index) => {
          const name = typeof item.name === "string" ? item.name : "";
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
      const classifiable = config.agents.includes(event.agent);
      const kind =
        Object.hasOwn(REVIEWERS, event.agent) && config.fixed?.reviewer
          ? "reviewer"
          : !classifiable && Object.hasOwn(config.fixed ?? {}, event.agent)
            ? event.agent
            : "";
      if (!paddock || event.invocationKind !== "task" || !(kind || classifiable)) return;
      const callId = event.parentToolCallId;
      if (!callId) return;
      const index = event.itemIndex ?? 0;
      const item = items.get(`${callId}:${index}`);
      if (item && explicitModel(item)) return;

      const id = randomBytes(8).toString("hex");
      const spawnKey = event.spawnKey ?? `${callId}:${index}`;
      const links = { tool_call_id: callId, parent_tool_call_id: callId, item_index: index, spawn_key: spawnKey };
      const base = {
        id,
        kind: "route",
        intervention: config.intervention,
        version: config.version,
        agent: { kind: ctx.agent.kind, id: ctx.agent.id ?? "", name: ctx.agent.name ?? "main" },
        input: {
          task: item?.task ?? "",
          solutionSpace: item?.solutionSpace ?? "",
          context: item?.shared ?? "",
          name: item?.name ?? "",
          agent: event.agent,
        },
        links,
      };
      let classifier;
      const track = (tier, model) => {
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
          brief: briefOf(item),
          agentId: "",
          edited: false,
        });
        if (item?.retryOf && !item.retryOf.providerFailed) {
          outcome(item.retryOf.decision, { rejected_by: id });
        }
      };
      try {
        let placed;
        if (kind) {
          placed = { tier: `fixed:${kind}`, model: config.fixed[kind], basis: `fixed model for ${kind}` };
        } else if (!item) {
          throw new Error("task text was not seen");
        } else if (item.retryOf && !rebriefed(item)) {
          const { tier: from, name, decision, providerFailed } = item.retryOf;
          const tier = from && providerFailed ? from : config.order[from ? Math.min(config.order.indexOf(from) + 1, config.order.length - 1) : config.order.indexOf("standard")];
          links.retry_of = decision;
          if (!config.tiers[tier]) throw new Error(`tier ${tier} has no model`);
          placed = { tier, model: config.tiers[tier], basis: from && providerFailed ? `retry of ${name}, which the provider failed` : `retry of ${name}, one tier above ${from || "the default model"}` };
        } else {
          if (item.retryOf) links.retry_of = item.retryOf.decision;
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
          placed = await place(item.retryOf ? { ...facts, review: false } : facts);
          if (item.retryOf && placed.tier === "routine" && config.tiers.standard) {
            placed = { tier: "standard", model: config.tiers.standard, basis: `new brief after ${item.retryOf.name}` };
          }
        }
        const { model, tier, basis } = placed;
        log({ ...base, variant: model, classifier, action: { model, tier, basis } });
        track(tier, model);
        const where = tier.startsWith("fixed:") ? `to ${model}` : `to the ${tier} tier`;
        return { model, note: `Routed ${where} (${basis}).` };
      } catch (err) {
        log({ ...base, variant: "", classifier, action: { model: "", fail_open: true, reason: String(err?.message ?? err) } });
        track("", "");
      }
    },

    tool_result: (event, ctx) => {
      try {
        if (ctx.agent.kind === "sub") {
          if (event.toolName === "yield" && event.details?.status) state.yieldStatus = event.details.status;
          watchChild(ctx, event);
        }
        if (event.toolName !== "task") {
          const lines = settle(settledJobs(event.details));
          return lines.length > 0 ? { additionalContext: lines.join("\n") } : undefined;
        }
        const lines = [];
        const names = new Set();
        const offer = row => {
          const item = items.get(`${event.toolCallId}:${row?.index}`);
          if (item?.name && config.agents.includes(item.agent) && !explicitModel(item)) names.add(retryName(item.name));
        };
        event.details?.progress?.forEach(offer);
        for (const row of event.details?.progress ?? []) {
          if (!row?.id) continue;
          const record = bySlot(event.toolCallId, row.index);
          if (record) record.agentId = row.id;
        }
        for (const result of event.details?.results ?? []) {
          if (typeof result?.exitCode !== "number") continue;
          const record = bySlot(event.toolCallId, result.index) ?? byAgent(result.id);
          if (!record) continue;
          record.agentId = result.id;
          const yielded = result.extractedToolData?.yield?.at(-1)?.status ?? "";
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
          const line = settled(record, reason, record.providerFailed || Boolean(result.retryFailure));
          if (line) lines.push(line);
          else offer(result);
        }
        if (names.size > 0) {
          lines.push(`If finished work turns out wrong, redo it under this name: ${[...names].join(", ")}. The same brief runs one model tier up; a new brief is routed again, never to the cheapest tier.`);
        }
        if (lines.length > 0) return { additionalContext: lines.join("\n") };
      } catch {}
    },

    message_end: (event, ctx) => {
      const message = event.message;
      // The receiving side of the same rule, for wakes no tool call of ours sent.
      if (ctx?.agent?.kind === "sub" && message?.role === "custom" && message.customType === "irc:incoming") {
        const entries = ctx.sessionManager.getEntries();
        const init = entries.find(e => e.type === "session_init");
        const last = entries.findLast(e => e.type === "message" && e.message.role === "assistant");
        if (Date.parse(init?.timestamp) >= ENFORCE_FROM && last && isCold(last.message, Date.parse(last.timestamp))) ctx.abort();
        return;
      }
      if (message?.role !== "custom" || message.customType !== "async-result") return;
      try {
        const text = typeof message.content === "string" ? message.content : textOf(message);
        const jobs = (message.details?.jobs ?? []).filter(job => job?.type === "task" && job.agentId);
        const lines = settle(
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
        record.providerFailed = exitCode === 1;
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

  return { hooks };
}
