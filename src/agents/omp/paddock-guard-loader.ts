// Written by paddock; stable loader for hot-reloaded paddock-guard.
// @ts-nocheck

import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { GUARD_HOOKS, createGuardState, createHotLoader } from "../paddock/paddock-reload.ts";

const dir = resolve(dirname(fileURLToPath(import.meta.url)), "..", "paddock");

export default createHotLoader({
  name: "paddock-guard",
  implPath: resolve(dir, "guard.impl.ts"),
  configPath: resolve(dir, "guard.json"),
  hooks: GUARD_HOOKS,
  createState: createGuardState,
});
