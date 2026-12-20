import { View, div } from "gpui-kit";
import { h_flex } from "gpui-base";
import { checking, spaces, theme, run, exec, shared, setShared, focused, nextCommand, notify } from "herdr";
import { quoteSelectionIntoTerminal } from "./quote.js";
import { ACTIVE_STATUSES, compareCursors, validCursor, validTask } from "./df3-model.js";
import { fetchFactoryEvents, fetchLiveDf3State } from "./df3-view.js";

const DFC = { webUrl: "__DF_DF3_WEB_URL__", workerHost: "cloud-worker" };
const POLL_MS = 15000;
const EVENT_CURSOR = "df3.factoryEventsCursor";

function shortModel(model = "") {
  const s = String(model || "").trim();
  return s
    .replace(/^opencode-go\//i, "")
    .replace(/^openai\//i, "")
    .replace(/^acp-devin\//i, "")
    .replace(/^gemini-4-neon-?/i, "neon-")
    .replace(/^claude-opus-/i, "opus-")
    .replace(/-medium$/i, "-med")
    .replace(/-$/, "")
    .slice(0, 18);
}

function taskIdOf(value) {
  if (validTask(value)) return value;
  if (typeof value === "number" && Number.isSafeInteger(value) && value >= 0) return String(value);
  if (typeof value === "string" && /^\d+$/.test(value)) return value;
  return null;
}

function nativeIdentity(name) {
  const match = String(name ?? "").match(/^(DF|L2) #(T?\d+)$/);
  return match ? { taskId: match[2], role: match[1] === "DF" ? "worker" : "critic" } : null;
}

function knownRole(value) {
  const role = String(value ?? "").toLowerCase();
  if (["worker", "spec_critic", "arbiter"].includes(role)) return role;
  if (["critic", "l2", "l2_critic"].includes(role)) return "critic";
  return null;
}

function sessionIdentity(session) {
  const tab = nativeIdentity(session?.tabName);
  const taskId = taskIdOf(session?.taskId ?? session?.task_id);
  const role = knownRole(session?.role);
  const conflict = Boolean(
    (taskId && tab && taskId !== tab.taskId) ||
    (role && tab && role !== tab.role)
  );
  return { taskId: taskId ?? tab?.taskId ?? null, role: tab?.role ?? role, conflict };
}

function activeNativeIdentity(space) {
  const tab = space?.tabs?.find((t) => t.active);
  return { tab, ...(nativeIdentity(tab?.name) ?? { taskId: null, role: null }) };
}

function newest(candidates) {
  return candidates.reduce((best, session) => !best || session.ageSec < best.ageSec ? session : best, null);
}

function machineName(value) {
  return typeof value === "string" && value.trim() ? value.trim() : "local";
}

function consistentWithNative(session, active) {
  const identity = sessionIdentity(session);
  if (identity.conflict) return false;
  if (active.taskId && identity.taskId && identity.taskId !== active.taskId) return false;
  if (active.role && identity.role && identity.role !== active.role) return false;
  return true;
}

function matchSpaceSession(sessions, space, active) {
  if (!Array.isArray(sessions) || !sessions.length || !space) return null;
  const spaceName = String(space.name ?? "").toLowerCase();
  const machine = machineName(space.machine);
  const candidates = sessions.filter((session) =>
    Number.isFinite(session?.ageSec) && session.ageSec >= 0 && session.ageSec < 3600 &&
    String(session.space ?? "").toLowerCase() === spaceName &&
    machineName(session.host) === machine
  );
  if (!candidates.length) return null;

  if (active.tab?.id != null) {
    const tabBound = candidates.filter((session) => session.tabId != null && String(session.tabId) === String(active.tab.id));
    if (tabBound.length) {
      const exactTab = tabBound.filter((session) => consistentWithNative(session, active));
      return exactTab.length ? newest(exactTab) : null;
    }
  }
  if (!active.taskId) {
    const unbound = candidates.filter((session) => session.tabId == null && consistentWithNative(session, active));
    return unbound.length ? newest(unbound) : null;
  }

  const identified = candidates.filter((session) => session.tabId == null && sessionIdentity(session).taskId === active.taskId && consistentWithNative(session, active));
  if (identified.length === 1) return identified[0];
  const matchingRole = identified.filter((session) => sessionIdentity(session).role === active.role);
  return matchingRole.length === 1 ? matchingRole[0] : null;
}

function spaceTasks(state, space, running) {
  if (!state || !space) return [];
  const repo = space.repoId ?? space.repo_id;
  const id = String(space.id ?? "");
  const exact = state.projects.filter((p) => p.spaceId && (p.spaceId === id || id.endsWith(`/${p.spaceId}`)));
  const matches = exact.length ? exact : state.projects.filter((p) =>
    repo ? p.id === repo : p.name.toLowerCase() === String(space.name).toLowerCase());
  if (matches.length !== 1 || (repo && repo !== matches[0].id)) return [];
  return running.filter((task) => task.project === matches[0].id);
}

function activeRun(state, space, active, tasks) {
  if (!tasks.length) return null;
  const ids = new Set(tasks.map((t) => t.id));
  const matches = state.runs.filter((r) => {
    if (r.end || r.status !== "running" || r.machine !== machineName(space.machine) || !ids.has(r.task)) return false;
    if (active.taskId) return r.task === active.taskId && r.role === active.role;
    return r.id === active.tab?.name || (r.tab && (r.tab === active.tab?.name || r.tab === active.tab?.id));
  });
  return matches.length === 1 ? matches[0] : null;
}

function eventCursor() {
  // A persisted "0:0" in shared.json means we already saw an empty Book.
  const value = shared(EVENT_CURSOR);
  return validCursor(value) ? value : null;
}

export function isRenderableCodexProvider(pr) {
  return pr?.id === "codex" && pr.status === "ok" && Array.isArray(pr.windows) && pr.windows.length > 0 &&
    pr.windows.every((w) => w && typeof w.label === "string" && w.label.trim().length > 0 &&
      Number.isFinite(w.remPct) && w.remPct >= 0 && w.remPct <= 100);
}

// Hub providers are JSON. Keep a private snapshot, including nested window
// history, separate from both the incoming and the displayed provider.
const cloneCodex = (provider) => JSON.parse(JSON.stringify(provider));

export function smoothCodexTelemetry(state, incomingHub) {
  state.codexFallback = null;
  const providers = Array.isArray(incomingHub?.quotas?.providers) ? incomingHub.quotas.providers : [];
  const index = providers.findIndex((pr) => pr?.id === "codex");
  const codex = providers[index];
  if (isRenderableCodexProvider(codex)) {
    state.lastGoodCodex = cloneCodex(codex);
    state.codexFailStreak = 0;
    return incomingHub;
  }

  const cached = state.lastGoodCodex;
  if (!cached && !codex) return incomingHub;
  const failure = incomingHub === null ? "timeout" : !codex ? "missing" :
    codex.status === "ok" ? "invalid_windows" : String(codex.status || "error");
  let display;
  if (!cached) {
    display = { ...codex, status: failure, windows: [] };
  } else {
    const staleTicks = ++state.codexFailStreak;
    display = staleTicks <= 2
      ? { ...cloneCodex(cached), stale: true, staleTicks, lastError: failure }
      : {
          id: "codex", label: incomingHub === null ? "Codex Pro" : cached.label || "Codex Pro",
          status: incomingHub === null ? "error" : failure, stale: false, staleTicks, windows: [],
        };
  }

  // A failed RPC must not bring back sessions, roles or any other hub data.
  if (incomingHub === null) {
    state.codexFallback = display;
    return null;
  }
  const next = providers.slice();
  next[index < 0 ? next.length : index] = display;
  return { ...incomingHub, quotas: { ...incomingHub.quotas, providers: next } };
}

export default class DarkfactoryStatus extends View {
  init(_props, cx) {
    this.hub = null;
    this.lastGoodCodex = null;
    this.codexFailStreak = 0;
    this.codexFallback = null;
    this.state = null;
    if (checking()) return;
    cx.spawn(async (cx) => {
      for (;;) {
        await this.refresh(cx);
        await cx.sleep(POLL_MS);
      }
    });
    cx.spawn(async (cx) => {
      for (;;) {
        const command = await nextCommand();
        if (command === "quote") {
          const focus = focused();
          const terminal = focus?.shown ?? focus?.terminal;
          if (focus?.selection != null && typeof terminal === "string" && terminal.length) {
            try {
              await quoteSelectionIntoTerminal({ terminal, run, exec, notify });
            } catch (error) {
              notify({ title: "Quote failed", body: String(error?.message ?? error), level: "warning", timeout: 2500 });
            }
          }
        }
        cx.notify();
      }
    });
  }

  async refresh(cx) {
    await Promise.allSettled([this.refreshTelemetry(), this.refreshState(), this.refreshEvents()]
      .map((request) => request.finally(() => cx?.notify())));
  }

  async refreshTelemetry() {
    let incoming = null;
    try {
      const res = await exec("__DF_HUB_HOME__/.local/bin/df-herdr-telemetry", [], { on: "cloud-hub", timeout: 15000 });
      const data = res.code === 0 && res.stdout ? JSON.parse(res.stdout) : null;
      if (data && typeof data === "object" && !Array.isArray(data)) incoming = data;
    } catch {
      // Timeout, RPC failure and malformed JSON all count as one failed tick.
    }
    this.hub = smoothCodexTelemetry(this, incoming);
    setShared("df.telemetry", this.hub);
    setShared("df.roles", this.hub?.roles ?? null);
    setShared("df.codexFallback", this.codexFallback);
  }

  async refreshState() {
    try {
      this.state = await fetchLiveDf3State(DFC);
    } catch {
      this.state = null;
    }
  }

  async refreshEvents() {
    const after = eventCursor();
    const page = await fetchFactoryEvents(after ?? "0:0", DFC);
    if (!page?.nextCursor) return;
    // A second view or a slower overlapping poll may have advanced the cursor.
    let current = eventCursor();
    if (after === null) {
      // Only the first successful read establishes a silent baseline.
      if (current === null) setShared(EVENT_CURSOR, page.nextCursor);
      return;
    }
    if (current === null || compareCursors(page.nextCursor, current) <= 0) return;
    // The server may return only recent_events for after=0:0. Once the Book
    // was observed empty, those events are new.
    const events = after === "0:0" && !page.events.length ? page.recent : page.events;
    // Retry a malformed page instead of acknowledging an undeliverable event.
    if (events.some((event) => !event.cursor)) return;
    for (const { cursor, title, body, level } of events) {
      if (compareCursors(cursor, current) <= 0 || compareCursors(cursor, page.nextCursor) > 0) continue;
      setShared(EVENT_CURSOR, cursor);
      current = cursor;
      notify({ title, body, level, timeout: 4500 });
    }
    // Transactions with no projected events also advance.
    if (current !== page.nextCursor) setShared(EVENT_CURSOR, page.nextCursor);
  }

  toggleFactoryMap(tab) {
    if (tab) setShared("df.mapTab", tab);
    run("layout.select", { stack: "panel-body", child: "factory-map" });
    run("layout.show", { id: "panel" });
  }

  render() {
    const t = theme();
    const space = spaces().find((s) => s.active);
    const tasks = this.state?.tasks ?? [];
    const running = tasks.filter((task) => ACTIVE_STATUSES.has(task.status));
    const queued = this.state?.queue.length ?? 0;
    const needsYou = (this.state?.openQuestions.length ?? 0) + (this.state?.specDecisionCount ?? 0);
    const queueText = this.state ? `${running.length} running · ${queued} queued` : "dfc offline";
    const active = activeNativeIdentity(space);
    const localTasks = spaceTasks(this.state, space, running);
    const live = activeRun(this.state, space, active, localTasks);
    const identity = live ? { tab: active.tab, taskId: live.task, role: live.role } : active;
    const session = matchSpaceSession(this.hub?.sessions, space, identity);
    const selected = live?.task ?? active.taskId ?? sessionIdentity(session).taskId;
    const activeTask = selected ? localTasks.find((task) => task.id === selected)
      : localTasks.length === 1 ? localTasks[0] : null;
    const providers = this.hub?.quotas?.providers;
    const windows = this.hub?.agyQuota?.windows ??
      (Array.isArray(providers) ? providers.find((p) => p?.id === "antigravity")?.windows : null);
    const quotaPart = (label) => {
      const win = Array.isArray(windows) ? windows.find((w) => w?.label === label && Number.isFinite(w.remPct)) : null;
      return win ? `${label} ${Math.round(win.remPct)}%` : null;
    };
    const quotaText = [quotaPart("Gemini 5h"), quotaPart("Gemini 7d")].filter(Boolean).join(" · ") || "Quota unavailable";

    const pct = session?.ctxPct ?? live?.ctxPct;
    const ctx = Number.isFinite(pct) ? `${Math.round(pct)}%` : "—";
    const modelText = `${shortModel(live?.model || session?.model) || "Model unavailable"} · ctx ${ctx}`;
    const machine = space ? machineName(space.machine) : null;
    const hostText = !space ? "Host unavailable" : machine === "local" ? "This computer" : machine;

    const pill = (id, text, onClick) => h_flex().id(id).px(7).h(20).rounded(5).items_center().min_w(0)
      .when(Boolean(onClick), el => el.cursor_pointer().hover(s => s.bg(t.hover)).on_click(onClick))
      .child(div().truncate().child(text));

    return h_flex()
      .size_full()
      .px(12)
      .gap(8)
      .items_center()
      .bg(t.chrome)
      .border_t(1)
      .border_color(t.border)
      .text_size(11.4)
      .text_color(t.muted)
      .child(pill("df-host-pill", hostText, null))
      .child(pill("df-ctx-pill", modelText, () => this.toggleFactoryMap("sessions")))
      .when(Boolean(activeTask), el => el.child(pill("df-active-task-pill", `${activeTask.id} · ${activeTask.title.slice(0, 48)}`,
        () => this.toggleFactoryMap(activeTask.request ? { request: activeTask.request } : "book"))))
      .child(pill("df-board-pill", queueText, () => this.toggleFactoryMap("queue")))
      .when(needsYou > 0, el =>
        el.child(pill("df-needs-you-pill", `Needs you · ${needsYou}`, () => this.toggleFactoryMap("needsYou"))))
      .child(pill("df-quota-pill", quotaText, () => this.toggleFactoryMap("fleet")));
  }
}
