// Written by paddock; shared hot-reload helper and hook lists for omp extensions.
// @ts-nocheck

import { readFileSync, statSync } from "node:fs";

export const GUARD_HOOKS = [
  "session_start",
  "turn_start",
  "session_shutdown",
  "tool_call",
  "tool_result",
  "message_end",
  "input",
  "user_bash",
];

export const ROUTE_HOOKS = [
  "tool_call",
  "before_subagent_spawn",
  "tool_result",
  "message_end",
  "agent_start",
  "agent_end",
];

export const ROUTE_COMMANDS = {
  route: "Label a routed subagent: /route reject|accept [decision id or agent name]",
};

export function createGuardState() {
  return {
    turn: 0,
    decided: false,
    spills: 0,
    watches: [],
    pendingBlocks: [],
    warned: new Set(),
    timeouts: new Map(),
    handoffs: new Set(),
    jobs: new Map(),
    nudged: false,
    bang: null,
  };
}

export function createRouteShared() {
  return { records: [], tasks: new Map(), named: [], settled: new Set() };
}

export function createRouteState(shared) {
  return {
    shared,
    items: new Map(),
    batches: new Map(),
    retries: new Map(),
    failed: new Set(),
    decisions: new Map(),
    mine: undefined,
    tests: null,
    yieldStatus: "",
    startedAt: 0,
  };
}

export function bindHooks(declared, handlers) {
  const allowed = new Set(declared);
  for (const name of Object.keys(handlers)) {
    if (!allowed.has(name)) throw new Error(`unregistered hook: ${name}`);
  }
  return handlers;
}

export function bindCommands(declared, handlers) {
  const allowed = new Set(Object.keys(declared));
  for (const name of Object.keys(handlers)) {
    if (!allowed.has(name)) throw new Error(`unregistered command: ${name}`);
  }
  return handlers;
}

function stampOf(path) {
  const st = statSync(path, { bigint: true });
  return `${st.mtimeNs}:${st.ino}:${st.size}`;
}

/**
 * Stable extension loader that registers hooks and commands once on omp's `pi` and hot-reloads
 * `implPath` and `configPath` on demand (at most once per `checkIntervalMs`). State owned by the
 * loader is passed into every impl factory so in-flight sessions survive reloads. Any import, parse
 * or init failure keeps the previous impl running and logs once per broken stamp.
 */
export function createHotLoader({
  name,
  implPath,
  configPath,
  hooks,
  commands = {},
  createState,
  checkIntervalMs = 1000,
  now = () => Date.now(),
  logError = (msg) => console.error(msg),
}) {
  let lastCheck = -Infinity;
  let activeMod = null;
  let activeConfig = null;
  let activeImplStamp = "";
  let activeConfigStamp = "";
  let generation = 0;
  let failedKey = "";
  let inflight = null;

  function logOnce(key, err) {
    if (failedKey === key) return;
    failedKey = key;
    const action = activeMod ? "reload failed, keeping previous impl" : "load failed";
    logError(`${name}: ${action}: ${err?.message ?? err}`);
  }

  function buildInstance(mod, config, binding) {
    const factory = mod?.create ?? mod?.default;
    if (typeof factory !== "function") throw new Error("impl exports no create function");
    const instance = factory(binding.pi, config, binding.state);
    if (!instance || typeof instance !== "object" || !instance.hooks || typeof instance.hooks !== "object") {
      throw new Error("impl create must return { hooks }");
    }
    bindHooks(hooks, instance.hooks);
    if (instance.commands) bindCommands(commands, instance.commands);
    return instance;
  }

  function syncBinding(binding) {
    if (!activeMod || binding.gen === generation) return;
    try {
      binding.instance = buildInstance(activeMod, activeConfig, binding);
      binding.gen = generation;
    } catch (err) {
      logOnce(`bind:${generation}:${activeImplStamp}|${activeConfigStamp}`, err);
    }
  }

  function refresh(binding) {
    if (inflight) return inflight;
    const ts = now();
    if (ts - lastCheck < checkIntervalMs) return null;
    lastCheck = ts;

    let nextImplStamp;
    let nextConfigStamp;
    try {
      nextImplStamp = stampOf(implPath);
      nextConfigStamp = stampOf(configPath);
    } catch (err) {
      logOnce(`stat:${err?.code ?? err?.message ?? err}`, err);
      return null;
    }

    const implChanged = !activeMod || nextImplStamp !== activeImplStamp;
    const configChanged = activeConfig === null || nextConfigStamp !== activeConfigStamp;
    if (!implChanged && !configChanged) return null;
    const key = `${nextImplStamp}|${nextConfigStamp}`;
    if (key === failedKey) return null;

    if (!implChanged) {
      try {
        const nextConfig = JSON.parse(readFileSync(configPath, "utf8"));
        const nextInstance = buildInstance(activeMod, nextConfig, binding);
        activeConfig = nextConfig;
        activeConfigStamp = nextConfigStamp;
        generation++;
        failedKey = "";
        binding.instance = nextInstance;
        binding.gen = generation;
      } catch (err) {
        logOnce(key, err);
      }
      return null;
    }

    inflight = (async () => {
      try {
        // Raw path (not file:// URL): Bun strips query strings from file:// URLs when caching modules.
        const mod = await import(`${implPath}?v=${encodeURIComponent(nextImplStamp)}`);
        const nextConfig = configChanged ? JSON.parse(readFileSync(configPath, "utf8")) : activeConfig;
        const nextInstance = buildInstance(mod, nextConfig, binding);
        activeMod = mod;
        activeConfig = nextConfig;
        activeImplStamp = nextImplStamp;
        activeConfigStamp = nextConfigStamp;
        generation++;
        failedKey = "";
        binding.instance = nextInstance;
        binding.gen = generation;
      } catch (err) {
        logOnce(key, err);
      } finally {
        inflight = null;
      }
    })();
    return inflight;
  }

  function dispatch(binding, invoke) {
    const pending = refresh(binding);
    if (pending) {
      return pending.then(() => {
        syncBinding(binding);
        return invoke(binding.instance);
      });
    }
    syncBinding(binding);
    return invoke(binding.instance);
  }

  return function mount(pi) {
    const binding = { pi, state: createState(), instance: null, gen: -1 };
    for (const hook of hooks) {
      pi.on(hook, (event, ctx) => dispatch(binding, (inst) => inst?.hooks?.[hook]?.(event, ctx)));
    }
    for (const [cmd, description] of Object.entries(commands)) {
      pi.registerCommand(cmd, {
        description,
        handler: (args, ctx) => dispatch(binding, (inst) => inst?.commands?.[cmd]?.(args, ctx)),
      });
    }
    const ready = refresh(binding);
    if (ready) ready.catch(() => {});
  };
}
