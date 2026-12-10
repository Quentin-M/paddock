// Written by paddock; stable loader for hot-reloaded paddock-route.
// @ts-nocheck

import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import {
  ROUTE_COMMANDS,
  ROUTE_HOOKS,
  createHotLoader,
  createRouteShared,
  createRouteState,
} from "../paddock/paddock-reload.ts";

const dir = resolve(dirname(fileURLToPath(import.meta.url)), "..", "paddock");
const shared = createRouteShared();

// omp resolves @oh-my-pi/pi-ai when loading the entry extension, not inside dynamically imported impls.
const piAi = import("@oh-my-pi/pi-ai").catch((err) => ({ err }));
const deps = {
  complete: async (model, context, options) => {
    const mod = await piAi;
    if (mod?.err) throw mod.err;
    return mod.completeSimple(model, context, options);
  },
};

export default createHotLoader({
  name: "paddock-route",
  implPath: resolve(dir, "route.impl.ts"),
  configPath: resolve(dir, "route.json"),
  hooks: ROUTE_HOOKS,
  commands: ROUTE_COMMANDS,
  createState: () => ({ ...createRouteState(shared), deps }),
});
