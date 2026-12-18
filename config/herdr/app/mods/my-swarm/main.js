import { View, div, svg } from "gpui-kit";
import { v_flex, h_flex, ScrollHandle, Scrollbar, TextareaState, Textarea } from "gpui-base";
import { exec, theme, window, props, checking, nextCommand } from "herdr";

const CACHE_KEY = "my-swarm.snap.v3";
const STORE_SYM = Symbol.for("my-swarm.store.v3");
const EVENT_POLL_MS = 3_000;
const HUBS_POLL_MS = 60_000;
const SNAP_POLL_MS = 90_000;
const SNAP_TIMEOUT_MS = 30_000;
const FAST_TIMEOUT_MS = 12_000;
const MAX_MSGS = 120;

function getStore() {
  let store = globalThis[STORE_SYM];
  if (!store) {
    store = {
      seq: 0,
      ts: 0,
      broods: [],
      hubs: [],
      hubHealth: [],
      loading: false,
      hubsLoading: false,
      polling: false,
      error: null,
      lastFetchAt: 0,
      lastHubsAt: 0,
      listeners: new Set(),
      loadedCache: false,
    };
    globalThis[STORE_SYM] = store;
  }
  if (!store.loadedCache) {
    store.loadedCache = true;
    try {
      const raw = localStorage.getItem(CACHE_KEY);
      if (raw) {
        const cached = JSON.parse(raw);
        if (Array.isArray(cached.broods)) store.broods = cached.broods;
        if (Array.isArray(cached.hubs)) store.hubs = cached.hubs;
        if (Array.isArray(cached.hubHealth)) store.hubHealth = cached.hubHealth;
        store.seq = cached.seq ?? 0;
        store.ts = cached.ts ?? 0;
        store.lastFetchAt = cached.lastFetchAt ?? 0;
        store.lastHubsAt = cached.lastHubsAt ?? 0;
      }
    } catch {}
  }
  return store;
}

function saveCache(store) {
  try {
    localStorage.setItem(CACHE_KEY, JSON.stringify({
      seq: store.seq,
      ts: store.ts,
      broods: store.broods,
      hubs: store.hubs,
      hubHealth: store.hubHealth,
      lastFetchAt: store.lastFetchAt,
      lastHubsAt: store.lastHubsAt,
    }));
  } catch {}
}

function notifyStore(store) {
  for (const fn of store.listeners) {
    try { fn(); } catch {}
  }
}

function relTime(msOrIso) {
  if (!msOrIso) return "";
  const t = typeof msOrIso === "number" ? msOrIso : Date.parse(msOrIso);
  if (!t || Number.isNaN(t)) return "";
  const s = Math.max(0, Math.floor((Date.now() - t) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h`;
  return `${Math.floor(h / 24)}d`;
}

function shortRoom(room) {
  if (!room) return "";
  return room.replace(/^repo:[^/]+\//, "").replace(/^repo:/, "");
}

function shortOwner(owner) {
  if (!owner) return "";
  return owner.includes("@") ? owner.split("@")[0] : owner;
}

function shortModel(model) {
  if (!model) return "";
  const tail = model.includes("/") ? model.split("/").pop() : model;
  return tail.length > 20 ? tail.slice(0, 19) + "…" : tail;
}

function pill(text, fg, bg, border) {
  return div().px(5).py(1).rounded(4).flex_none().text_size(10).font_medium()
    .text_color(fg).bg(bg).when(Boolean(border), el => el.border_1().border_color(border))
    .child(text);
}

function stateColor(state, t) {
  switch (state) {
    case "working": return t.ansi2;
    case "waiting": return t.ansi3;
    case "blocked":
    case "dead": return t.ansi1;
    case "done": return t.ansi6;
    default: return t.dim;
  }
}

function agentColor(name, t) {
  if (!name || name === "all") return t.muted;
  const palette = [t.ansi4, t.ansi2, t.ansi5, t.ansi6, t.ansi3];
  let h = 0;
  for (let i = 0; i < name.length; i++) h = (h * 31 + name.charCodeAt(i)) >>> 0;
  return palette[h % palette.length];
}

function renderMsgHeader(from, toText, kind, kindDefault, badge, ts, t) {
  const [kfg, kbg] = kindStyle(kind, t);
  const fromColor = agentColor(from, t);
  const toColor = toText && toText !== "all" ? t.foreground : t.muted;
  return h_flex().px(9).py(5).gap(6).items_center().flex_wrap()
    .bg(t.raised).rounded_t(5).border_b(1).border_color(t.border)
    .child(div().font_semibold().text_size(11.5).text_color(fromColor).child(from || "?"))
    .when(Boolean(toText), el => el.child(div().text_size(10.5).text_color(t.muted).child("→")))
    .when(Boolean(toText), el => el.child(div().font_medium().text_size(11.5).text_color(toColor).child(toText)))
    .when(Boolean(kind && kind !== kindDefault), el => el.child(pill(kind, kfg, kbg)))
    .when(Boolean(badge), el => el.child(badge))
    .child(div().flex_1())
    .child(div().text_size(10).text_color(t.muted).child(relTime(ts)));
}

function kindStyle(kind, t) {
  switch (kind) {
    case "question": return [t.ansi3, t.ansi3 + "22"];
    case "verdict": return [t.ansi2, t.ansi2 + "22"];
    case "done":
    case "proposal": return [t.ansi6, t.ansi6 + "22"];
    case "handoff": return [t.ansi5, t.ansi5 + "22"];
    case "system":
    case "stop":
    case "alert": return [t.ansi1, t.ansi1 + "22"];
    default: return [t.muted, t.raised];
  }
}

function isBroodActive(b) {
  if (!b || b.room?.status === "finished" || b.room?.status === "archived") return false;
  const members = b.members ?? [];
  return members.some(m => m.state === "working" || m.state === "waiting" || m.state === "blocked");
}

function broodDotColor(b, t) {
  const members = b?.members ?? [];
  if (members.some(m => m.state === "blocked" || m.state === "dead")) return t.ansi1;
  if (members.some(m => m.state === "working")) return t.ansi2;
  if (members.some(m => m.state === "waiting")) return t.ansi3;
  return t.dim;
}

function applyEvent(store, ev) {
  if (!ev || typeof ev !== "object") return false;
  if (ev.seq > store.seq) store.seq = ev.seq;
  if (ev.ts > store.ts) store.ts = ev.ts;
  if (ev.type === "resync") return "resync";

  const d = ev.data ?? {};
  let changed = false;

  if (ev.type === "hub_peer" || ev.type === "hub_message" || ev.type === "uplink") {
    const hubName = d.hub || (ev.source !== "local" ? ev.source : "");
    if (hubName) {
      let hub = store.hubs.find(h => h.name === hubName);
      if (!hub) {
        hub = { name: hubName, peers: [], rooms: [], messages: [] };
        store.hubs.push(hub);
      }
      if (ev.type === "hub_peer" && Array.isArray(d.peers)) {
        hub.peers = d.peers;
        changed = true;
      } else if (ev.type === "hub_message") {
        if (!hub.messages) hub.messages = [];
        const idx = hub.messages.findIndex(m => m.id === d.id && m.room === d.room);
        if (idx >= 0) hub.messages[idx] = d;
        else {
          hub.messages.push(d);
          if (hub.messages.length > MAX_MSGS) hub.messages = hub.messages.slice(-MAX_MSGS);
        }
        if (d.room) {
          if (!hub.rooms) hub.rooms = [];
          let r = hub.rooms.find(x => x.room === d.room);
          if (!r) hub.rooms.push({ hub: hubName, room: d.room, queens: 0, messages: 1, last_id: d.id ?? 0 });
          else if ((d.id ?? 0) > (r.last_id ?? 0)) {
            r.last_id = d.id;
            r.messages = (r.messages ?? 0) + 1;
          }
        }
        changed = true;
      } else if (ev.type === "uplink") {
        const hRow = store.hubHealth.find(h => h.name === hubName);
        if (hRow) {
          if (!hRow.uplinks) hRow.uplinks = [];
          if (d.active === false) hRow.uplinks = hRow.uplinks.filter(u => u.local_room !== d.local_room);
          else if (d.local_room) {
            const idx = hRow.uplinks.findIndex(u => u.local_room === d.local_room);
            if (idx >= 0) hRow.uplinks[idx] = { ...hRow.uplinks[idx], ...d };
            else hRow.uplinks.push(d);
          }
        }
        changed = true;
      }
    }
  }

  if (ev.source === "local" || ev.type === "uplink") {
    const roomName = ev.room || d.room || d.local_room || d.name;
    if (!roomName) return changed;
    let brood = store.broods.find(b => b.room?.name === roomName);
    if (!brood) {
      if (ev.type === "room" && (d.status === "archived" || d.status === "cleared")) return changed;
      brood = {
        room: { name: roomName, title: "", status: "active", members: 0, messages: 0, created_at: ev.ts, updated_at: ev.ts },
        members: [],
        unread: {},
        usage: {},
        spawns: [],
        messages: [],
        uplinks: [],
      };
      store.broods.unshift(brood);
    }
    if (ev.type === "room") {
      if (d.status === "archived" || d.status === "cleared") {
        store.broods = store.broods.filter(b => b.room?.name !== roomName);
        return true;
      }
      if (d.title !== undefined) brood.room.title = d.title;
      if (d.status) brood.room.status = d.status;
      brood.room.updated_at = ev.ts;
      return true;
    }
    if (ev.type === "message") {
      if (!brood.messages) brood.messages = [];
      const idx = brood.messages.findIndex(m => m.id === d.id);
      if (idx >= 0) brood.messages[idx] = d;
      else {
        brood.messages.push(d);
        if (brood.messages.length > MAX_MSGS) brood.messages = brood.messages.slice(-MAX_MSGS);
        brood.room.messages = (brood.room.messages ?? 0) + 1;
      }
      brood.room.updated_at = ev.ts;
      return true;
    }
    if (ev.type === "member" && d.agent) {
      if (!brood.members) brood.members = [];
      const idx = brood.members.findIndex(m => m.agent === d.agent);
      if (idx >= 0) brood.members[idx] = { ...brood.members[idx], ...d };
      else {
        brood.members.push({ room: roomName, role: "worker", state: "idle", ...d });
        brood.room.members = brood.members.length;
      }
      brood.room.updated_at = ev.ts;
      return true;
    }
    if (ev.type === "uplink") {
      if (!brood.uplinks) brood.uplinks = [];
      if (d.active === false) brood.uplinks = brood.uplinks.filter(u => u.hub !== d.hub);
      else if (d.hub) {
        const idx = brood.uplinks.findIndex(u => u.hub === d.hub);
        if (idx >= 0) brood.uplinks[idx] = { ...brood.uplinks[idx], ...d };
        else brood.uplinks.push(d);
      }
      return true;
    }
  }

  return changed;
}

export default class MySwarm extends View {
  init(_props, cx) {
    this.store = getStore();
    this.handle = cx.focus_handle();

    this.roomsScroll = ScrollHandle.new();
    this.feedScroll = ScrollHandle.new();
    this.logsScroll = ScrollHandle.new();
    this.omRoomsScroll = ScrollHandle.new();
    this.omFeedScroll = ScrollHandle.new();
    this.omPeersScroll = ScrollHandle.new();

    this.onStoreUpdate = () => cx.notify();
    this.store.listeners.add(this.onStoreUpdate);

    this.scope = "local"; // "local" | "overmind"
    this.showInactive = false;

    // Local state
    this.selectedRoom = null;
    this.localTab = "feed"; // "feed" | "logs"
    this.logAgent = null;
    this.logText = "";
    this.logLoading = false;
    this.logError = null;
    this.confirmStop = null;
    this.sendTo = "all";

    // Overmind state
    this.selectedHub = null;
    this.selectedHubRoom = "all";
    this.omTab = "feed"; // "feed" | "peers"
    this.omSendTo = "all";
    this.confirmDetach = null;

    // Composers
    this.actionBusy = false;
    this.actionError = null;
    this.typing = false;

    this.composerText = "";
    this.composerState = TextareaState.new({ placeholder: "Message room… (⌘↩)", rows: 1 });
    this.composerState.set_auto_grow(1, 4);
    this.composerState.on("change", (_e, cx) => {
      const had = Boolean(this.composerText.trim());
      this.composerText = this.composerState.value();
      if (had !== Boolean(this.composerText.trim())) cx.notify();
    });
    this.composerState.on("submit", (e, cx) => { if (e?.secondary) this.sendBroodMessage(cx); });
    this.composerState.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
    this.composerState.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });

    this.omComposerText = "";
    this.omComposerState = TextareaState.new({ placeholder: "Message Overmind… (⌘↩)", rows: 1 });
    this.omComposerState.set_auto_grow(1, 4);
    this.omComposerState.on("change", (_e, cx) => {
      const had = Boolean(this.omComposerText.trim());
      this.omComposerText = this.omComposerState.value();
      if (had !== Boolean(this.omComposerText.trim())) cx.notify();
    });
    this.omComposerState.on("submit", (e, cx) => { if (e?.secondary) this.sendHubMessage(cx); });
    this.omComposerState.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
    this.omComposerState.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });

    if (!checking()) {
      const staleSnap = Date.now() - this.store.lastFetchAt > 15_000 || (!this.store.broods.length && !this.store.hubs.length);
      const staleHubs = Date.now() - this.store.lastHubsAt > 30_000 || !this.store.hubHealth.length;
      if (staleHubs && !this.store.hubsLoading) this.refreshHubs(cx);
      if (staleSnap && !this.store.loading) this.refreshSnapshot(cx);
      cx.timer.every(EVENT_POLL_MS, cx => {
        if (window()?.active !== false) this.pollEvents(cx);
      });
      cx.timer.every(HUBS_POLL_MS, cx => {
        if (window()?.active !== false) this.refreshHubs(cx);
      });
      cx.timer.every(SNAP_POLL_MS, cx => {
        if (window()?.active !== false && !this.store.loading) this.refreshSnapshot(cx);
      });
      cx.spawn(async cx => {
        for (;;) {
          const cmd = await nextCommand();
          if (cmd === "focus") this.handle.focus();
          else if (cmd === "refresh") {
            this.refreshHubs(cx);
            this.refreshSnapshot(cx);
          }
        }
      });
    }
  }

  close() {
    this.store.listeners.delete(this.onStoreUpdate);
  }

  async refreshHubs(cx) {
    const store = this.store;
    if (store.hubsLoading) return;
    store.hubsLoading = true;
    notifyStore(store);
    try {
      const res = await exec("paddock", ["swarm", "hubs", "--json"], { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      const rows = JSON.parse(res.stdout || "[]");
      store.hubHealth = Array.isArray(rows) ? rows : [];
      store.lastHubsAt = Date.now();
      saveCache(store);
    } catch (err) {
      store.error = String(err?.message ?? err);
    } finally {
      store.hubsLoading = false;
      notifyStore(store);
      cx?.notify?.();
    }
  }

  async refreshSnapshot(cx) {
    const store = this.store;
    if (store.loading) return;
    store.loading = true;
    store.error = null;
    notifyStore(store);
    try {
      const res = await exec("paddock", ["swarm", "snapshot", "--all", "-n", "80"], { timeout: SNAP_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      const snap = JSON.parse(res.stdout || "{}");
      store.seq = snap.seq ?? store.seq;
      store.ts = snap.ts ?? Date.now();
      store.broods = Array.isArray(snap.broods) ? snap.broods : [];
      store.hubs = Array.isArray(snap.hubs) ? snap.hubs : [];
      store.lastFetchAt = Date.now();
      saveCache(store);
    } catch (err) {
      store.error = String(err?.message ?? err);
    } finally {
      store.loading = false;
      notifyStore(store);
      cx?.notify?.();
    }
  }

  async pollEvents(cx) {
    const store = this.store;
    if (store.loading || store.polling) return;
    if (!store.seq && !store.lastFetchAt) {
      this.refreshSnapshot(cx);
      return;
    }
    store.polling = true;
    try {
      const res = await exec("paddock", ["swarm", "events", "--once", "--all", "--since", String(store.seq)], { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0 || !res.stdout?.trim()) return;
      let changed = false;
      let needResync = false;
      for (const line of res.stdout.trim().split("\n")) {
        if (!line.trim()) continue;
        try {
          const ev = JSON.parse(line);
          const r = applyEvent(store, ev);
          if (r === "resync") needResync = true;
          else if (r) changed = true;
        } catch {}
      }
      if (needResync) {
        store.polling = false;
        this.refreshSnapshot(cx);
        return;
      }
      if (changed) {
        store.broods.sort((a, b) => (b.room?.updated_at ?? 0) - (a.room?.updated_at ?? 0));
        saveCache(store);
        notifyStore(store);
      }
    } catch {} finally {
      store.polling = false;
    }
  }

  async loadLogs(room, agent, cx) {
    if (!room || !agent) return;
    this.logAgent = agent;
    this.logLoading = true;
    this.logError = null;
    cx.notify();
    try {
      const res = await exec("paddock", ["swarm", "logs", "--room", room, agent, "-n", "200"], { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      this.logText = res.stdout || "(empty log)";
    } catch (err) {
      this.logError = String(err?.message ?? err);
      this.logText = "";
    } finally {
      this.logLoading = false;
      cx.notify();
    }
  }

  async stopDrone(room, agent, cx) {
    if (!room || !agent || this.actionBusy) return;
    this.actionBusy = true;
    this.actionError = null;
    this.confirmStop = null;
    cx.notify();
    try {
      const res = await exec("paddock", ["swarm", "stop", "--room", room, agent, "stopped from Herdr"], { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      await this.pollEvents(cx);
    } catch (err) {
      this.actionError = String(err?.message ?? err);
    } finally {
      this.actionBusy = false;
      cx.notify();
    }
  }

  async sendBroodMessage(cx) {
    const brood = this.currentBrood();
    const body = this.composerText.trim();
    if (!brood || !body || this.actionBusy) return;
    this.actionBusy = true;
    this.actionError = null;
    cx.notify();
    try {
      const args = ["swarm", "send", "--room", brood.room.name, "--from", "human", "--to", this.sendTo || "all", body];
      const res = await exec("paddock", args, { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      this.composerText = "";
      this.composerState.set_value("");
      await this.pollEvents(cx);
    } catch (err) {
      this.actionError = String(err?.message ?? err);
    } finally {
      this.actionBusy = false;
      cx.notify();
    }
  }

  async detachUplink(localRoom, hubName, cx) {
    if (!localRoom || !hubName || this.actionBusy) return;
    this.actionBusy = true;
    this.actionError = null;
    this.confirmDetach = null;
    cx.notify();
    try {
      const res = await exec("paddock", ["swarm", "detach", "--room", localRoom, hubName], { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      await this.refreshHubs(cx);
      await this.pollEvents(cx);
    } catch (err) {
      this.actionError = String(err?.message ?? err);
    } finally {
      this.actionBusy = false;
      cx.notify();
    }
  }

  async sendHubMessage(cx) {
    const hub = this.currentHub();
    const body = this.omComposerText.trim();
    if (!hub || !body || this.actionBusy) return;
    const room = this.targetHubRoom(hub);
    if (!room) {
      this.actionError = "Pick a room above before sending.";
      cx.notify();
      return;
    }
    this.actionBusy = true;
    this.actionError = null;
    cx.notify();
    try {
      const args = ["swarm", "send", "--room", `@${hub.name}/${room}`, "--kind", "fyi"];
      if (this.omSendTo && this.omSendTo !== "all") args.push("--to", this.omSendTo);
      args.push(body);
      const res = await exec("paddock", args, { timeout: FAST_TIMEOUT_MS });
      if (res.code !== 0) throw new Error((res.stderr || res.stdout || `exit ${res.code}`).trim());
      this.omComposerText = "";
      this.omComposerState.set_value("");
      await this.pollEvents(cx);
    } catch (err) {
      this.actionError = String(err?.message ?? err);
    } finally {
      this.actionBusy = false;
      cx.notify();
    }
  }

  activeBroods() {
    return (this.store.broods ?? []).filter(isBroodActive);
  }

  visibleBroods() {
    const all = this.store.broods ?? [];
    if (this.showInactive) return all;
    const active = all.filter(isBroodActive);
    return active.length ? active : [];
  }

  currentBrood() {
    const list = this.visibleBroods();
    if (!list.length) return null;
    if (this.selectedRoom) {
      const found = list.find(b => b.room?.name === this.selectedRoom);
      if (found) return found;
    }
    this.selectedRoom = list[0].room.name;
    return list[0];
  }

  allHubNames() {
    const set = new Set();
    for (const h of this.store.hubHealth ?? []) if (h?.name) set.add(h.name);
    for (const h of this.store.hubs ?? []) if (h?.name) set.add(h.name);
    return [...set].filter(name => {
      const health = (this.store.hubHealth ?? []).find(x => x.name === name);
      const snap = (this.store.hubs ?? []).find(x => x.name === name);
      if (health && !health.healthy) {
        if (!(health.uplinks?.length || snap?.peers?.length || snap?.messages?.length)) return false;
      }
      return true;
    });
  }

  currentHub() {
    const names = this.allHubNames();
    if (!names.length) return null;
    if (!this.selectedHub || !names.includes(this.selectedHub)) {
      this.selectedHub = names[0];
    }
    const snap = (this.store.hubs ?? []).find(h => h.name === this.selectedHub) ?? { name: this.selectedHub, peers: [], rooms: [], messages: [] };
    const health = (this.store.hubHealth ?? []).find(h => h.name === this.selectedHub) ?? null;
    return { ...snap, health };
  }

  hubRoomList(hub) {
    const live = new Set();
    for (const p of hub?.peers ?? []) {
      for (const r of p?.rooms ?? []) if (r) live.add(r);
    }
    for (const u of hub?.health?.uplinks ?? []) {
      for (const r of u?.watch_rooms ?? []) if (r) live.add(r);
    }
    if (!this.showInactive && live.size > 0) return [...live];
    for (const r of hub?.rooms ?? []) if (r?.room) live.add(r.room);
    for (const m of hub?.messages ?? []) if (m?.room) live.add(m.room);
    return [...live];
  }

  targetHubRoom(hub) {
    if (this.selectedHubRoom && this.selectedHubRoom !== "all") return this.selectedHubRoom;
    const rooms = this.hubRoomList(hub);
    return rooms.length === 1 ? rooms[0] : null;
  }

  totalPeers() {
    let n = 0;
    for (const h of this.store.hubs ?? []) n += (h.peers ?? []).length;
    return n;
  }

  // ---- Bar 1: Single top header (40px) ----

  renderHeader(t, bare) {
    const active = this.activeBroods();
    const inactiveCount = Math.max(0, (this.store.broods ?? []).length - active.length);
    const peers = this.totalPeers();

    const segBtn = (id, label, count) => {
      const on = this.scope === id;
      return h_flex().id(`sw-scope-${id}`).h(24).px(8).gap(5).items_center().rounded(5).cursor_pointer()
        .text_size(11.5).font_medium()
        .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
        .border_1().border_color(on ? t.accent : t.border)
        .hover(s => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => { this.scope = id; this.actionError = null; cx.notify(); })
        .child(label)
        .when(count > 0, el => el.child(div().text_size(10).text_color(t.dim).child(`${count}`)));
    };

    return h_flex().h(bare ? 32 : 40).flex_none().px(12).gap(6).items_center()
      .when(!bare, el => el.border_b(1).border_color(t.border))
      .child(svg("mods/my-swarm/swarm.svg").size(14).flex_none().text_color(this.scope === "overmind" ? t.ansi5 : t.accent))
      .child(segBtn("local", "Swarms", active.length))
      .child(segBtn("overmind", "Overmind", peers))
      .child(div().flex_1())
      .when(this.scope === "local" && inactiveCount > 0, el => el.child(
        div().id("sw-inactive-toggle").h(22).px(6).flex().items_center().rounded(5).cursor_pointer()
          .text_size(10.5).text_color(this.showInactive ? t.foreground : t.dim)
          .bg(this.showInactive ? t.selected : t.background)
          .hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => { this.showInactive = !this.showInactive; cx.notify(); })
          .child(this.showInactive ? "Hide old" : `+${inactiveCount} old`)
      ))
      .when(this.store.loading || this.store.hubsLoading, el => el.child(svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.muted).spin(900)))
      .child(div().id("sw-refresh").size(24).flex().items_center().justify_center().rounded(6).cursor_pointer()
        .text_size(13).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => { this.refreshHubs(cx); this.refreshSnapshot(cx); }).child("↻"));
  }

  // ---- Bar 2 (Local): Rooms + Feed/Logs toggle in one 34px row ----

  renderLocalBar(broods, current, t) {
    const modeBtn = (id, label) => {
      const on = this.localTab === id;
      return div().id(`sw-ltab-${id}`).h(22).px(7).flex().items_center().rounded(5).cursor_pointer().text_size(11)
        .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
        .hover(s => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => {
          this.localTab = id;
          if (id === "logs" && !this.logAgent && current?.members?.length) {
            const first = current.members.find(m => m.role !== "coordinator") ?? current.members[0];
            this.loadLogs(current.room.name, first.agent, cx);
          } else {
            cx.notify();
          }
        })
        .child(label);
    };

    return h_flex().h(34).flex_none().w_full().px(10).gap(6).items_center().bg(t.surface).border_b(1).border_color(t.border)
      .child(div().flex_1().min_w(0).h_full()
        .child(h_flex().id("sw-rooms-strip").size_full().gap(4).items_center().overflow_x_scrollbar().track_scroll(this.roomsScroll)
          .children(broods.map(b => {
            const name = b.room.name;
            const on = current?.room?.name === name;
            return h_flex().id(`sw-room-${name}`).h(24).px(7).gap(5).flex_none().items_center().rounded(5).cursor_pointer()
              .text_size(11.5).border_1().border_color(on ? t.accent : t.border)
              .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
              .hover(s => s.bg(t.hover).text_color(t.foreground))
              .on_click((_e, cx) => {
                this.selectedRoom = name;
                this.sendTo = "all";
                this.confirmStop = null;
                this.logAgent = null;
                this.logText = "";
                cx.notify();
              })
              .child(div().size(6).rounded(3).flex_none().bg(broodDotColor(b, t)))
              .child(div().max_w(160).truncate().child(name));
          }))))
      .child(h_flex().gap(3).flex_none().items_center()
        .child(modeBtn("feed", "Feed"))
        .child(modeBtn("logs", "Logs")));
  }

  // ---- Local Drones (compact 1-line rows) ----

  renderDrones(brood, t) {
    const members = brood.members ?? [];
    if (!members.length) return null;
    return v_flex().flex_none().w_full().bg(t.surface).border_b(1).border_color(t.border)
      .child(v_flex().id("sw-drones-list").w_full().max_h(210).overflow_y_scroll().px(10).py(6).gap(3)
        .children(members.map(m => {
          const sc = stateColor(m.state, t);
          const on = this.sendTo === m.agent;
          const model = shortModel(m.model || brood.usage?.[m.agent]?.model);
          const seen = relTime(m.last_seen);
          const confirming = this.confirmStop === m.agent;
          return h_flex().id(`sw-m-${m.agent}`).flex_none().h(26).px(7).gap(6).items_center().rounded(5)
            .bg(on ? t.selected : t.background).border_1().border_color(on ? t.accent : t.border)
            .child(div().size(6).rounded(3).flex_none().bg(sc))
            .child(div().id(`sw-mpick-${m.agent}`).font_semibold().text_size(11.5).text_color(agentColor(m.agent, t)).cursor_pointer()
              .on_click((_e, cx) => { this.sendTo = on ? "all" : m.agent; cx.notify(); })
              .child(m.agent))
            .when(Boolean(m.doing), el => el.child(div().flex_1().min_w(0).truncate().text_size(11).text_color(t.muted).child(m.doing)))
            .when(!m.doing, el => el.child(div().flex_1().min_w(0).truncate().text_size(10.5).text_color(t.dim).child(m.state || "idle")))
            .child(div().w(108).flex_none().flex().justify_end()
              .when(Boolean(model), el => el.child(div().px(5).py(1).rounded(4).truncate().text_size(10).bg(t.raised).text_color(t.muted).child(model))))
            .child(div().w(30).flex_none().text_right().text_size(10).text_color(t.dim).child(seen || ""))
            .child(div().id(`sw-mlog-${m.agent}`).w(24).flex_none().text_center().py(1).rounded(4).cursor_pointer()
              .text_size(10).text_color(t.dim)
              .hover(s => s.bg(t.hover).text_color(t.foreground))
              .on_click((_e, cx) => { this.localTab = "logs"; this.loadLogs(brood.room.name, m.agent, cx); })
              .child("log"))
            .when(m.role === "coordinator", el => el.child(div().w(28).flex_none()))
            .when(m.role !== "coordinator" && !confirming, el => el.child(
              div().id(`sw-mstop-${m.agent}`).w(28).flex_none().text_center().py(1).rounded(4).cursor_pointer()
                .text_size(10).text_color(t.dim)
                .hover(s => s.bg(t.ansi1 + "22").text_color(t.ansi1))
                .on_click((_e, cx) => { this.confirmStop = m.agent; cx.notify(); })
                .child("stop")
            ))
            .when(confirming, el => el.child(
              h_flex().gap(3).items_center()
                .child(div().id(`sw-mstop-y-${m.agent}`).px(4).py(1).rounded(4).cursor_pointer().text_size(10).bg(t.ansi1).text_color(t.background)
                  .on_click((_e, cx) => this.stopDrone(brood.room.name, m.agent, cx)).child("stop?"))
                .child(div().id(`sw-mstop-n-${m.agent}`).px(4).py(1).rounded(4).cursor_pointer().text_size(10).text_color(t.muted)
                  .on_click((_e, cx) => { this.confirmStop = null; cx.notify(); }).child("×"))
            ));
        })))
      .child(h_flex().flex_none().px(10).py(4).bg(t.background).border_t(1).border_color(t.border)
        .child(div().text_size(10).font_semibold().text_color(t.dim).child(`MESSAGES (${(brood.messages ?? []).length})`)));
  }

  // ---- Local Feed (clean, no filter bar) ----

  renderBroodFeed(brood, t) {
    const msgs = brood.messages ?? [];
    const key = `${brood.room?.name ?? ""}:${msgs.length}:${msgs[msgs.length - 1]?.id ?? 0}`;
    if (key !== this.lastBroodKey) { this.lastBroodKey = key; this.broodScrollBottom = 2; }
    if (msgs.length && (this.broodScrollBottom ?? 0) > 0) {
      this.broodScrollBottom--;
      this.feedScroll.scroll_to_item(msgs.length - 1);
    }
    return div().flex_1().min_h(0).relative()
      .child(v_flex().id("sw-feed-scroll").absolute().inset_0().overflow_y_scroll().track_scroll(this.feedScroll).p(10).gap(6)
        .when(!msgs.length, el => el.child(div().py(24).text_center().text_size(12).text_color(t.dim).child("No messages yet.")))
        .children(msgs.map(m => {
          const badge = m.topic ? pill(m.topic, t.foreground, t.surface, t.border) : null;
          return v_flex().id(`sw-msg-${m.id}`).flex_none().w_full().rounded(6).bg(t.surface).border_1().border_color(m.urgent ? t.ansi1 : t.border)
            .child(renderMsgHeader(m.from || "?", m.to || "all", m.kind, "msg", badge, m.created_at, t))
            .child(div().px(9).py(7).text_size(12).text_color(t.foreground).child(m.body || ""));
        })))
      .child(Scrollbar.vertical("sw-feed-scroll").absolute().inset_0());
  }

  // ---- Local Composer (1 compact row) ----

  renderBroodComposer(brood, t) {
    const canSend = Boolean(this.composerText.trim()) && !this.actionBusy;
    return v_flex().flex_none().p(8).gap(5).bg(t.surface).border_t(1).border_color(t.border)
      .when(Boolean(this.actionError), el => el.child(div().text_size(11).text_color(t.ansi1).child(this.actionError)))
      .when(this.sendTo !== "all", el => el.child(
        h_flex().gap(4).items_center()
          .child(pill(`to: ${this.sendTo}`, t.ansi3, t.ansi3 + "22"))
          .child(div().id("sw-clear-to").px(4).rounded(4).cursor_pointer().text_size(10).text_color(t.dim)
            .on_click((_e, cx) => { this.sendTo = "all"; cx.notify(); }).child("×"))
      ))
      .child(h_flex().gap(6).items_end()
        .child(div().flex_1().child(Textarea.new(this.composerState).w_full().text_size(12).text_color(t.foreground)))
        .child(div().id("sw-send-btn").h(28).px(10).flex().items_center().justify_center().rounded(6)
          .cursor_pointer().text_size(11.5).font_medium()
          .bg(canSend ? t.accent : t.raised).text_color(canSend ? t.background : t.dim)
          .on_click((_e, cx) => this.sendBroodMessage(cx))
          .child(this.actionBusy ? "…" : "Send")));
  }

  // ---- Local Logs ----

  renderLogs(brood, t) {
    const members = brood.members ?? [];
    return v_flex().flex_1().min_h(0)
      .child(h_flex().flex_none().px(10).py(5).gap(4).items_center().bg(t.surface).border_b(1).border_color(t.border)
        .children(members.map(m => {
          const on = this.logAgent === m.agent;
          return div().id(`sw-log-pick-${m.agent}`).px(6).py(2).rounded(5).cursor_pointer().text_size(11)
            .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
            .border_1().border_color(on ? t.accent : t.border)
            .on_click((_e, cx) => this.loadLogs(brood.room.name, m.agent, cx))
            .child(m.agent);
        }))
        .child(div().flex_1())
        .when(this.logLoading, el => el.child(svg("mods/workspace-chrome/spinner.svg").size(12).text_color(t.muted).spin(900)))
        .when(Boolean(this.logAgent), el => el.child(
          div().id("sw-log-reload").px(5).py(1).rounded(4).cursor_pointer().text_size(11).text_color(t.muted)
            .hover(s => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => this.loadLogs(brood.room.name, this.logAgent, cx))
            .child("↻")
        )))
      .when(Boolean(this.logError), el => el.child(div().px(12).py(6).text_size(11).text_color(t.ansi1).child(this.logError)))
      .child(div().flex_1().min_h(0).relative()
        .child(v_flex().id("sw-logs-scroll").absolute().inset_0().overflow_y_scroll().track_scroll(this.logsScroll).p(10)
          .child(div().text_size(11).text_color(t.foreground).child(this.logText || "Pick a drone above to view its log.")))
        .child(Scrollbar.vertical("sw-logs-scroll").absolute().inset_0()));
  }

  // ---- Bar 2 (Overmind): Rooms + Feed/Peers in ONE 34px row (no URL, no hub bar when single hub) ----

  renderOvermindBar(hub, t) {
    const names = this.allHubNames();
    const rooms = this.hubRoomList(hub);
    const chip = (id, label) => {
      const on = this.selectedHubRoom === id;
      return div().id(`om-rm-${id}`).h(22).px(7).flex().items_center().rounded(5).flex_none().cursor_pointer().text_size(11)
        .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
        .border_1().border_color(on ? t.accent : t.border)
        .hover(s => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => { this.selectedHubRoom = id; cx.notify(); })
        .child(label);
    };
    const tabBtn = (id, label) => {
      const on = this.omTab === id;
      return div().id(`om-tab-${id}`).h(22).px(7).flex().items_center().rounded(5).cursor_pointer().text_size(11)
        .bg(on ? t.selected : t.background).text_color(on ? t.foreground : t.muted)
        .hover(s => s.bg(t.hover).text_color(t.foreground))
        .on_click((_e, cx) => { this.omTab = id; cx.notify(); })
        .child(label);
    };

    return h_flex().h(34).flex_none().w_full().px(10).gap(6).items_center().bg(t.surface).border_b(1).border_color(t.border)
      .when(names.length > 1, el => el.child(
        h_flex().gap(3).flex_none().items_center().children(names.map(n => {
          const on = n === hub.name;
          return div().id(`om-hub-${n}`).h(22).px(6).flex().items_center().rounded(5).cursor_pointer().text_size(11)
            .bg(on ? t.selected : t.background).text_color(on ? t.ansi5 : t.muted)
            .on_click((_e, cx) => { this.selectedHub = n; this.selectedHubRoom = "all"; this.omSendTo = "all"; cx.notify(); })
            .child(`@${n}`);
        }))
      ))
      .child(div().flex_1().min_w(0).h_full()
        .child(h_flex().id("om-rooms-strip").size_full().gap(4).items_center().overflow_x_scrollbar().track_scroll(this.omRoomsScroll)
          .child(chip("all", "All"))
          .children(rooms.map(r => chip(r, shortRoom(r))))))
      .child(h_flex().gap(3).flex_none().items_center()
        .child(tabBtn("feed", "Feed"))
        .child(tabBtn("peers", `Peers (${(hub.peers ?? []).length})`)));
  }

  // ---- Overmind Feed ----

  renderHubFeed(hub, t) {
    const allMsgs = hub.messages ?? [];
    const msgs = this.selectedHubRoom === "all" ? allMsgs : allMsgs.filter(m => m.room === this.selectedHubRoom);
    const key = `${hub.name}:${this.selectedHubRoom}:${msgs.length}:${msgs[msgs.length - 1]?.id ?? 0}`;
    if (key !== this.lastHubKey) { this.lastHubKey = key; this.hubScrollBottom = 2; }
    if (msgs.length && (this.hubScrollBottom ?? 0) > 0) {
      this.hubScrollBottom--;
      this.omFeedScroll.scroll_to_item(msgs.length - 1);
    }
    return div().flex_1().min_h(0).relative()
      .child(v_flex().id("om-feed-scroll").absolute().inset_0().overflow_y_scroll().track_scroll(this.omFeedScroll).p(10).gap(6)
        .when(!msgs.length, el => el.child(div().py(24).text_center().text_size(12).text_color(t.dim).child("No messages yet.")))
        .children(msgs.map(m => {
          const toText = Array.isArray(m.to) && m.to.length ? m.to.join(", ") : "";
          const badge = this.selectedHubRoom === "all" && m.room ? pill(shortRoom(m.room), t.ansi5, t.ansi5 + "1c") : null;
          return v_flex().id(`om-msg-${m.room}-${m.id}`).flex_none().w_full().rounded(6).bg(t.surface).border_1().border_color(m.kind === "alert" ? t.ansi1 : t.border)
            .child(renderMsgHeader(m.from || shortOwner(m.owner) || "?", toText, m.kind, "fyi", badge, m.ts, t))
            .child(div().px(9).py(7).text_size(12).text_color(t.foreground).child(m.body || ""));
        })))
      .child(Scrollbar.vertical("om-feed-scroll").absolute().inset_0());
  }

  // ---- Overmind Composer (1 compact row) ----

  renderHubComposer(hub, t) {
    const room = this.targetHubRoom(hub);
    const canSend = Boolean(this.omComposerText.trim()) && Boolean(room) && !this.actionBusy;
    return v_flex().flex_none().p(8).gap(5).bg(t.surface).border_t(1).border_color(t.border)
      .when(Boolean(this.actionError), el => el.child(div().text_size(11).text_color(t.ansi1).child(this.actionError)))
      .when(!room || this.omSendTo !== "all", el => el.child(
        h_flex().gap(5).items_center()
          .when(!room, el => el.child(pill("Pick a room above to post", t.ansi3, t.ansi3 + "22")))
          .when(this.omSendTo !== "all", el => el.child(
            h_flex().gap(4).items_center()
              .child(pill(`to: ${this.omSendTo}`, t.ansi3, t.ansi3 + "22"))
              .child(div().id("om-clear-to").px(4).rounded(4).cursor_pointer().text_size(10).text_color(t.dim)
                .on_click((_e, cx) => { this.omSendTo = "all"; cx.notify(); }).child("×"))
          ))
      ))
      .child(h_flex().gap(6).items_end()
        .child(div().flex_1().child(Textarea.new(this.omComposerState).w_full().text_size(12).text_color(t.foreground)))
        .child(div().id("om-send-btn").h(28).px(10).flex().items_center().justify_center().rounded(6)
          .cursor_pointer().text_size(11.5).font_medium()
          .bg(canSend ? t.accent : t.raised).text_color(canSend ? t.background : t.dim)
          .on_click((_e, cx) => this.sendHubMessage(cx))
          .child(this.actionBusy ? "…" : "Send")));
  }

  // ---- Overmind Peers (includes inline Detach for our own uplinks) ----

  renderHubPeers(hub, t) {
    const allPeers = hub.peers ?? [];
    const peers = this.selectedHubRoom === "all"
      ? allPeers
      : allPeers.filter(p => (p.rooms ?? []).includes(this.selectedHubRoom));
    const uplinksByQueen = new Map((hub.health?.uplinks ?? []).map(u => [u.queen_id, u]));

    return div().flex_1().min_h(0).relative()
      .child(v_flex().id("om-peers-scroll").absolute().inset_0().overflow_y_scroll().track_scroll(this.omPeersScroll).p(10).gap(6)
        .when(!peers.length, el => el.child(div().py(24).text_center().text_size(12).text_color(t.dim).child("No live peers.")))
        .children(peers.map(p => {
          const sc = stateColor(p.status, t);
          const ownUplink = uplinksByQueen.get(p.queen_id);
          const confirming = ownUplink && this.confirmDetach === ownUplink.local_room;
          return v_flex().id(`om-peer-${p.queen_id}`).p(8).gap(4).rounded(6).bg(t.surface).border_1().border_color(t.border)
            .child(h_flex().gap(6).items_center().flex_wrap()
              .child(div().size(6).rounded(3).flex_none().bg(sc))
              .child(div().font_semibold().text_size(12).text_color(t.foreground).child(p.queen_id))
              .when(Boolean(p.env), el => el.child(pill(p.env, t.ansi6, t.ansi6 + "22")))
              .when(Boolean(p.branch), el => el.child(pill(p.branch, t.ansi4, t.ansi4 + "1c")))
              .child(div().flex_1())
              .child(div().text_size(10).text_color(t.dim).child(relTime(p.updated_at || p.joined_at)))
              .when(Boolean(ownUplink) && !confirming, el => el.child(
                div().id(`om-det-${ownUplink.local_room}`).px(5).py(1).rounded(4).cursor_pointer().text_size(10).text_color(t.ansi1)
                  .hover(s => s.bg(t.ansi1 + "22"))
                  .on_click((_e, cx) => { this.confirmDetach = ownUplink.local_room; cx.notify(); })
                  .child("Detach")
              ))
              .when(confirming, el => el.child(
                h_flex().gap(3).items_center()
                  .child(div().id(`om-det-y-${ownUplink.local_room}`).px(5).py(1).rounded(4).cursor_pointer().text_size(10).bg(t.ansi1).text_color(t.background)
                    .on_click((_e, cx) => this.detachUplink(ownUplink.local_room, hub.name, cx)).child("Detach?"))
                  .child(div().id(`om-det-n-${ownUplink.local_room}`).px(4).py(1).rounded(4).cursor_pointer().text_size(10).text_color(t.muted)
                    .on_click((_e, cx) => { this.confirmDetach = null; cx.notify(); }).child("×"))
              ))
              .child(div().id(`om-dm-${p.queen_id}`).px(6).py(1).rounded(4).cursor_pointer().text_size(10.5)
                .bg(t.background).border_1().border_color(t.border).text_color(t.muted)
                .hover(s => s.bg(t.hover).text_color(t.foreground))
                .on_click((_e, cx) => {
                  this.omSendTo = p.queen_id;
                  if (p.rooms?.length && this.selectedHubRoom === "all") this.selectedHubRoom = p.rooms[0];
                  this.omTab = "feed";
                  cx.notify();
                })
                .child("DM")))
            .when(Boolean(p.summary), el => el.child(div().text_size(11.5).text_color(t.muted).child(p.summary)));
        })))
      .child(Scrollbar.vertical("om-peers-scroll").absolute().inset_0());
  }

  render(cx) {
    const t = theme();
    const bare = Boolean(props()?.bare);
    const broods = this.visibleBroods();
    const current = this.currentBrood();
    const hub = this.currentHub();

    return v_flex().id("my-swarm").size_full().min_h(0).overflow_hidden().bg(t.background).text_color(t.foreground).text_size(13)
      .track_focus(this.handle)
      .child(this.renderHeader(t, bare))
      .when(Boolean(this.store.error), el => el.child(
        div().px(12).py(5).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").border_b(1).border_color(t.border).child(this.store.error)
      ))
      .when(this.scope === "local", el => el
        .when(broods.length > 0, el => el.child(this.renderLocalBar(broods, current, t)))
        .when(!current, el => el.child(
          v_flex().flex_1().items_center().justify_center().gap(6).p(20)
            .child(div().text_size(12.5).text_color(t.muted).child(this.store.loading ? "Loading swarms…" : "No active swarms"))
            .child(div().text_size(11).text_color(t.dim).child("Start one with /swarm or click +old above"))
        ))
        .when(Boolean(current), el => el
          .when(this.localTab === "feed", el => {
            const drones = this.renderDrones(current, t);
            return el
              .when(Boolean(drones), el => el.child(drones))
              .child(this.renderBroodFeed(current, t))
              .child(this.renderBroodComposer(current, t));
          })
          .when(this.localTab === "logs", el => el.child(this.renderLogs(current, t)))))
      .when(this.scope === "overmind", el => {
        if (!hub) {
          return el.child(
            v_flex().flex_1().items_center().justify_center().gap(6).p(20)
              .child(div().text_size(12.5).text_color(t.muted).child(this.store.hubsLoading || this.store.loading ? "Connecting to Overmind…" : "No Overmind hubs online"))
          );
        }
        return el
          .child(this.renderOvermindBar(hub, t))
          .when(this.omTab === "feed", el => el
            .child(this.renderHubFeed(hub, t))
            .child(this.renderHubComposer(hub, t)))
          .when(this.omTab === "peers", el => el.child(this.renderHubPeers(hub, t)));
      });
  }
}
