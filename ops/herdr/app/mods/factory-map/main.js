// Unified Herdr GPUI Factory Map panel:
//   - Usage (default): Subscriptions + Pace/Forecast Trends + FinOps + Machines Sparklines
//   - Book (internal tab key "df3"): Live scrollable Darkfactory panel (Схема | Очередь | Машины | Книга)
//   - Sessions: Live Fleet Agent Sessions
//
// Keeps all 0-PII placeholders (__DF_SNAPSHOT_URL__, __DF_CONTROL_ROOM_URL__,
// __DF_WORKER_HOME__, and __DF_DF3_WEB_URL__ in df3-model.js) intact.

import { View, div, svg } from "gpui-kit";
import { h_flex, v_flex } from "gpui-base";
import { checking, exec, focused, machines, props, run, settings, setShared, shared, spaces } from "herdr";
import { safeLogText } from "./df3-model.js";
import { Df3Controller, fetchLiveDf3State, openDf3WebObservatory, resolveDf3WebUrl } from "./df3-view.js";

export { fetchLiveDf3State, normalizePiGeminiUltra, openDf3WebObservatory, resolveDf3WebUrl };

const MOD = "factory-map";
const ASSET = `mods/${MOD}`;
const TAB_NAME = "Factory Map";
const SNAPSHOT_URL = "__DF_SNAPSHOT_URL__";
const CONTROL_ROOM_URL = "__DF_CONTROL_ROOM_URL__";
const POLL_MS = 10000;
const PI_ULTRA_POLL_MS = 30_000;
const PI_ULTRA_STALE_MS = 120_000;
const PI_ULTRA_EXPIRE_MS = 10 * 60_000;
const PI_ULTRA_CLOCK_SKEW_MS = 60_000;
const PI_ULTRA_MODELS = ["gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-3.5-flash-lite", "gemini-helium"];
const WORKER_USAGE_FRESH_MS = 120_000; // GCE telemetry is polled once per minute.
const MONTH_LIMIT_EUR = 35.0;
const DAY_LIMIT_EUR = 2.0;

export const FACTORY_MAP_ENDPOINTS = Object.freeze({
  snapshotUrl: SNAPSHOT_URL,
  controlRoomUrl: CONTROL_ROOM_URL,
});

const DARK = {
  bg: "#000000", surface: "#181818", raised: "#1f1f1f", hover: "#262626",
  line: "#313131", text: "#ffffff", soft: "#d4d4d8", dim: "#9b9b9b", faint: "#686868",
  accent: "#e9a23b", accentBg: "#2f271c", done: "#3f7f57", doneText: "#70a784", doneBg: "#3f7f572e",
  danger: "#db6b67", dangerBg: "#db6b6724", region: "#18181880", card: "#181818", dot: "#31313160",
};
const LIGHT = {
  bg: "#faf8f5", surface: "#f3f1ed", raised: "#ece9e3", hover: "#e6e2da",
  line: "#00000022", text: "#1c1917", soft: "#292524", dim: "#66615b", faint: "#8c867e",
  accent: "#955f12", accentBg: "#fdf5e9", done: "#3f7f57", doneText: "#2f6745", doneBg: "#3f7f571c",
  danger: "#b5443e", dangerBg: "#b5443e1c", region: "#f3f1ed90", card: "#ffffff", dot: "#00000018",
};

const isLight = () => settings()?.dark === false;
const palette = () => (isLight() ? LIGHT : DARK);

function fmtK(n) {
  if (!Number.isFinite(n)) return "0";
  return n >= 1000 ? `${Math.round(n / 1000)}k` : String(n);
}

/* df-telemetry-v2: tps+slots */
function dfFmtTps(v) {
  return typeof v === "number" && Number.isFinite(v) && v > 0 ? `${v.toFixed(1)} t/s` : null;
}

function dfSlotBadge(s) {
  if (!s) return null;
  const sl = typeof s.slot === "number" ? `S${s.slot}` : String(s.slot || "").trim();
  const tid = s.taskId ? `#${s.taskId}` : "";
  return [sl, tid].filter(Boolean).join(" ") || null;
}

function finopsProvenanceBadge(prov) {
  if (!prov || typeof prov !== "object") return null;
  const source = prov.provenanceSource ?? prov.source;
  if (source === "bigquery_live") return { label: "BQ Live", tone: "done" };
  if (source === "vm_uptime_estimate") return { label: "VM est.", tone: "dim" };
  if (source === "metered_api_log") return { label: "API log", tone: "dim" };
  return null;
}

function execResultCode(result) {
  return result && typeof result === "object" && Number.isFinite(result.code) ? result.code : null;
}

function validPiCounts(counts) {
  return ["requests", "input", "cacheRead", "output"].every((key) =>
    Number.isSafeInteger(counts?.[key]) && counts[key] >= 0);
}

function validPiBucket(bucket) {
  return validPiCounts(bucket) && PI_ULTRA_MODELS.every((model) => validPiCounts(bucket.byModel?.[model]));
}

function normalizePiGeminiUltra(raw, nowMs = Date.now()) {
  if (raw?.id !== "pi-gemini-ultra" || !Number.isFinite(raw.collectedAtMs) ||
      raw.collectedAtMs > nowMs + PI_ULTRA_CLOCK_SKEW_MS) return null;
  const oauth = raw.oauth;
  if (!["connected", "expired", "disconnected"].includes(oauth?.status) || typeof oauth.hasRefresh !== "boolean" ||
      ((oauth.status === "connected" || oauth.expiresAtMs != null) && !Number.isFinite(oauth.expiresAtMs))) return null;
  if (!Number.isFinite(raw.daysLeft) || raw.daysLeft < 0 ||
      !["OK", "429 Exhausted"].includes(raw.rateLimitState) ||
      (raw.rateLimitState === "OK" ? raw.rateLimitUntilMs !== null : !Number.isFinite(raw.rateLimitUntilMs))) return null;
  return validPiBucket(raw.today) && validPiBucket(raw.pilot) ? raw : null;
}

function cleanHostName(name) {
  if (name === "cloud-bb-hub") return "cloud-hub";
  if (name === "cloud-bb-worker") return "cloud-worker";
  return name ?? "host";
}

export default class FactoryMap extends View {
  init(_props, cx) {
    const p = props() ?? {};
    this.expanded = Boolean(p.expanded);
    this.from = p.from ?? null;
    this.tab = p.tab === "book" || p.tab === "darkfactory" ? "df3" : ["fleet", "df3", "sessions"].includes(p.tab) ? p.tab : "fleet"; // DEFAULT: Usage ("fleet")
    this.snap = null;
    this.piGeminiUltra = null;
    this.error = null;
    this.wakingWorker = false;
    this.usageView = "overview";
    this.trendProvider = "opencode";
    this.trendWinIdx = 0;
    this.sleepConfirm = false;
    this.sleepingWorker = false;
    this.machineActionStatus = null;
    this.df3 = new Df3Controller({
      ownerKey: typeof p.ownerKey === "string" ? p.ownerKey : "",
      webUrl: typeof p.webUrl === "string" ? p.webUrl : "",
      selectTab: (space, tab) => this.navigateTab(space, tab),
    });

    if (checking()) return;
    // Concurrent non-blocking polling: snapshot/Usage and live Book update independently.
    cx.spawn(async (cx1) => {
      for (;;) {
        await this.refreshSnapshot();
        cx1.notify();
        await cx1.sleep(POLL_MS);
      }
    });
    cx.spawn(async (cx2) => {
      for (;;) {
        await this.refreshDf3(cx2);
        await cx2.sleep(POLL_MS);
      }
    });
    cx.spawn(async (poll) => {
      for (;;) {
        await this.refreshPiGeminiUltra();
        poll.notify();
        await poll.sleep(PI_ULTRA_POLL_MS);
      }
    });
  }

  async refreshPiGeminiUltra() {
    try {
      const result = await exec("node", ["__DF_WORKER_HOME__/.local/bin/pi-gemini-ultra-telemetry.mjs"],
        { on: "cloud-worker", timeout: 10000 });
      if (execResultCode(result) !== 0) return;
      const sample = normalizePiGeminiUltra(JSON.parse(result.stdout));
      if (sample) this.piGeminiUltra = sample;
    } catch {
      // Retain the last validated sample with its original collection time.
    }
  }

  ensureDf3() {
    if (!this.df3) this.df3 = new Df3Controller();
    return this.df3;
  }

  async refreshSnapshot() {
    try {
      const r = await fetch(SNAPSHOT_URL);
      if (r?.ok) {
        this.snap = await r.json();
        this.error = null;
      } else {
        this.error = `HTTP ${r?.status ?? "err"}`;
      }
    } catch {
      this.error = "Snapshot unreachable";
    }
  }

  async refreshDf3(cx) {
    await this.ensureDf3().refresh(cx);
  }

  async refresh() {
    await Promise.allSettled([this.refreshSnapshot(), this.refreshDf3()]);
  }

  async openWebObservatory() {
    return this.ensureDf3().openWebObservatory();
  }

  syncRequestedTab() {
    if (this.expanded) return;
    const req = shared("df.mapTab");
    if (!req) return;
    if (typeof req.request === "string" && req.request) {
      this.tab = "df3";
      this.ensureDf3().selectedReqId = req.request;
      this.df3.subtab = "schema";
    } else if (req === "needsYou") {
      this.tab = "df3";
      this.ensureDf3().subtab = "book";
    } else if (req === "queue") {
      this.tab = "df3";
      this.ensureDf3().subtab = "queue";
    } else if (req === "df3" || req === "book" || req === "darkfactory" || req === "map" || req === "board") {
      this.tab = "df3";
    } else if (req === "fleet" || req === "usage") {
      this.tab = "fleet";
    } else if (req === "sessions") {
      this.tab = "sessions";
    }
    setShared("df.mapTab", null);
  }

  isMachineReady(machineName) {
    if (!machineName) return true;
    const matches = machines().filter((x) => x.name === machineName);
    return matches.length === 1 && matches[0]?.layout === "ready";
  }

  // Control Plane UI tabs ALWAYS live on 24/7 cloud-hub (CTO) or local laptop —
  // NEVER on ephemeral sleeping cloud-worker!
  controlPlaneSpace() {
    const all = spaces();
    return (
      all.find((s) => s.name === "CTO" && this.isMachineReady(s.machine)) ??
      all.find((s) => (s.machine === "cloud-hub" || s.machine == null) && this.isMachineReady(s.machine)) ??
      all.find((s) => s.machine !== "cloud-worker" && this.isMachineReady(s.machine)) ??
      all.find((s) => s.active) ??
      all[0] ??
      null
    );
  }

  navigateTab(space, existingTab = null, newTabArgs = null) {
    if (!space?.id) return;
    const liveSpaces = spaces();
    const active = liveSpaces.find((item) => item.active);
    const pair = (owner, tab) => owner && tab ? { spaceId: owner.id, tabId: tab.id } : null;
    const source = pair(active, active?.tabs?.find((tab) => tab.active));
    const previous = pair(space, space.tabs?.find((tab) => tab.active));
    const target = existingTab?.id != null
      ? { spaceId: space.id, tabId: existingTab.id }
      : newTabArgs?.name ? { spaceId: space.id, tabName: newTabArgs.name } : null;
    if (!target) return;
    if (/^(?:DF|L2) #\d+$/.test(existingTab?.name)) {
      const open = shared("df.openFactoryTabs");
      const visible = Array.isArray(open) ? open.filter((pair) =>
        liveSpaces.some((s) => s.id === pair?.spaceId && s.tabs?.some((t) => t.id === pair.tabId))) : [];
      if (!visible.some((p) => p.spaceId === target.spaceId && p.tabId === target.tabId)) {
        setShared("df.openFactoryTabs", [...visible, target]);
      }
    }
    setShared("df.pendingNavigation", { kind: "open", source, previous, target, until: Date.now() + 1000 });
    run("space.select", { id: space.id });
    if (existingTab) run("tab.select", { id: existingTab.id });
    else if (newTabArgs) run("tab.new", newTabArgs);
  }

  toggleExpand() {
    const f = focused();
    if (this.expanded) {
      if (this.from && spaces().some((s) => s.tabs?.some((t) => t.id === this.from))) {
        run("tab.select", { id: this.from });
      }
      if (f?.tab) run("tab.close", { id: f.tab });
      run("layout.select", { stack: "panel-body", child: MOD });
      run("layout.show", { id: "panel" });
      return;
    }
    run("layout.hide", { id: "panel" });
    const hostSp = this.controlPlaneSpace();
    if (!hostSp) return;
    const existing = hostSp.tabs?.find((t) => t.name === TAB_NAME);
    this.navigateTab(hostSp, existing, {
      space: hostSp.id,
      name: TAB_NAME,
      mod: MOD,
      props: { expanded: true, from: f?.tab ?? null, tab: this.tab },
    });
  }

  activeSpace() {
    return spaces().find((s) => s.active) ?? null;
  }

  monoFont() {
    return settings()?.font_family || "JetBrains Mono";
  }

  uiTokens(c) {
    const light = isLight();
    return {
      cardBg: light ? "#ffffff" : "#151413",
      tileBg: light ? "#f4f1ec" : "#1e1d1b",
      border: light ? "#00000018" : "#2c2a27",
      track: light ? "#e8e3db" : "#292724",
      barCalm: light ? "#4c7d5e" : "#4a7c5d",
      barWarm: light ? "#8a8177" : "#9c9388",
      netBar: light ? "#4d7c8a" : "#6b93a8",
      netEmpty: light ? "#e3e0da" : "#262523",
      title: light ? "#1c1917" : "#ebe6df",
      hero: light ? "#141210" : "#faf7f2",
    };
  }

  fmtRate(bps) {
    if (bps == null || !Number.isFinite(bps)) return "0 B/s";
    if (bps < 1024) return `${Math.round(bps)} B/s`;
    if (bps < 1024 * 1024) return `${(bps / 1024).toFixed(1)} KiB/s`;
    return `${(bps / (1024 * 1024)).toFixed(1)} MiB/s`;
  }

  renderMetricHeader(c, iconFile, label, valueText) {
    const mono = this.monoFont();
    return h_flex().items_center().justify_between().gap(8)
      .child(
        h_flex().items_center().gap(6).min_w(0)
          .child(svg(`${ASSET}/${iconFile}`).size(13).flex_none().text_color(c.faint))
          .child(div().text_size(11.5).text_color(c.dim).truncate().child(label))
      )
      .child(div().text_size(11.5).font_family(mono).font_weight(500).text_color(c.text).whitespace_nowrap().child(valueText));
  }

  renderSparkline(c, samples, maxVal, barColor, emptyColor, height = 18, bars = 48, minPeak = 1024) {
    const N = bars;
    const raw = Array.isArray(samples) ? samples.slice(-N) : [];
    const pad = Math.max(0, N - raw.length);
    const vals = [...new Array(pad).fill(null), ...raw];
    const peak = maxVal > 0 ? maxVal : Math.max(minPeak, ...raw.filter((v) => typeof v === "number" && v > 0));
    const H = height;
    return h_flex().w_full().h(H).items_end().gap(1.5).children(
      vals.map((v) => {
        const active = typeof v === "number" && v > 0;
        const frac = active ? Math.min(1, v / peak) : 0;
        const px = active ? Math.max(2, Math.round(1.5 + frac * (H - 1.5))) : 1.5;
        return div().flex_1().h(px).rounded(1).bg(active ? barColor : emptyColor);
      })
    );
  }

  renderProvenancePill(c, u, mono, badge, id = null) {
    if (!badge) return null;
    const bg = badge.tone === "done" ? c.doneBg : badge.tone === "accent" ? c.accentBg : u.tileBg;
    const col = badge.tone === "done" ? c.doneText : badge.tone === "accent" ? c.accent : c.dim;
    const el = div()
      .px(5.5).py(1).rounded(4)
      .bg(bg)
      .text_size(9.5).font_family(mono).font_weight(500)
      .text_color(col)
      .whitespace_nowrap()
      .child(badge.label);
    return id ? el.id(id) : el;
  }

  finopsApiSpendInfo() {
    const totals = this.snap?.finops?.totals;
    const prov = this.snap?.finops?.provenance?.apiSpend ?? null;
    const usd = typeof totals?.api_spend_usd === "number" && Number.isFinite(totals.api_spend_usd)
      ? totals.api_spend_usd
      : null;
    const eur = typeof totals?.api_spend_eur === "number" && Number.isFinite(totals.api_spend_eur)
      ? totals.api_spend_eur
      : null;
    const present = (usd !== null && usd > 0) || (eur !== null && eur > 0) ||
      (usd !== null && Boolean(prov?.verified_at));
    if (!present) return null;
    return { usd: usd ?? 0, eur, badge: finopsProvenanceBadge(prov) };
  }

  renderScorecardCard(c, u, mono) {
    const factory = this.df3?.scorecard;
    const hilbert = this.snap?.scorecard?.hilbert;
    if (!factory && !hilbert) return null;
    const fmtNum = (v) => (typeof v === "number" && Number.isFinite(v) ? String(Math.round(v)) : "—");
    const fmtPct = (v) => (typeof v === "number" && Number.isFinite(v)
      ? (Math.abs(v - Math.round(v)) < 0.05 ? `${Math.round(v)}%` : `${v.toFixed(1)}%`)
      : "—");
    const fmtTok = (v) => (typeof v === "number" && Number.isFinite(v)
      ? (v >= 1_000_000 ? `${(v / 1_000_000).toFixed(1)}M` : v >= 1000 ? `${Math.round(v / 1000)}k` : String(Math.round(v)))
      : "—");
    const fmtUsd = (v) => (typeof v === "number" && Number.isFinite(v)
      ? (v > 0 && v < 0.01 ? `$${v.toFixed(4)}` : `$${v.toFixed(2)}`)
      : "—");

    const blocks = [];
    const renderWinRow = (winKey, primary, secondary) =>
      v_flex().px(8).py(5.5).gap(2.5).rounded(6).bg(u.tileBg)
        .child(
          h_flex().items_center().justify_between().gap(6)
            .child(div().text_size(9.8).font_family(mono).font_weight(600).text_color(c.dim).whitespace_nowrap().child(winKey))
            .child(div().flex_1().min_w(0).text_size(10.2).font_family(mono).text_color(u.hero).truncate().child(primary))
        )
        .child(div().text_size(9.8).font_family(mono).text_color(c.faint).truncate().child(secondary));

    if (factory) {
      const fRows = ["24h", "7d"]
        .filter((k) => factory[k])
        .map((k) => {
          const w = factory[k];
          const primary = `${fmtNum(w.accepted)} accepted · ${fmtNum(w.intermediate)} intermediate · ${fmtNum(w.published)} published`;
          const cost = w.unmetered ? "unmetered subscription" : fmtUsd(w.costUsd);
          const secondary = `${fmtPct(w.firstPassPct)} first pass · ${fmtTok(w.tokens)} tok · ${cost}`;
          return renderWinRow(k, primary, secondary);
        });
      if (fRows.length) {
        blocks.push(
          v_flex().gap(5)
            .child(div().text_size(10.2).font_weight(500).text_color(c.soft).child("Factory"))
            .children(fRows)
        );
      }
    }

    if (hilbert && typeof hilbert === "object") {
      const hRows = ["24h", "7d"]
        .filter((k) => hilbert[k] && typeof hilbert[k] === "object")
        .map((k) => {
          const w = hilbert[k];
          const primary = `${fmtNum(w.turns)} turns · ${fmtNum(w.tool_calls)} tools · ${fmtPct(w.cache_hit_pct)} cache`;
          const secondary = `${fmtTok(w.tokens)} tok · API ${fmtUsd(w.api_equivalent_usd)} · pocket ${fmtUsd(w.pocket_usd)}`;
          return renderWinRow(k, primary, secondary);
        });
      if (hRows.length) {
        blocks.push(
          v_flex().gap(5)
            .child(div().text_size(10.2).font_weight(500).text_color(c.soft).child("Hilbert"))
            .children(hRows)
        );
      }
    }

    if (!blocks.length) return null;
    return v_flex()
      .id("scorecard-card")
      .p(11).gap(8).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
      .child(
        h_flex().items_center().justify_between().gap(6)
          .child(div().text_size(10.5).font_weight(500).text_color(c.dim).child("Scorecard"))
          .child(div().text_size(9.8).font_family(mono).text_color(c.faint).whitespace_nowrap().child("24h / 7d"))
      )
      .children(blocks);
  }

  renderBar(c, label, valueText, pct, color, badge = null) {
    const u = this.uiTokens(c);
    const mono = this.monoFont();
    const clamped = Math.max(0, Math.min(100, Number.isFinite(pct) ? pct : 0));
    return v_flex().gap(5)
      .child(
        h_flex().items_center().justify_between().gap(8)
          .child(
            h_flex().items_center().gap(6).min_w(0)
              .child(div().text_size(11.5).text_color(c.soft).truncate().child(label))
              .when(Boolean(badge), (el) => el.child(this.renderProvenancePill(c, u, mono, badge)))
          )
          .child(div().text_size(11).font_family(mono).text_color(c.dim).whitespace_nowrap().child(valueText))
      )
      .child(
        div().w_full().h(6).rounded(3).bg(u.track)
          .when(clamped > 0, (el) => el.child(div().h_full().w(`${Math.max(3, Math.round(clamped))}%`).rounded(3).bg(color)))
      );
  }

  snapshotFresh() {
    if (this.error || !this.snap?.ts) return false;
    const rawTs = this.snap.ts;
    const ts = typeof rawTs === "number" ? rawTs : Date.parse(rawTs);
    if (!Number.isFinite(ts)) return false;
    const age = Date.now() - ts;
    return age >= 0 && age <= POLL_MS * 2;
  }

  workerMachineState() {
    const machineMatches = machines().filter((machineInfo) => machineInfo?.name === "cloud-worker");
    const vmMatches = (this.snap?.finops?.computeVms ?? []).filter((item) => ["cloud-bb-worker", "cloud-worker"].includes(String(item?.id ?? item?.name ?? "")));
    const machine = machineMatches.length === 1 ? machineMatches[0] : null;
    const vm = vmMatches.length === 1 ? vmMatches[0] : null;
    const state = String(vm?.state ?? vm?.status ?? vm?.powerState ?? vm?.power_state ?? "").toLowerCase();
    const rawUsageTs = vm?.usageUpdatedAt ?? vm?.usage_updated_at ?? vm?.sampledAt ?? vm?.sampled_at ?? null;
    const usageTs = typeof rawUsageTs === "number" ? rawUsageTs : Date.parse(rawUsageTs);
    const usageAge = Number.isFinite(usageTs) ? Date.now() - usageTs : Infinity;
    const stopped = ["stopped", "terminated", "suspended"].includes(state);
    const machineReady = machine?.layout === "ready";
    const consistent = Boolean(machine && vm) && (
      (state === "running" && machineReady) ||
      (stopped && typeof machine?.layout === "string" && !machineReady)
    );
    return {
      machine,
      vm,
      state,
      metered: vm?.source === "metered",
      ready: machineReady && state === "running",
      fresh: this.snapshotFresh() && usageAge >= 0 && usageAge <= WORKER_USAGE_FRESH_MS,
      consistent,
      exact: machineMatches.length === 1 && vmMatches.length === 1,
    };
  }

  factoryIdle() {
    if (this.snap?.boardStatus?.ok !== true) return false;
    if (!Array.isArray(this.snap?.slots) || !Array.isArray(this.snap?.running) || !Array.isArray(this.snap?.activeTrees)) return false;
    if (this.snap.slots.length || this.snap.running.length) return false;
    return !this.snap.activeTrees.some((tree) => ["running", "working", "active", "in_progress", "rework"].includes(String(tree?.status ?? "").toLowerCase()));
  }

  workerVmIdle() {
    const vm = this.workerMachineState().vm;
    if (!vm) return false;
    let observedZero = false;
    const fields = [
      ["activeTasks", "active_tasks", "activeTaskCount", "active_task_count"],
      ["activeSlots", "active_slots", "activeSlotCount", "active_slot_count"],
      ["claimedTasks", "claimed_tasks", "claimedTaskCount", "claimed_task_count"],
    ];
    for (const aliases of fields) {
      for (const field of aliases.filter((name) => vm[name] != null)) {
        const value = vm[field];
        if (Array.isArray(value)) return false;
        if (!Number.isInteger(value) || value < 0) return false;
        if (value > 0) return false;
        observedZero = true;
      }
    }
    return observedZero;
  }

  canWakeWorker() {
    const state = this.workerMachineState();
    return state.exact && state.consistent && state.fresh && state.metered && ["stopped", "terminated", "suspended"].includes(state.state);
  }

  canSleepWorker() {
    const state = this.workerMachineState();
    return state.exact && state.consistent && state.fresh && state.metered && state.ready && state.state === "running" && this.workerVmIdle() && this.factoryIdle();
  }

  wakeWorker(cx) {
    if (this.wakingWorker) return;
    if (!this.canWakeWorker()) {
      this.machineActionStatus = "wake unavailable: worker VM state is not a fresh stopped/terminated/suspended metered state";
      cx?.notify?.();
      return;
    }
    this.wakingWorker = true;
    this.machineActionStatus = "wake requested";
    cx?.notify?.();
    cx?.spawn?.(async (cx2) => {
      try {
        const result = await exec("__DF_WORKER_HOME__/.local/bin/df-wake-worker", [], { on: "cloud-brain", timeout: 12000 });
        const code = execResultCode(result);
        this.machineActionStatus = code === 0 ? "wake command accepted" : `wake failed with status ${code ?? "unknown"}`;
      } catch (error) {
        this.machineActionStatus = `wake failed: ${safeLogText(error?.message ?? error, 160)}`;
      }
      await cx2.sleep?.(30000);
      this.wakingWorker = false;
      cx2.notify?.();
    });
  }

  requestSleepWorker(cx) {
    if (!this.canSleepWorker()) {
      this.machineActionStatus = "sleep unavailable: worker is not verified running, ready and idle from a fresh snapshot";
      cx?.notify?.();
      return;
    }
    this.sleepConfirm = true;
    this.machineActionStatus = "confirm worker VM stop";
    cx?.notify?.();
  }

  cancelSleepWorker(cx) {
    this.sleepConfirm = false;
    this.machineActionStatus = "worker stop cancelled";
    cx?.notify?.();
  }

  confirmSleepWorker(cx) {
    if (this.sleepingWorker) return;
    if (!this.sleepConfirm || !this.canSleepWorker()) {
      this.sleepConfirm = false;
      this.machineActionStatus = "sleep rejected: worker state changed or snapshot is stale";
      cx?.notify?.();
      return;
    }
    this.sleepingWorker = true;
    this.sleepConfirm = false;
    this.machineActionStatus = "graceful worker stop requested";
    cx?.notify?.();
    cx?.spawn?.(async (cx2) => {
      let markerArmed = false;
      try {
        const markRes = await exec("__DF_WORKER_HOME__/.local/bin/df-sleep-worker", [], { on: "cloud-brain", timeout: 12000 });
        const markCode = execResultCode(markRes);
        if (markCode !== 0) {
          this.machineActionStatus = `worker sleep marker failed with status ${markCode ?? "unknown"}`;
        } else {
          markerArmed = true;
          const result = await exec("sudo", ["-n", "systemctl", "--no-ask-password", "--no-block", "poweroff"], { on: "cloud-worker", timeout: 12000 });
          const code = execResultCode(result);
          if (code === 0) {
            this.machineActionStatus = "graceful worker stop accepted";
          } else {
            await exec("__DF_WORKER_HOME__/.local/bin/df-sleep-worker", ["--clear"], { on: "cloud-brain", timeout: 8000 }).catch(() => {});
            this.machineActionStatus = `worker stop failed with status ${code ?? "unknown"}`;
          }
        }
      } catch (error) {
        if (markerArmed) {
          await exec("__DF_WORKER_HOME__/.local/bin/df-sleep-worker", ["--clear"], { on: "cloud-brain", timeout: 8000 }).catch(() => {});
        }
        this.machineActionStatus = `worker stop failed: ${safeLogText(error?.message ?? error, 160)}`;
      }
      this.sleepingWorker = false;
      cx2.notify?.();
    });
  }

  jumpToSpace(spaceName, hostName) {
    const all = spaces();
    const hit =
      all.find((s) => String(s.name ?? "").toLowerCase() === String(spaceName ?? "").toLowerCase() && (!hostName || s.machine === hostName)) ??
      all.find((s) => String(s.name ?? "").toLowerCase() === String(spaceName ?? "").toLowerCase());
    if (hit) run("space.select", { id: hit.id });
  }

  fmtAge(sec) {
    if (!Number.isFinite(sec)) return "—";
    if (sec < 60) return `${Math.round(sec)}s ago`;
    const m = Math.floor(sec / 60);
    if (m < 60) return `${m}m ago`;
    const h = Math.floor(m / 60);
    return `${h}h ${m % 60}m ago`;
  }

  renderSessionCard(c, s, showJump = false) {
    const hasCtx = typeof s.ctxPct === "number";
    const hasCache = typeof s.cachePct === "number";
    const harnessLabel = String(s.harness ?? "agent").toUpperCase();
    return v_flex().p(11).gap(8).rounded(10).bg(c.surface).border(1).border_color(s.warn ? c.accent : c.line)
      .child(
        h_flex().items_center().justify_between().gap(8)
          .child(
            h_flex().items_center().gap(7).min_w(0)
              .child(div().size(7).rounded(4).flex_none().bg(s.warn ? c.accent : s.cacheWarm ? c.done : c.faint))
              .child(div().text_size(12.3).font_weight(600).text_color(c.text).truncate().child(s.role ?? s.space ?? "Agent"))
              .child(div().px(5).py(1).rounded(4).bg(c.raised).text_size(10).text_color(c.dim).child(harnessLabel))
              .when(Boolean(dfSlotBadge(s)), (el) =>
                el.child(
                  div().px(5).py(1).rounded(4).bg(c.accentBg).text_size(10).font_weight(600).text_color(c.accent)
                    .child(dfSlotBadge(s))
                )
              )
              .child(div().text_size(11).text_color(c.soft).truncate().child(s.model ?? "unknown"))
          )
          .child(
            h_flex().items_center().gap(6).flex_none()
              .when(Boolean(dfFmtTps(s.tokPerSec)), (el) =>
                el.child(
                  div().px(6).py(1.5).rounded(5).text_size(10.2)
                    .bg(c.raised).text_color(c.soft)
                    .child(dfFmtTps(s.tokPerSec))
                )
              )
              .child(
                div().px(6).py(1.5).rounded(5).text_size(10.2)
                  .bg(s.warn ? c.accentBg : s.cacheWarm ? c.doneBg : c.raised)
                  .text_color(s.warn ? c.accent : s.cacheWarm ? c.doneText : c.dim)
                  .child(s.cacheWarm ? `warm · ${this.fmtAge(s.ageSec)}` : this.fmtAge(s.ageSec))
              )
              .when(showJump, (el) =>
                el.child(
                  div()
                    .id(`jump-sess-${String(s.id ?? s.space).replace(/[^a-zA-Z0-9_-]/g, "_")}`)
                    .px(7).py(2).rounded(5).bg(c.raised).border(1).border_color(c.line)
                    .text_size(10.4).text_color(c.accent).cursor_pointer()
                    .hover((st) => st.bg(c.hover).border_color(c.accent))
                    .on_click(() => this.jumpToSpace(s.space, s.host))
                    .child(`${s.space} ↗`)
                )
              )
          )
      )
      .when(Boolean(s.title), (el) => el.child(div().text_size(11.2).text_color(c.dim).truncate().child(s.title)))
      .when(hasCtx, (el) =>
        el.child(this.renderBar(c, "Context window", `${s.ctxPct}% (${fmtK(s.totalIn)} / ${fmtK(s.maxCtx)})`, s.ctxPct, s.ctxPct >= 75 ? c.accent : c.done))
      )
      .when(hasCache, (el) =>
        el.child(this.renderBar(c, "Prompt cache hit", `${s.cachePct}%${s.compactions ? ` · ${s.compactions} compactions` : ""}`, s.cachePct, s.cachePct < 50 ? c.accent : c.done))
      )
      .when(!hasCtx, (el) =>
        el.child(
          h_flex().items_center().justify_between().gap(8)
            .child(div().text_size(11).text_color(c.dim).child(s.msgCount != null ? `${s.msgCount} messages · window ${fmtK(s.maxCtx)}` : `window ${fmtK(s.maxCtx)}`))
            .child(div().text_size(10.5).text_color(c.faint).child("CLI does not expose token/cache counters"))
        )
      );
  }

  renderSessionsView(c) {
    const hub = shared("df.telemetry");
    const sessions = hub?.sessions ?? [];
    const sp = this.activeSpace();
    const spName = String(sp?.name ?? "").toLowerCase();
    const activeMatch =
      sessions.find((s) => String(s.space ?? "").toLowerCase() === spName && (!s.host || s.host === sp?.machine)) ??
      sessions.find((s) => String(s.space ?? "").toLowerCase() === spName) ??
      null;

    const section = (title, children) =>
      v_flex().p(13).gap(10).rounded(12).bg(c.card).border(1).border_color(c.line)
        .child(div().text_size(11).font_weight(600).text_color(c.faint).child(title.toUpperCase()))
        .children(children);

    return v_flex()
      .id("sessions-scroll")
      .flex_1()
      .min_h(0)
      .w_full()
      .px(14)
      .pt(14)
      .pb(36)
      .gap(12)
      .bg(c.bg)
      .overflow_y_scroll()
      .when(Array.isArray(hub?.slots) && hub.slots.some((sl) => sl && (sl.active || sl.taskId)), (el) =>
        el.child(
          section(
            `Worker Slots (${(hub?.slots ?? []).filter((sl) => sl?.active).length}/${(hub?.slots ?? []).length} active)`,
            [
              h_flex().gap(6).flex_wrap().children(
                (hub?.slots ?? []).map((sl) => {
                  const badge = dfSlotBadge(sl) ?? String(sl.slot ?? "S?");
                  const tps = dfFmtTps(sl.tokPerSec);
                  const ctxTxt = typeof sl.ctxPct === "number" ? `${Math.round(sl.ctxPct)}%` : null;
                  const meta = [ctxTxt, tps].filter(Boolean).join(" · ");
                  return h_flex()
                    .px(8)
                    .py(4)
                    .gap(6)
                    .items_center()
                    .rounded(7)
                    .bg(sl.active ? c.accentBg : c.surface)
                    .border(1)
                    .border_color(sl.active ? c.accent : c.line)
                    .child(div().size(6).rounded(3).bg(sl.active ? c.done : c.faint))
                    .child(div().text_size(11).font_weight(600).text_color(sl.active ? c.text : c.dim).child(badge))
                    .when(Boolean(meta), (el2) =>
                      el2.child(div().text_size(10.4).text_color(c.dim).child(meta))
                    );
                })
              ),
            ]
          )
        )
      )
      .child(
        section(`Active Space · ${sp?.name ?? "None"}`, activeMatch
          ? [this.renderSessionCard(c, activeMatch, false)]
          : [div().text_size(12).text_color(c.dim).child(`No recent agent session detected in ${sp?.name ?? "this space"} (last 24h). Switch to a space running agy, pi, or devin.`)]
        )
      )
      .child(
        section(`All Fleet Agent Sessions (${sessions.length})`, sessions.length
          ? sessions.map((s) => this.renderSessionCard(c, s, true))
          : [div().text_size(12).text_color(c.dim).child("Waiting for session telemetry from cloud-hub & cloud-worker…")]
        )
      );
  }

  fmtShortDate(ms) {
    if (!Number.isFinite(ms)) return "";
    const d = new Date(ms);
    const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
    return `${months[d.getMonth()]} ${d.getDate()}`;
  }

  fmtShortTime(ms) {
    if (!Number.isFinite(ms)) return "";
    const d = new Date(ms);
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    return `${hh}:${mm}`;
  }

  parseResetInMs(str) {
    if (!str) return null;
    let total = 0;
    const dm = String(str).match(/(\d+)d/);
    const hm = String(str).match(/(\d+)h/);
    const mm = String(str).match(/(\d+)m/);
    if (dm) total += Number(dm[1]) * 86400000;
    if (hm) total += Number(hm[1]) * 3600000;
    if (mm) total += Number(mm[1]) * 60000;
    return total > 0 ? total : null;
  }

  inferWindowSec(label = "") {
    const s = String(label).toLowerCase();
    if (/month|30d/.test(s)) return 30 * 86400;
    if (/7d|week/.test(s)) return 7 * 86400;
    if (/daily|24h/.test(s)) return 86400;
    const m = s.match(/\b(\d+)h\b/);
    if (m) return Number(m[1]) * 3600;
    return 5 * 3600;
  }

  computeWindowPace(w) {
    const nowMs = Date.now();
    const usedPct = Math.max(0, Math.min(100, Number(w?.usedPct ?? (100 - Number(w?.remPct ?? 100)))));
    const remPct = Math.max(0, Math.min(100, Number(w?.remPct ?? (100 - usedPct))));
    const winSec = Number(w?.windowSec) > 0 ? Number(w.windowSec) : this.inferWindowSec(w?.label);
    const winMs = winSec * 1000;
    let resetAtMs = Number(w?.resetAtMs);
    if (!Number.isFinite(resetAtMs) || resetAtMs <= nowMs) {
      const remMsFallback = this.parseResetInMs(w?.resetIn);
      resetAtMs = remMsFallback ? nowMs + remMsFallback : null;
    }
    const remMs = resetAtMs ? Math.max(0, resetAtMs - nowMs) : null;
    const startMs = resetAtMs ? resetAtMs - winMs : null;
    const elapsedMs = remMs != null ? Math.max(0, winMs - remMs) : null;
    const elapsedFrac = elapsedMs != null && winMs > 0 ? Math.min(0.99, Math.max(0.03, elapsedMs / winMs)) : null;
    const isShort = winSec <= 86400;
    const minElapsedMs = isShort ? 600_000 : winSec <= 8 * 86400 ? 6 * 3_600_000 : 24 * 3_600_000;
    const warmingUp = usedPct > 0.1 && usedPct < 85 && elapsedMs != null && elapsedMs < minElapsedMs;
    const highUsageAtReset = !isShort && usedPct >= 85 && elapsedMs === 0;
    let ratePerDay = null;
    let ratePerHour = null;
    let projectedEndPct = usedPct;
    let hitAtMs = null;
    let msToCap = null;
    if (elapsedMs > 0 && usedPct > 0.1 && (elapsedMs >= minElapsedMs || (!isShort && usedPct >= 85))) {
      const ratePerMs = usedPct / elapsedMs;
      ratePerDay = ratePerMs * 86400000;
      ratePerHour = ratePerMs * 3600000;
      projectedEndPct = Math.round(ratePerMs * winMs);
      if (usedPct >= 100) {
        msToCap = 0;
        hitAtMs = nowMs;
      } else if (projectedEndPct > 100) {
        msToCap = (100 - usedPct) / ratePerMs;
        hitAtMs = nowMs + msToCap;
      }
    }
    const hitsCap = projectedEndPct > 100 || usedPct >= 100 || highUsageAtReset;
    const urgent = hitsCap && (remPct <= 25 || (msToCap != null && msToCap <= 48 * 3600000));
    return {
      usedPct, remPct, winSec, winMs, isShort,
      nowMs, startMs, resetAtMs, remMs, elapsedMs, elapsedFrac,
      ratePerDay, ratePerHour, projectedEndPct,
      hitsCap, urgent, hitAtMs, msToCap, warmingUp, highUsageAtReset,
    };
  }

  renderForecastChart(c, u, mono, { bars, nowIdx, yMax, capValue, capLabel, hitsCap, axisLabels, footerLeft }) {
    const H = 76;
    const safeMax = Math.max(capValue || 100, yMax || 100);
    const capTopPx = Math.max(4, Math.min(H - 6, Math.round((1 - (capValue / safeMax)) * H)));
    const light = isLight();
    const limitLineColor = light ? "#00000036" : "#ffffff30";
    const fcColor = hitsCap ? (light ? "#c7811c88" : "#e9a23b7a") : (light ? "#4c7d5e58" : "#4a7c5d66");
    const fcOverColor = light ? "#c7811cc4" : "#e9a23bb8";
    const nowColor = c.doneText;

    return v_flex().gap(7)
      .child(
        div().relative().w_full().h(H)
          .child(
            div().absolute().left(0).top(capTopPx).w_full().h(1).bg(limitLineColor)
          )
          .when(Boolean(capLabel), (el) =>
            el.child(
              div().absolute().left(2).top(Math.max(0, capTopPx - 12))
                .text_size(9).font_family(mono).text_color(c.faint)
                .child(capLabel)
            )
          )
          .child(
            h_flex().w_full().h(H).items_end().gap(2).children(
              bars.map((b) => {
                if (b.kind === "pending") return div().flex_1();
                const v = Math.max(0, Math.min(safeMax, Number(b.val) || 0));
                const px = v > 0 ? Math.max(2, Math.round((v / safeMax) * (H - 2))) : 1.5;
                let col = u.barCalm;
                if (b.kind === "now") col = nowColor;
                else if (b.kind === "forecast") {
                  if (b.isHit) col = c.accent;
                  else col = v >= capValue ? fcOverColor : fcColor;
                } else if (v <= 0) col = u.track;
                return div().flex_1().h(px).rounded(1.5).bg(col);
              })
            )
          )
      )
      .when(Array.isArray(axisLabels) && axisLabels.length > 0, (el) =>
        el.child(
          h_flex().w_full().px(4).py(3).rounded(5).bg(u.tileBg).items_center().justify_between().gap(4).children(
            axisLabels.map((lbl) =>
              div().text_size(9.5).font_family(mono).text_color(lbl.tone ?? c.faint).whitespace_nowrap().child(lbl.text)
            )
          )
        )
      )
      .child(
        h_flex().items_center().justify_between().gap(8).flex_wrap()
          .child(div().text_size(10).font_family(mono).text_color(c.dim).truncate().child(footerLeft || ""))
          .child(
            h_flex().items_center().gap(9).flex_none()
              .child(
                h_flex().items_center().gap(4)
                  .child(div().w(6).h(6).rounded(2).bg(u.barCalm))
                  .child(div().text_size(9.5).text_color(c.faint).child("Usage"))
              )
              .child(
                h_flex().items_center().gap(4)
                  .child(div().w(6).h(6).rounded(2).bg(hitsCap ? c.accent : fcColor))
                  .child(div().text_size(9.5).text_color(c.faint).child("Forecast"))
              )
              .child(
                h_flex().items_center().gap(4)
                  .child(div().w(8).h(1.5).bg(limitLineColor))
                  .child(div().text_size(9.5).text_color(c.faint).child("Limit"))
              )
          )
      );
  }

  renderTrendsView(c, u, mono, { providers, hub, todayActual, monthActual, effMonthCap, monthProj }) {
    const cleanWin = (lbl = "") =>
      String(lbl)
        .replace(/^(OpenCode|Devin|Codex|Gemini|Claude\/GPT)\s+/i, "")
        .replace(/^Weekly$/i, "7d")
        .replace(/^Monthly$/i, "30d")
        .replace(/^Daily$/i, "Daily")
        .trim();
    const displayLabel = (pr) => (pr.id === "codex" ? "Codex" : pr.id === "antigravity" ? "Antigravity" : pr.id === "devin" ? "Devin" : pr.id === "opencode" ? "OpenCode" : pr.label);
    const primaryWinOf = (pr) => {
      const ws = pr?.windows ?? [];
      if (!ws.length) return null;
      return (
        ws.find((w) => /month|30d/i.test(w.label)) ??
        ws.find((w) => /gemini.*7d/i.test(w.label)) ??
        ws.find((w) => /7d|week/i.test(w.label)) ??
        ws[ws.length - 1]
      );
    };

    const byId = new Map(providers.map((p) => [p.id, p]));
    const isPaidActive = (pr) => Boolean(
      pr && pr.status === "ok" && Array.isArray(pr.windows) && pr.windows.length > 0 && !/^free$/i.test(String(pr.plan || "").trim())
    );
    const tabDefs = [
      { id: "opencode", label: "OpenCode", pr: isPaidActive(byId.get("opencode")) ? byId.get("opencode") : null },
      { id: "devin", label: "Devin", pr: isPaidActive(byId.get("devin")) ? byId.get("devin") : null },
      { id: "codex", label: "Codex", pr: byId.get("codex") },
      { id: "antigravity", label: "Antigravity", pr: byId.get("antigravity") },
      { id: "cloud", label: "Cloud €", pr: null },
    ].filter((t) => t.id === "cloud" || Boolean(t.pr));

    const activeId = tabDefs.some((t) => t.id === this.trendProvider) ? this.trendProvider : (tabDefs[0]?.id ?? "cloud");
    const activeTab = tabDefs.find((t) => t.id === activeId);

    const pillStrip = h_flex().gap(5).flex_wrap().children(
      tabDefs.map((t) => {
        const on = t.id === activeId;
        const pWin = t.pr ? primaryWinOf(t.pr) : null;
        const pPace = pWin ? this.computeWindowPace(pWin) : null;
        const dotCol = t.id === "cloud"
          ? (monthActual > effMonthCap ? c.danger : u.barCalm)
          : (pPace?.remPct <= 12 ? c.danger : pPace?.urgent ? c.accent : u.barCalm);
        return h_flex()
          .id(`trend-src-${t.id}`)
          .px(8.5).py(4).gap(5).items_center().rounded(6).cursor_pointer()
          .bg(on ? c.raised : u.cardBg)
          .border(1)
          .border_color(on ? c.accent : u.border)
          .hover((s) => s.border_color(on ? c.accent : c.dim))
          .on_click((_e, cx) => {
            this.trendProvider = t.id;
            this.trendWinIdx = -1;
            cx.notify();
          })
          .child(div().size(5.5).rounded(3).flex_none().bg(dotCol))
          .child(div().text_size(10.8).font_weight(on ? 600 : 400).text_color(on ? c.text : c.dim).whitespace_nowrap().child(t.label));
      })
    );

    let mainCard;
    if (activeId === "cloud") {
      const sd = this.snap?.finops?.spendDynamics ?? {};
      const hubSpend = hub?.cloudSpendHistory ?? {};
      const dailyRows = Array.isArray(sd.series) && sd.series.length > 0
        ? sd.series.map((x) => ({ label: x.date, val: Number(x.eur) || 0 }))
        : (Array.isArray(hubSpend.daily) ? hubSpend.daily.map((x) => ({ label: x.date, val: Number(x.eur) || 0 })) : []);
      const now = new Date();
      const dayOfMonth = now.getDate();
      const daysInMonth = new Date(now.getFullYear(), now.getMonth() + 1, 0).getDate();
      const avgDay = Number.isFinite(Number(sd.avgDailyEur)) && Number(sd.avgDailyEur) > 0
        ? Number(sd.avgDailyEur)
        : (dayOfMonth > 0 ? monthActual / dayOfMonth : todayActual);
      const projMo = Number.isFinite(Number(sd.projectedMonthEur ?? monthProj))
        ? Number(sd.projectedMonthEur ?? monthProj)
        : avgDay * daysInMonth;
      const pctOfCap = effMonthCap > 0 ? Math.round((monthActual / effMonthCap) * 100) : 0;
      const hitsCap = projMo > effMonthCap;

      const N = 30;
      const nowIdx = Math.max(1, Math.min(N - 2, Math.round(((dayOfMonth - 1) / Math.max(1, daysInMonth - 1)) * (N - 1))));
      const bars = [];
      for (let i = 0; i < N; i++) {
        if (i <= nowIdx) {
          const frac = nowIdx > 0 ? i / nowIdx : 1;
          bars.push({ val: monthActual * frac, kind: i === nowIdx ? "now" : "actual" });
        } else {
          const frac = (i - nowIdx) / Math.max(1, N - 1 - nowIdx);
          const v = monthActual + (projMo - monthActual) * frac;
          bars.push({ val: v, kind: "forecast", isHit: false });
        }
      }
      const yMax = Math.max(effMonthCap * 1.1, projMo * 1.15, 10);
      const monthName = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"][now.getMonth()];
      const axisLabels = [
        { text: `${monthName} 1` },
        { text: `Today €${monthActual.toFixed(2)}`, tone: c.doneText },
        { text: `${monthName} ${daysInMonth}` },
      ];
      const statusText = hitsCap
        ? `On pace for €${projMo.toFixed(2)}/mo · exceeds €${effMonthCap.toFixed(2)} credit`
        : `Safe · proj €${projMo.toFixed(2)}/mo · €0 out of pocket`;
      const cloudBadge = finopsProvenanceBadge(
        sd.provenance ?? this.snap?.finops?.totals?.provenance ?? this.snap?.finops?.provenance?.billing
      );
      const todayCloudBadge = finopsProvenanceBadge(
        this.snap?.finops?.totals?.todayProvenance ??
        this.snap?.finops?.provenance?.todaySpend ??
        this.snap?.finops?.provenance?.vmSpend ??
        sd.provenance ?? this.snap?.finops?.totals?.provenance ?? this.snap?.finops?.provenance?.billing
      );
      const todayBadgeNote = todayCloudBadge && (!cloudBadge || todayCloudBadge.label !== cloudBadge.label)
        ? ` (${todayCloudBadge.label})`
        : "";
      const apiSpend = this.finopsApiSpendInfo();

      mainCard = v_flex().p(12).gap(10).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
        .child(
          v_flex().gap(3)
            .child(
              h_flex().items_center().justify_between().gap(8)
                .child(
                  h_flex().items_center().gap(6).min_w(0)
                    .child(div().text_size(14.5).font_weight(600).text_color(u.hero).truncate().child(`Month €${monthActual.toFixed(2)} spent`))
                    .when(Boolean(cloudBadge), (el) => el.child(this.renderProvenancePill(c, u, mono, cloudBadge, "trends-cloud-provenance")))
                )
                .child(div().text_size(10.5).font_family(mono).text_color(c.faint).whitespace_nowrap().child(`${pctOfCap}% of credit`))
            )
            .child(div().text_size(10.5).text_color(c.dim).truncate().child(`Today €${todayActual.toFixed(2)}${todayBadgeNote} · AI Ultra credit €${effMonthCap.toFixed(2)}/mo`))
            .when(Boolean(apiSpend), (el) => {
              const usdTxt = apiSpend.usd > 0 && apiSpend.usd < 0.01 ? apiSpend.usd.toFixed(4) : apiSpend.usd.toFixed(2);
              const eurTxt = apiSpend.eur !== null
                ? (apiSpend.eur > 0 && apiSpend.eur < 0.01 ? apiSpend.eur.toFixed(4) : apiSpend.eur.toFixed(2))
                : null;
              return el.child(
                div().text_size(10.2).font_family(mono).text_color(c.soft).truncate()
                  .child(`Metered API $${usdTxt}${eurTxt !== null ? ` (€${eurTxt})` : ""}`)
              );
            })
            .child(div().text_size(10.8).font_weight(500).text_color(hitsCap ? c.accent : c.doneText).truncate().child(statusText))
        )
        .child(this.renderForecastChart(c, u, mono, {
          bars,
          nowIdx,
          yMax,
          capValue: effMonthCap,
          capLabel: `€${effMonthCap.toFixed(0)} cap`,
          hitsCap,
          axisLabels,
          footerLeft: `Avg €${avgDay.toFixed(2)} / day · ${dailyRows.length}d tracked`,
        }));
    } else if (activeTab?.pr) {
      const pr = activeTab.pr;
      const ws = pr.windows ?? [];
      const defaultIdx = Math.max(0, ws.indexOf(primaryWinOf(pr)));
      const selIdx = (this.trendWinIdx >= 0 && this.trendWinIdx < ws.length) ? this.trendWinIdx : defaultIdx;
      const w = ws[selIdx] ?? ws[0];

      if (!w) {
        mainCard = v_flex().p(12).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
          .child(div().text_size(11.5).text_color(c.dim).child("No quota windows available."));
      } else {
        const pace = this.computeWindowPace(w);
        const winTitle = /month|30d/i.test(w.label)
          ? "Monthly"
          : /7d|week/i.test(w.label)
            ? (/claude/i.test(w.label) ? "Claude/GPT 7d" : /gemini/i.test(w.label) ? "Gemini 7d" : "Weekly")
            : /daily/i.test(w.label)
              ? "Daily"
              : w.label;
        const renewTxt = pace.resetAtMs
          ? (pace.isShort
              ? `Resets ${this.fmtShortTime(pace.resetAtMs)} · ${w.resetIn ?? ""}`
              : `Renews ${this.fmtShortDate(pace.resetAtMs)} · ${w.resetIn ?? ""}`)
          : (w.resetIn ? `Resets in ${w.resetIn}` : "Reset time pending");

        let statusTxt = "Idle in current window";
        let statusCol = c.dim;
        if (pace.usedPct >= 100) {
          statusTxt = "Limit reached · waiting for reset";
          statusCol = c.danger;
        } else if (pace.highUsageAtReset) {
          statusTxt = "Near limit · pace unavailable";
          statusCol = pace.remPct <= 12 ? c.danger : c.accent;
        } else if (pace.warmingUp) {
          statusTxt = "Early window · warming up";
        } else if (pace.hitsCap && pace.hitAtMs) {
          const hitWhen = pace.isShort || (pace.msToCap != null && pace.msToCap < 20 * 3600000)
            ? `today ~${this.fmtShortTime(pace.hitAtMs)}`
            : this.fmtShortDate(pace.hitAtMs);
          statusTxt = `On pace to hit limit ${hitWhen} (~${Math.min(999, pace.projectedEndPct)}%)`;
          statusCol = pace.remPct <= 12 ? c.danger : c.accent;
        } else if (pace.usedPct > 0.1) {
          statusTxt = `Safe · projected ~${pace.projectedEndPct}% by reset`;
          statusCol = c.doneText;
        }

        const N = 32;
        const elapsedFrac = pace.elapsedFrac ?? 0.5;
        const nowIdx = Math.max(2, Math.min(N - 2, Math.round(elapsedFrac * (N - 1))));
        let pts = Array.isArray(w.points) ? w.points.filter((pt) =>
          Number.isFinite(pt?.ts) && Number.isFinite(pt?.usedPct) && (pace.startMs == null || pt.ts >= pace.startMs)
        ) : [];
        for (let k = pts.length - 1; k > 0; k--) {
          if (pts[k - 1].usedPct - pts[k].usedPct >= 20) {
            pts = pts.slice(k);
            break;
          }
        }
        const firstPt = pts[0] ?? null;

        const sampleAt = (tMs) => {
          if (pts.length >= 2 && tMs >= pts[0].ts) {
            for (let k = pts.length - 1; k >= 0; k--) {
              if (pts[k].ts <= tMs) return pts[k].usedPct;
            }
          }
          if (firstPt && pace.startMs != null && firstPt.ts > pace.startMs && tMs < firstPt.ts) {
            const f = Math.max(0, Math.min(1, (tMs - pace.startMs) / (firstPt.ts - pace.startMs)));
            return firstPt.usedPct * Math.pow(f, 0.85);
          }
          const frac = pace.startMs != null && pace.nowMs > pace.startMs
            ? Math.max(0, Math.min(1, (tMs - pace.startMs) / (pace.nowMs - pace.startMs)))
            : 1;
          return pace.usedPct * Math.pow(frac, 0.85);
        };

        const bars = [];
        let markedHit = false;
        for (let i = 0; i < N; i++) {
          if (i < nowIdx) {
            const tMs = pace.startMs != null ? pace.startMs + (i / nowIdx) * (pace.nowMs - pace.startMs) : 0;
            bars.push({ val: sampleAt(tMs), kind: "actual" });
          } else if (i === nowIdx) {
            bars.push({ val: pace.usedPct, kind: "now" });
          } else if (pace.warmingUp || pace.highUsageAtReset) {
            bars.push({ kind: "pending" });
          } else {
            const frac = (i - nowIdx) / Math.max(1, N - 1 - nowIdx);
            const v = pace.usedPct + (pace.projectedEndPct - pace.usedPct) * frac;
            const isHit = pace.hitsCap && !markedHit && v >= 100;
            if (isHit) markedHit = true;
            bars.push({ val: v, kind: "forecast", isHit });
          }
        }
        const yMax = Math.min(300, Math.max(120, Math.ceil(Math.max(pace.usedPct, pace.projectedEndPct, 100) / 50) * 50));

        const axisLabels = [];
        if (pace.startMs) axisLabels.push({ text: pace.isShort ? this.fmtShortTime(pace.startMs) : this.fmtShortDate(pace.startMs) });
        axisLabels.push({ text: "Now", tone: c.doneText });
        if (pace.hitsCap && pace.hitAtMs && pace.msToCap > 0 && (!pace.resetAtMs || pace.hitAtMs < pace.resetAtMs - 1800000)) {
          axisLabels.push({
            text: pace.isShort || pace.msToCap < 20 * 3600000 ? `Hit ${this.fmtShortTime(pace.hitAtMs)}` : `Hit ${this.fmtShortDate(pace.hitAtMs)}`,
            tone: c.accent,
          });
        }
        if (pace.resetAtMs) axisLabels.push({ text: pace.isShort ? this.fmtShortTime(pace.resetAtMs) : this.fmtShortDate(pace.resetAtMs) });

        const avgText = pace.isShort
          ? (pace.ratePerHour != null ? `Avg ${pace.ratePerHour.toFixed(1)}% / hr` : "Collecting samples…")
          : (pace.ratePerDay != null ? `Avg ${pace.ratePerDay.toFixed(1)}% / day` : "Collecting samples…");

        mainCard = v_flex().p(12).gap(10).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
          .when(ws.length > 1, (el) =>
            el.child(
              h_flex().gap(5).flex_wrap().children(
                ws.map((win, idx) => {
                  const active = idx === selIdx;
                  return div()
                    .id(`trend-win-${pr.id}-${idx}`)
                    .px(7).py(2.5).rounded(5).cursor_pointer()
                    .bg(active ? u.tileBg : "#00000000")
                    .border(1)
                    .border_color(active ? c.line : "#00000000")
                    .text_size(10).font_family(mono).font_weight(active ? 600 : 400)
                    .text_color(active ? c.text : c.faint)
                    .hover((s) => s.text_color(c.text))
                    .on_click((_e, cx) => { this.trendWinIdx = idx; cx.notify(); })
                    .child(pr.id === "antigravity" ? win.label : cleanWin(win.label));
                })
              )
            )
          )
          .child(
            v_flex().gap(3)
              .child(
                h_flex().items_baseline().justify_between().gap(8)
                  .child(div().text_size(14.5).font_weight(600).text_color(u.hero).truncate().child(`${winTitle} ${Math.round(pace.usedPct)}% used`))
                  .child(div().text_size(10.5).font_family(mono).text_color(c.faint).whitespace_nowrap().child(`${Math.round(pace.remPct)}% left`))
              )
              .child(div().text_size(10.5).text_color(c.dim).truncate().child(`${displayLabel(pr)} · ${renewTxt}`))
              .child(div().text_size(10.8).font_weight(500).text_color(statusCol).truncate().child(statusTxt))
          )
          .child(this.renderForecastChart(c, u, mono, {
            bars,
            nowIdx,
            yMax,
            capValue: 100,
            capLabel: "100%",
            hitsCap: pace.hitsCap,
            axisLabels,
            footerLeft: avgText,
          }));
      }
    }

    // All-quotas compact pace table (click any row to focus chart above)
    const summaryRows = [];
    for (const t of tabDefs) {
      if (t.id === "cloud") {
        const sd = this.snap?.finops?.spendDynamics ?? {};
        const projMo = Number(sd.projectedMonthEur ?? monthProj);
        const rightTxt = Number.isFinite(projMo) ? `proj €${projMo.toFixed(2)}/mo` : `€${monthActual.toFixed(2)}`;
        summaryRows.push({
          id: "cloud",
          name: "Cloud · Month",
          usedTxt: `€${monthActual.toFixed(2)}`,
          rightTxt,
          tone: Number.isFinite(projMo) && projMo > effMonthCap ? c.accent : c.doneText,
        });
        continue;
      }
      const pw = primaryWinOf(t.pr);
      if (!pw) continue;
      const p = this.computeWindowPace(pw);
      let rightTxt;
      if (p.usedPct >= 100) rightTxt = "at limit";
      else if (p.highUsageAtReset) rightTxt = "near limit";
      else if (p.warmingUp) rightTxt = "warming up";
      else if (p.hitsCap && p.hitAtMs) {
        rightTxt = p.msToCap != null && p.msToCap < 20 * 3600000 ? `~${this.fmtShortTime(p.hitAtMs)}` : this.fmtShortDate(p.hitAtMs);
      } else rightTxt = `safe · ~${p.projectedEndPct}%`;
      const tone = p.warmingUp ? c.dim : p.remPct <= 12 ? c.danger : p.hitsCap ? c.accent : c.doneText;
      summaryRows.push({
        id: t.id,
        name: `${t.label} · ${cleanWin(pw.label)}`,
        usedTxt: `${Math.round(p.usedPct)}%`,
        rightTxt,
        tone,
      });
    }

    const summaryCard = v_flex().p(11).gap(6).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
      .child(div().text_size(10.5).font_weight(500).text_color(c.dim).child("Pace overview"))
      .children(
        summaryRows.map((row) => {
          const sel = row.id === activeId;
          return h_flex()
            .id(`trend-sum-${row.id}`)
            .px(8).py(5).rounded(6).items_center().justify_between().gap(8).cursor_pointer()
            .bg(sel ? u.tileBg : "#00000000")
            .hover((s) => s.bg(u.tileBg))
            .on_click((_e, cx) => {
              this.trendProvider = row.id;
              this.trendWinIdx = -1;
              cx.notify();
            })
            .child(div().flex_1().min_w(0).text_size(10.8).font_weight(sel ? 600 : 400).text_color(sel ? c.text : c.soft).truncate().child(row.name))
            .child(
              h_flex().items_center().gap(8).flex_none()
                .child(div().text_size(10.5).font_family(mono).text_color(c.dim).whitespace_nowrap().child(row.usedTxt))
                .child(div().text_size(10.2).font_family(mono).text_color(row.tone).whitespace_nowrap().child(row.rightTxt))
            );
        })
      );

    const scorecardCard = this.renderScorecardCard(c, u, mono);
    return v_flex().gap(12)
      .child(pillStrip)
      .when(Boolean(mainCard), (el) => el.child(mainCard))
      .child(summaryCard)
      .when(Boolean(scorecardCard), (el) => el.child(scorecardCard));
  }

  renderPiGeminiUltraCard(c, u, mono) {
    const data = this.piGeminiUltra;
    const nowMs = Date.now();
    const ageMs = data ? nowMs - data.collectedAtMs : Infinity;
    const card = v_flex().id("pi-gemini-ultra-card").w_full().min_w(0).p(11).gap(8).rounded(10)
      .bg(u.cardBg).border(1).border_color(u.border);
    const titleEl = div().text_size(12).font_weight(500).text_color(u.title).truncate().child("Pi · Gemini Ultra");
    if (ageMs > PI_ULTRA_EXPIRE_MS || ageMs < -PI_ULTRA_CLOCK_SKEW_MS) {
      const notice = data ? "telemetry stale / unavailable" : "telemetry unavailable";
      return card
        .child(h_flex().items_center().justify_between().gap(6).child(titleEl))
        .child(div().text_size(10).text_color(c.dim).child(notice));
    }

    // Deadlines can pass between polls, even before the sample becomes stale.
    const stale = ageMs > PI_ULTRA_STALE_MS;
    const oauth = data.oauth.status === "connected" && data.oauth.expiresAtMs <= nowMs ? "expired" : data.oauth.status;
    const exhausted = data.rateLimitState === "429 Exhausted" && data.rateLimitUntilMs > nowMs;

    const badges = h_flex().items_center().gap(6)
      .child(div().text_size(10).font_family(mono).text_color(c.faint).whitespace_nowrap()
        .child(`${data.daysLeft}d · Jan 9 '27`));
    if (stale) badges.child(this.renderProvenancePill(c, u, mono, { label: "stale", tone: "accent" }));
    if (oauth !== "connected") {
      badges.child(div().px(5).py(1).rounded(4).text_size(9.5).whitespace_nowrap()
        .bg(c.dangerBg).text_color(c.danger).child(`OAuth ${oauth}`));
    }
    if (exhausted || !stale || data.rateLimitState === "OK") {
      badges.child(div().px(5).py(1).rounded(4).text_size(9.5).whitespace_nowrap()
        .bg(exhausted ? c.dangerBg : c.doneBg).text_color(exhausted ? c.danger : c.doneText)
        .child(exhausted ? "429 Exhausted" : (oauth === "connected" ? "OAuth OK" : "OK")));
    }
    const header = h_flex().items_center().justify_between().gap(6).child(titleEl).child(badges);

    const fmtTok = (v) => {
      if (!Number.isFinite(v) || v <= 0) return "0";
      if (v >= 1_000_000_000) return `${(v / 1_000_000_000).toFixed(1)}B`;
      if (v >= 1_000_000) return `${(v / 1_000_000).toFixed(1)}M`;
      if (v >= 1_000) return v >= 100_000 ? `${Math.round(v / 1_000)}k` : `${(v / 1_000).toFixed(1)}k`;
      return String(Math.round(v));
    };
    const fmtInt = (v) => String(Math.round(v)).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
    const fmtReqs = (n) => `${fmtInt(n)} ${n === 1 ? "req" : "reqs"}`;
    const shortModel = (m) => m.replace(/^gemini-(?:4-|3\.5-)?/, "");
    const tokTotal = (x) => x.input + x.cacheRead + x.output;

    const metricCol = (lbl, val, muted) => v_flex().min_w(0).gap(1)
      .child(div().text_size(9).text_color(c.faint).child(lbl))
      .child(div().text_size(10).font_family(mono).text_color(muted ? c.dim : c.soft).whitespace_nowrap().child(fmtTok(val)));

    const tile = (label, totals, emptyNote) => {
      const total = tokTotal(totals);
      const idle = totals.requests === 0 && total === 0;
      const active = PI_ULTRA_MODELS
        .map((m) => ({ name: shortModel(m), counts: totals.byModel[m] }))
        .filter((x) => x.counts && (x.counts.requests > 0 || tokTotal(x.counts) > 0));
      const box = v_flex().flex_1().min_w(0).p(9).gap(6).rounded(7).bg(u.tileBg)
        .child(
          h_flex().items_center().justify_between().gap(4)
            .child(div().text_size(10).font_weight(500).text_color(c.dim).truncate().child(label))
            .child(div().text_size(10).font_family(mono).text_color(c.faint).whitespace_nowrap().child(fmtReqs(totals.requests)))
        )
        .child(div().text_size(14.5).font_family(mono).font_weight(600).text_color(idle ? c.dim : u.hero).child(`${fmtTok(total)} tok`))
        .child(
          h_flex().justify_between().gap(6)
            .child(metricCol("in", totals.input, idle))
            .child(metricCol("cache", totals.cacheRead, idle))
            .child(metricCol("out", totals.output, idle))
        )
        .child(div().h(1).w_full().bg(u.border));
      if (active.length > 0) {
        box.children(active.map(({ name, counts }) => {
          const right = active.length === 1
            ? fmtReqs(counts.requests)
            : `${fmtInt(counts.requests)} · ${fmtTok(tokTotal(counts))}`;
          return h_flex().items_center().justify_between().gap(4)
            .child(div().text_size(9.5).text_color(c.soft).truncate().child(name))
            .child(div().text_size(9.5).font_family(mono).text_color(c.faint).whitespace_nowrap().child(right));
        }));
      } else {
        box.child(div().text_size(9.5).text_color(c.faint).child(emptyNote));
      }
      return box;
    };

    return card.child(header)
      .child(h_flex().gap(7)
        .child(tile("Today (UTC)", data.today, "no runs today"))
        .child(tile("Pilot", data.pilot, "no runs yet")));
  }

  renderFleetView(c) {
    const hub = shared("df.telemetry");
    const codexFallback = shared("df.codexFallback");
    const providers = Array.isArray(hub?.quotas?.providers)
      ? hub.quotas.providers.filter((pr) => pr && pr.id !== "pi-gemini-ultra") : [];
    if (!providers.length && codexFallback?.id === "codex") providers.push(codexFallback);
    const liveHosts = hub?.liveHosts ?? null;
    const fallbackHosts = (this.snap?.fleetTelemetry?.hosts ?? []).map((h) => ({
      host: cleanHostName(h.host),
      live: false,
      memPct: h.memPct,
      diskPct: h.diskPct,
      load1m: h.load1m,
    }));
    const hosts = liveHosts && liveHosts.length ? liveHosts : fallbackHosts;
    const vms = this.snap?.finops?.computeVms ?? [];
    const credits = this.snap?.finops?.cloudCredits ?? [];
    const computeQuotas = this.snap?.finops?.computeQuotas ?? [];
    const monthFromTotals = this.snap?.finops?.totals?.spentMonthCostEur;
    const monthActual = typeof monthFromTotals === "number" && Number.isFinite(monthFromTotals)
      ? monthFromTotals
      : (this.snap?.finops?.estimatedMonthCostEur ?? 0);
    const monthProj = this.snap?.finops?.totals?.projectedMonthCostEur;
    const todayFromTotals = this.snap?.finops?.totals?.spentTodayCostEur;
    const todayActual = typeof todayFromTotals === "number" && Number.isFinite(todayFromTotals)
      ? todayFromTotals
      : vms.reduce((a, v) => a + (Number(v.costTodayEur) || 0), 0);
    const hubMonth = vms.find((v) => v.id === "cloud-bb-hub");
    const workerMonth = vms.find((v) => v.id === "cloud-bb-worker");
    const colab = computeQuotas.find((q) => q.id === "colab_pro_plus");
    const mList = machines();
    const monthlyCapSum = credits.reduce((s, x) => s + (Number(x.monthlyEur ?? x.monthly_eur) || 0), 0);
    const effMonthCap = monthlyCapSum > 0 ? monthlyCapSum : MONTH_LIMIT_EUR;

    const u = this.uiTokens(c);
    const mono = this.monoFont();

    const section = (title, children) =>
      v_flex().gap(9)
        .child(div().px(2).pt(2).text_size(13).font_weight(600).text_color(u.title).child(title))
        .children(children);

    const viewPill = (id, label) => {
      const on = this.usageView === id;
      return div()
        .id(`usage-view-${id}`)
        .px(10).py(4).rounded(6).cursor_pointer()
        .text_size(11).font_weight(on ? 600 : 400)
        .bg(on ? c.raised : "#00000000")
        .text_color(on ? c.text : c.dim)
        .border(1)
        .border_color(on ? c.line : "#00000000")
        .hover((s) => s.text_color(c.text))
        .on_click((_e, cx) => { this.usageView = id; cx.notify(); })
        .child(label);
    };

    const modeBar = h_flex().items_center().justify_between().gap(8)
      .child(
        h_flex().p(2).gap(2).rounded(8).bg(u.cardBg).border(1).border_color(u.border)
          .child(viewPill("overview", "Overview"))
          .child(viewPill("trends", "Trends"))
      )
      .when(this.usageView === "overview", (el) => {
        const projVal = Number(this.snap?.finops?.spendDynamics?.projectedMonthEur ?? monthProj);
        return Number.isFinite(projVal)
          ? el.child(div().text_size(10).font_family(mono).text_color(c.faint).truncate().child(`proj €${projVal.toFixed(2)}/mo`))
          : el;
      });

    if (this.usageView === "trends") {
      return v_flex()
        .id("fleet-scroll")
        .font_family(mono)
        .flex_1()
        .min_h(0)
        .w_full()
        .px(14)
        .pt(12)
        .pb(36)
        .gap(14)
        .bg(c.bg)
        .overflow_y_scroll()
        .child(modeBar)
        .child(this.renderTrendsView(c, u, mono, { providers, hub, todayActual, monthActual, effMonthCap, monthProj }));
    }

    const dayPct = (todayActual / DAY_LIMIT_EUR) * 100;

    return v_flex()
      .id("fleet-scroll")
      .font_family(mono)
      .flex_1()
      .min_h(0)
      .w_full()
      .px(14)
      .pt(12)
      .pb(36)
      .gap(16)
      .bg(c.bg)
      .overflow_y_scroll()
      .child(modeBar)
      .child(
        section("Subscriptions", (() => {
          const rank = (lbl = "") => {
            const s = String(lbl).toLowerCase();
            if (/\b\d+h\b|rolling/.test(s)) return 1;
            if (/daily|24h/.test(s)) return 2;
            if (/7d|week/.test(s)) return 3;
            if (/month|30d/.test(s)) return 4;
            return 5;
          };
          const sortWins = (ws) => [...(ws ?? [])].sort((a, b) => rank(a.label) - rank(b.label));
          const cleanWin = (lbl = "") =>
            String(lbl)
              .replace(/^(OpenCode|Devin|Codex|Gemini|Claude\/GPT)\s+/i, "")
              .replace(/^Weekly$/i, "7d")
              .replace(/^Monthly$/i, "30d")
              .replace(/^Daily$/i, "Daily")
              .trim();
          const barCol = (remPct) => (remPct <= 12 ? c.danger : remPct < 35 ? c.accent : u.barCalm);
          const pctCol = (remPct) => (remPct <= 12 ? c.danger : remPct < 35 ? c.accent : u.hero);
          const thinBar = (remPct) => {
            const cl = Math.max(0, Math.min(100, Number.isFinite(remPct) ? remPct : 0));
            return div().w_full().h(6).rounded(3).bg(u.track)
              .when(cl > 0, (el) => el.child(div().h_full().w(`${Math.max(4, Math.round(cl))}%`).rounded(3).bg(barCol(remPct))));
          };
          const displayLabel = (pr) => (pr.id === "codex" ? "Codex Pro" : pr.id === "antigravity" ? "Antigravity Ultra" : pr.label);

          const paceRiskBadge = (pr) => {
            const ws = pr?.windows ?? [];
            const primary = ws.find((w) => /month|30d/i.test(w.label)) ?? ws.find((w) => /7d|week/i.test(w.label)) ?? ws[ws.length - 1];
            if (!primary) return null;
            const pace = this.computeWindowPace(primary);
            if (!pace.urgent || (!pace.hitAtMs && !pace.highUsageAtReset)) return null;
            const txt = pace.usedPct >= 100
              ? "cap"
              : (pace.highUsageAtReset
                  ? "near cap"
                  : (pace.msToCap != null && pace.msToCap < 20 * 3600000
                  ? `~${this.fmtShortTime(pace.hitAtMs)}`
                  : `${this.fmtShortDate(pace.hitAtMs)}`));
            return div()
              .id(`pace-jump-${pr.id}`)
              .px(5).py(1).rounded(4).cursor_pointer()
              .bg(pace.remPct <= 12 ? c.dangerBg : c.accentBg)
              .text_size(9.5).font_family(mono)
              .text_color(pace.remPct <= 12 ? c.danger : c.accent)
              .whitespace_nowrap()
              .on_click((_e, cx) => {
                this.trendProvider = pr.id;
                this.trendWinIdx = -1;
                this.usageView = "trends";
                cx.notify();
              })
              .child(txt);
          };

          const cardHeader = (pr) => {
            const risk = pr.status === "ok" ? paceRiskBadge(pr) : null;
            const stale = pr.id === "codex" && pr.status === "ok" && pr.stale === true;
            return h_flex().items_center().justify_between().gap(6)
              .when(stale || (pr.id === "codex" && pr.status !== "ok"), (el) => el.flex_wrap())
              .child(div().text_size(12).font_weight(500).text_color(u.title).truncate().child(displayLabel(pr)))
              .when(stale, (el) =>
                el.child(this.renderProvenancePill(c, u, mono, { label: `stale ${pr.staleTicks}/2`, tone: "accent" })))
              .when(pr.status !== "ok", (el) =>
                el.child(
                  div().text_size(10)
                    .text_color(pr.status === "http_403" ? c.accent : c.dim)
                    .whitespace_nowrap()
                    .child(pr.id !== "codex" && pr.status === "http_403" ? "no active Go plan" : pr.status)
                )
              )
              .when(Boolean(risk), (el) => el.child(risk));
          };

          const renderTile = (w) => {
            const pct = Math.round(w.remPct);
            return v_flex().flex_1().min_w(0).p(8.5).gap(5).rounded(7).bg(u.tileBg)
              .child(
                h_flex().items_center().justify_between().gap(4)
                  .child(div().text_size(10).font_weight(500).text_color(c.dim).truncate().child(cleanWin(w.label)))
                  .when(Boolean(w.resetIn), (el) =>
                    el.child(div().text_size(10).font_family(mono).text_color(c.faint).whitespace_nowrap().child(w.resetIn))
                  )
              )
              .child(div().text_size(15.5).font_family(mono).font_weight(600).text_color(pctCol(w.remPct)).child(`${pct}%`))
              .child(thinBar(w.remPct));
          };

          const renderAgyCard = (pr) => {
            const sorted = sortWins(pr.windows);
            const groups = [
              { title: "Gemini", items: sorted.filter((w) => /^Gemini\b/i.test(w.label)) },
              { title: "Claude / GPT", items: sorted.filter((w) => !/^Gemini\b/i.test(w.label)) },
            ].filter((g) => g.items.length > 0);
            return v_flex().p(11).gap(8).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
              .child(cardHeader(pr))
              .when(groups.length > 0, (el) =>
                el.child(
                  h_flex().gap(7).children(
                    groups.map((g) =>
                      v_flex().flex_1().min_w(0).p(9).gap(8).rounded(7).bg(u.tileBg)
                        .child(div().text_size(10).font_weight(500).text_color(c.dim).child(g.title))
                        .children(
                          g.items.map((w) =>
                            v_flex().gap(4)
                              .child(
                                h_flex().items_baseline().justify_between().gap(4)
                                  .child(
                                    h_flex().items_baseline().gap(4).min_w(0)
                                      .child(div().text_size(11).text_color(c.soft).child(cleanWin(w.label)))
                                      .when(Boolean(w.resetIn), (e2) =>
                                        e2.child(div().text_size(10).font_family(mono).text_color(c.faint).truncate().child(w.resetIn))
                                      )
                                  )
                                  .child(div().text_size(12.5).font_family(mono).font_weight(600).text_color(pctCol(w.remPct)).whitespace_nowrap().child(`${Math.round(w.remPct)}%`))
                              )
                              .child(thinBar(w.remPct))
                          )
                        )
                    )
                  )
                )
              );
          };

          const renderTilesCard = (pr, extraStyle) => {
            const sorted = sortWins(pr.windows);
            const card = v_flex().min_w(0).p(11).gap(8).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
              .child(cardHeader(pr))
              .when(sorted.length > 0, (el) =>
                el.child(h_flex().gap(6).children(sorted.map((w) => renderTile(w))))
              );
            return extraStyle ? extraStyle(card) : card;
          };

          const byId = new Map(providers.map((p) => [p.id, p]));
          const rows = [];
          const used = new Set();

          const agy = byId.get("antigravity");
          if (agy) { rows.push(renderAgyCard(agy)); used.add("antigravity"); }

          const devin = byId.get("devin");
          const devinActive = Boolean(
            devin && devin.status === "ok" && Array.isArray(devin.windows) && devin.windows.length > 0 && !/^free$/i.test(String(devin.plan || "").trim())
          );
          const codex = byId.get("codex");
          if (devinActive && codex) {
            rows.push(
              h_flex().gap(8)
                .child(renderTilesCard(devin, (el) => el.w("63%")))
                .child(renderTilesCard(codex, (el) => el.flex_1()))
            );
            used.add("devin");
            used.add("codex");
          } else {
            if (devinActive) { rows.push(renderTilesCard(devin)); }
            used.add("devin");
            if (codex) { rows.push(renderTilesCard(codex)); used.add("codex"); }
          }

          const opencode = byId.get("opencode");
          const opencodeActive = Boolean(
            opencode && opencode.status === "ok" && Array.isArray(opencode.windows) && opencode.windows.length > 0
          );
          const piCard = this.renderPiGeminiUltraCard(c, u, mono);
          if (opencodeActive) rows.push(renderTilesCard(opencode));
          rows.push(piCard.w_full());
          used.add("opencode");

          for (const pr of providers) {
            if (used.has(pr.id)) continue;
            rows.push(renderTilesCard(pr));
          }
          return rows;
        })())
      )
      .child(
        section("FinOps", (() => {
          const fmtHrs = (mins) => {
            const m = Number(mins) || 0;
            return m < 60 ? `${Math.round(m)}m` : `${(m / 60).toFixed(1)}h`;
          };
          const fmtExp = (iso) => {
            if (!iso) return "";
            const m = String(iso).match(/^(\d{4})-(\d{2})/);
            if (!m) return String(iso);
            const names = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
            const mo = names[Number(m[2]) - 1] || m[2];
            return `${mo} '${m[1].slice(2)}`;
          };
          const hasBackendDraw = credits.some((x) => typeof x.usedMonthEur === "number");
          let uncov = hasBackendDraw ? 0 : Math.max(0, monthActual);
          const effMonthPct = Math.min(100, Math.max(0, (monthActual / effMonthCap) * 100));
          const effDayPct = Math.min(100, Math.max(0, dayPct));
          const spendCol = (pct) => (pct >= 80 ? c.danger : pct >= 50 ? c.accent : u.barCalm);

          const miniBar = (pct, col) => {
            const cl = Math.max(0, Math.min(100, Number.isFinite(pct) ? pct : 0));
            return div().w_full().h(6).rounded(3).bg(u.track)
              .when(cl > 0, (el) => el.child(div().h_full().w(`${Math.max(4, Math.round(cl))}%`).rounded(3).bg(col)));
          };

          const monthSpendBadge = finopsProvenanceBadge(
            this.snap?.finops?.totals?.provenance ?? this.snap?.finops?.provenance?.billing ?? this.snap?.finops?.spendDynamics?.provenance
          );
          const todaySpendBadge = finopsProvenanceBadge(
            this.snap?.finops?.totals?.todayProvenance ??
            this.snap?.finops?.provenance?.todaySpend ??
            this.snap?.finops?.provenance?.vmSpend ??
            this.snap?.finops?.totals?.provenance ??
            this.snap?.finops?.provenance?.billing ??
            this.snap?.finops?.spendDynamics?.provenance
          );
          const creditsBadge = finopsProvenanceBadge(this.snap?.finops?.provenance?.credits);
          const apiSpend = this.finopsApiSpendInfo();

          const kpiTile = (title, rightHint, rightHintColor, bigVal, subCap, pct, badge = null, tileId = null) => {
            const tile = v_flex().flex_1().min_w(0).p(11).gap(6).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
              .child(
                h_flex().items_center().justify_between().gap(4)
                  .child(
                    h_flex().items_center().gap(5).min_w(0)
                      .child(div().text_size(10.5).font_weight(500).text_color(c.dim).truncate().child(title))
                      .when(Boolean(badge), (el) => el.child(this.renderProvenancePill(c, u, mono, badge)))
                  )
                  .when(Boolean(rightHint), (el) => el.child(div().text_size(10).font_family(mono).text_color(rightHintColor ?? c.faint).whitespace_nowrap().child(rightHint)))
              )
              .child(
                h_flex().items_baseline().gap(5).min_w(0)
                  .child(div().text_size(15.5).font_family(mono).font_weight(600).text_color(u.hero).whitespace_nowrap().child(bigVal))
                  .child(div().text_size(10.5).font_family(mono).text_color(c.faint).truncate().child(subCap))
              )
              .child(miniBar(pct, spendCol(pct)));
            return tileId ? tile.id(tileId) : tile;
          };

          const vmTile = (name, vm) =>
            v_flex().flex_1().min_w(0).px(11).py(9).gap(4).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
              .child(
                h_flex().items_center().justify_between().gap(4)
                  .child(div().text_size(11).font_weight(500).text_color(c.soft).truncate().child(name))
                  .child(div().text_size(10.5).font_family(mono).text_color(c.faint).whitespace_nowrap().child(fmtHrs(vm?.runningMinutesMonth)))
              )
              .child(
                h_flex().items_baseline().justify_between().gap(4)
                  .child(div().text_size(13.5).font_family(mono).font_weight(600).text_color(u.hero).whitespace_nowrap().child(`€${(vm?.costMonthEur ?? 0).toFixed(2)}`))
                  .child(div().text_size(10).font_family(mono).text_color(c.faint).truncate().child(`today €${(vm?.costTodayEur ?? 0).toFixed(2)}`))
              );

          const creditRows = credits.map((cr) => {
            const total = Number(cr.totalEur ?? cr.total_eur);
            const monthly = Number(cr.monthlyEur ?? cr.monthly_eur);
            const isMonthly = Number.isFinite(monthly) && monthly > 0;
            const cap = Number.isFinite(total) && total > 0 ? total : (isMonthly ? monthly : null);
            const rawRem = Number(cr.remainingEur ?? cr.remaining_eur);
            let rem = Number.isFinite(rawRem) ? rawRem : (cap ?? 0);
            if (!hasBackendDraw && uncov > 0) {
              if (isMonthly) {
                const usedMo = Math.min(rem, uncov);
                rem = Math.max(0, rem - usedMo);
                uncov = Math.max(0, uncov - usedMo);
              } else if (Number.isFinite(total) && total > 0 && monthActual > monthlyCapSum) {
                const overflow = Math.max(0, monthActual - monthlyCapSum);
                const usedMo = Math.min(rem, overflow);
                rem = Math.max(0, rem - usedMo);
              }
            }
            const pct = cap ? Math.min(100, Math.max(0, (rem / cap) * 100)) : 100;
            const col = pct <= 12 ? c.danger : pct < 35 ? c.accent : u.barCalm;
            const rawLabel = String(cr.label ?? cr.id ?? "Credit");
            const shortLabel = isMonthly
              ? rawLabel.replace(/Google AI Ultra Cloud Credit/i, "AI Ultra")
              : rawLabel.replace(/GCP Welcome Credit/i, "GCP Welcome");
            const rowBadge = finopsProvenanceBadge(cr);
            const unit = isMonthly
              ? `€${rem.toFixed(2)} / €${monthly.toFixed(2)} · mo`
              : Number.isFinite(total) && total > 0
                ? `€${rem.toFixed(2)}${cr.expires ? ` · ${fmtExp(cr.expires)}` : ""}`
                : `€${rem.toFixed(2)}`;
            return { sortKey: isMonthly ? 0 : 1, el: this.renderBar(c, shortLabel, unit, pct, col, rowBadge) };
          }).sort((a, b) => a.sortKey - b.sortKey).map((x) => x.el);

          const quotaCell = (label, value, tone) =>
            h_flex().flex_1().min_w(0).items_center().justify_between().gap(6).px(8).py(5).rounded(6).bg(u.track)
              .child(div().text_size(10.5).text_color(c.soft).truncate().child(label))
              .child(div().text_size(10.5).font_family(mono).text_color(tone ?? u.hero).whitespace_nowrap().child(value));

          const quotaTone = (rem, tot) => {
            const pct = tot > 0 ? (rem / tot) * 100 : 100;
            return pct <= 12 ? c.danger : pct < 35 ? c.accent : u.hero;
          };

          const quotaItems = [];
          if (colab) {
            const tot = Math.round(Number(colab.totalUnits ?? 1006));
            const rem = Math.max(0, tot - Math.round(Number(colab.usedUnits ?? 0)));
            quotaItems.push(quotaCell("Colab GPU", `${rem} CU`, quotaTone(rem, tot)));
          }
          const cloudBuild = computeQuotas.find((q) => /cloud_build/i.test(String(q.id ?? "")));
          if (cloudBuild) {
            const tot = Math.round(Number(cloudBuild.totalUnits ?? 120));
            const rem = Math.max(0, tot - Math.round(Number(cloudBuild.usedUnits ?? 0)));
            quotaItems.push(quotaCell("Cloud Build", `${rem}m / d`, quotaTone(rem, tot)));
          }
          const jules = computeQuotas.find((q) => /jules/i.test(String(q.id ?? "")));
          if (jules) {
            const tot = Math.round(Number(jules.totalUnits ?? 60));
            const rem = Math.max(0, tot - Math.round(Number(jules.usedUnits ?? 0)));
            quotaItems.push(quotaCell("Jules", `${rem} / d`, quotaTone(rem, tot)));
          }
          const gdrive = computeQuotas.find((q) => /gdrive/i.test(String(q.id ?? "")));
          if (gdrive) {
            const tot = Math.round(Number(gdrive.totalUnits ?? 20));
            const usedGib = Math.round(Number(gdrive.usedUnits ?? 0) * 1024);
            const val = usedGib >= 1024 ? `${(usedGib / 1024).toFixed(1)}T / ${tot}T` : `${usedGib}G / ${tot}T`;
            quotaItems.push(quotaCell("Drive", val, c.soft));
          }
          const quotaRows = [];
          for (let i = 0; i < quotaItems.length; i += 2) {
            const row = h_flex().gap(6).child(quotaItems[i]);
            if (quotaItems[i + 1]) row.child(quotaItems[i + 1]);
            quotaRows.push(row);
          }

          const scorecardCard = this.renderScorecardCard(c, u, mono);
          const finopsChildren = [
            h_flex().gap(8)
              .child(kpiTile("Today", null, null, `€${todayActual.toFixed(2)}`, `/ €${DAY_LIMIT_EUR.toFixed(2)}`, effDayPct, todaySpendBadge, "finops-spend-today"))
              .child(kpiTile("Month", monthActual <= effMonthCap ? "€0 pocket" : null, c.doneText, `€${monthActual.toFixed(2)}`, `/ €${effMonthCap.toFixed(2)}`, effMonthPct, monthSpendBadge, "finops-spend-month")),
            ...(apiSpend ? [
              h_flex().id("finops-api-spend").px(11).py(8).items_center().justify_between().gap(8)
                .rounded(10).bg(u.cardBg).border(1).border_color(u.border)
                .child(
                  h_flex().items_center().gap(6).min_w(0)
                    .child(div().text_size(10.8).font_weight(500).text_color(c.soft).truncate().child("Metered API"))
                    .when(Boolean(apiSpend.badge), (el) => el.child(this.renderProvenancePill(c, u, mono, apiSpend.badge)))
                )
                .child(
                  div().text_size(11.5).font_family(mono).font_weight(600).text_color(u.hero).whitespace_nowrap()
                    .child(`$${apiSpend.usd > 0 && apiSpend.usd < 0.01 ? apiSpend.usd.toFixed(4) : apiSpend.usd.toFixed(2)}${apiSpend.eur !== null ? ` · €${apiSpend.eur > 0 && apiSpend.eur < 0.01 ? apiSpend.eur.toFixed(4) : apiSpend.eur.toFixed(2)}` : ""}`)
                ),
            ] : []),
            h_flex().gap(8)
              .child(vmTile("cloud-hub", hubMonth))
              .child(vmTile("cloud-worker", workerMonth)),
            v_flex().p(11).gap(9).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
              .child(
                h_flex().items_center().justify_between().gap(6)
                  .child(div().text_size(10.5).font_weight(500).text_color(c.dim).child("Credits"))
                  .when(Boolean(creditsBadge), (el) => el.child(this.renderProvenancePill(c, u, mono, creditsBadge, "finops-credits-provenance")))
              )
              .children(creditRows)
              .when(quotaRows.length > 0, (el) => el
                .child(div().w_full().h(1).bg(u.border).my(1))
                .child(div().text_size(10.5).font_weight(500).text_color(c.dim).child("Quotas"))
                .children(quotaRows)),
            ...(scorecardCard ? [scorecardCard] : []),
          ];
          return finopsChildren;
        })())
      )
      .child(
        section("Machines", hosts.length ? hosts.map((h) => {
          const nice = cleanHostName(h.host);
          const m = mList.find((x) => x.name === nice || x.name === h.host);
          const workerState = nice === "cloud-worker" ? this.workerMachineState() : null;
          const canWake = nice === "cloud-worker" && this.canWakeWorker();
          const canSleep = nice === "cloud-worker" && this.canSleepWorker();
          const isOnline = h.live === true || m?.layout === "ready";
          const isWorker = nice === "cloud-worker";
          const statusTxt = isWorker
            ? this.wakingWorker
              ? "waking…"
              : this.sleepingWorker
                ? "stopping…"
                : workerState?.fresh
                  ? workerState.state || "unknown"
                  : "stale/unknown"
            : h.live === true
              ? ""
              : "standby";
          const subParts = [];
          if (h.uptimeText) subParts.push(`up ${h.uptimeText}`);
          if (h.loadAvg) subParts.push(`load ${h.loadAvg}`);
          else if (h.load1m != null) subParts.push(`load ${Number(h.load1m).toFixed(2)}`);
          const subLine = subParts.join(" · ");
          const coresLabel = h.cores ? `CPU · ${h.cores} ${h.cores === 1 ? "core" : "cores"}` : "CPU";
          const cpuValTxt = h.cpuPct != null ? (h.cpuPct < 10 ? `${Number(h.cpuPct).toFixed(1)}%` : `${Math.round(h.cpuPct)}%`) : "—";
          const ramLabel = h.memUsedGb != null && h.memTotalGb != null
            ? `RAM · ${h.memUsedGb.toFixed(1)} GiB / ${h.memTotalGb.toFixed(1)} GiB`
            : "RAM";
          const diskLabel = h.diskUsedGb != null && h.diskTotalGb != null
            ? `Disk · ${h.diskUsedGb.toFixed(1)} GiB / ${h.diskTotalGb.toFixed(1)} GiB`
            : "Disk";
          const hist = h.history ?? {};
          const cpuSeries = Array.isArray(hist.cpu) && hist.cpu.length ? hist.cpu : (h.cpuPct != null ? [h.cpuPct] : []);
          const ramSeries = Array.isArray(hist.ram) && hist.ram.length ? hist.ram : (h.memPct != null ? [h.memPct] : []);
          const rxSeries = Array.isArray(hist.rx) && hist.rx.length ? hist.rx : (h.rxBps != null ? [h.rxBps] : []);
          const txSeries = Array.isArray(hist.tx) && hist.tx.length ? hist.tx : (h.txBps != null ? [h.txBps] : []);
          const cpuCol = h.cpuPct > 85 ? c.danger : h.cpuPct > 60 ? c.accent : u.barWarm;
          const ramCol = h.memPct > 80 ? c.danger : u.barWarm;
          const diskCol = h.diskPct > 80 ? c.danger : u.barWarm;
          const diskPctClamped = Math.max(0, Math.min(100, Number.isFinite(h.diskPct) ? h.diskPct : 0));

          return v_flex().p(12).gap(9).rounded(10).bg(u.cardBg).border(1).border_color(u.border)
            .child(
              v_flex().gap(2)
                .child(
                  h_flex().items_center().justify_between().gap(8)
                    .child(
                      h_flex().items_center().gap(6).min_w(0)
                        .child(div().size(6.5).rounded(4).flex_none().bg(isOnline ? c.doneText : (this.wakingWorker || this.sleepingWorker) && isWorker ? c.accent : c.faint))
                        .child(div().text_size(12).font_weight(500).text_color(u.title).child(nice))
                    )
                    .child(
                      h_flex().items_center().gap(8).flex_none()
                        .when(Boolean(statusTxt), (el) =>
                          el.child(div().text_size(10.5).text_color((this.wakingWorker || this.sleepingWorker) && isWorker ? c.accent : c.faint).child(statusTxt))
                        )
                        .when(canWake && !this.wakingWorker, (el) =>
                          el.child(
                            div()
                              .id("wake-cloud-worker")
                              .px(8)
                              .py(2)
                              .rounded(6)
                              .bg(u.tileBg)
                              .border(1)
                              .border_color(u.border)
                              .text_size(10.5)
                              .text_color(c.accent)
                              .hover((s) => s.bg(c.hover).border_color(c.accent))
                              .on_click((_e, cx) => this.wakeWorker(cx))
                              .child("Wake")
                          )
                        )
                        .when(canSleep && !this.sleepingWorker && !this.sleepConfirm, (el) =>
                          el.child(
                            div()
                              .id("sleep-cloud-worker")
                              .px(8)
                              .py(2)
                              .rounded(6)
                              .bg(u.tileBg)
                              .border(1)
                              .border_color(u.border)
                              .text_size(10.5)
                              .text_color(c.accent)
                              .hover((s) => s.bg(c.hover).border_color(c.accent))
                              .on_click((_e, cx) => this.requestSleepWorker(cx))
                              .child("Sleep")
                          )
                        )
                        .when(isWorker && this.sleepConfirm, (el) =>
                          el.child(
                            h_flex().gap(4)
                              .child(div().id("confirm-sleep-cloud-worker").px(8).py(2).rounded(6).bg(c.dangerBg).border(1).border_color(c.danger).text_size(10.5).text_color(c.danger).on_click((_e, cx) => this.confirmSleepWorker(cx)).child("Confirm stop VM"))
                              .child(div().id("cancel-sleep-cloud-worker").px(8).py(2).rounded(6).bg(u.tileBg).border(1).border_color(u.border).text_size(10.5).text_color(c.dim).on_click((_e, cx) => this.cancelSleepWorker(cx)).child("Cancel"))
                          )
                        )
                    )
                )
                .when(Boolean(subLine), (el) =>
                  el.child(div().text_size(10).font_family(mono).text_color(c.faint).truncate().child(subLine))
                )
                .when(isWorker && Boolean(this.machineActionStatus), (el) =>
                  el.child(div().text_size(10).font_family(mono).text_color(c.dim).truncate().child(this.machineActionStatus))
                )
            )
            .when(h.cpuPct != null, (el) =>
              el.child(
                v_flex().gap(4)
                  .child(this.renderMetricHeader(c, "cpu.svg", coresLabel, cpuValTxt))
                  .child(this.renderSparkline(c, cpuSeries, 100, cpuCol, u.track))
              )
            )
            .when(h.memPct != null, (el) =>
              el.child(
                v_flex().gap(4)
                  .child(this.renderMetricHeader(c, "ram.svg", ramLabel, `${Math.round(h.memPct)}%`))
                  .child(this.renderSparkline(c, ramSeries, 100, ramCol, u.track))
              )
            )
            .when(h.rxBps != null, (el) =>
              el.child(
                v_flex().gap(4)
                  .child(this.renderMetricHeader(c, "arrow-down.svg", "Download", this.fmtRate(h.rxBps)))
                  .child(this.renderSparkline(c, rxSeries, 0, u.netBar, u.netEmpty))
              )
            )
            .when(h.txBps != null, (el) =>
              el.child(
                v_flex().gap(4)
                  .child(this.renderMetricHeader(c, "arrow-up.svg", "Upload", this.fmtRate(h.txBps)))
                  .child(this.renderSparkline(c, txSeries, 0, u.netBar, u.netEmpty))
              )
            )
            .when(h.diskPct != null, (el) =>
              el.child(
                v_flex().gap(5)
                  .child(this.renderMetricHeader(c, "disk.svg", diskLabel, `${Math.round(h.diskPct)}%`))
                  .child(
                    div().w_full().h(6).rounded(3).bg(u.track)
                      .when(diskPctClamped > 0, (el2) =>
                        el2.child(div().h_full().w(`${Math.max(4, Math.round(diskPctClamped))}%`).rounded(3).bg(diskCol))
                      )
                  )
              )
            );
        }) : [div().text_size(11.5).text_color(c.dim).child("Waiting for live host probe…")])
      );
  }

  render() {
    this.syncRequestedTab();
    const c = palette();
    const u = this.uiTokens(c);
    const mono = this.monoFont();
    const sp = this.activeSpace();
    const df3 = this.ensureDf3();
    const openQCount = df3.state?.openQuestions?.length ?? 0;
    const event = df3.latestEvent;

    const seg = (id, label, alertDot = false) => {
      const on = this.tab === id;
      return h_flex()
        .id(`seg-${id}`)
        .px(8)
        .py(3.5)
        .gap(4)
        .items_center()
        .rounded(6)
        .bg(on ? c.raised : c.surface)
        .border(1)
        .border_color(on ? c.line : c.surface)
        .cursor_pointer()
        .hover((s) => s.text_color(c.text))
        .on_click((_e, cx) => {
          this.tab = id;
          cx.notify();
        })
        .child(
          div()
            .text_size(11)
            .font_weight(on ? 600 : 400)
            .text_color(on ? c.text : c.dim)
            .whitespace_nowrap()
            .child(label),
        )
        .when(alertDot, (el) => el.child(div().size(5).rounded(3).bg(c.accent)));
    };

    const showSnapError = this.tab !== "df3" && Boolean(this.error);

    return v_flex()
      .id("factory-map-root")
      .size_full()
      .min_h(0)
      .bg(c.bg)
      .border_l(1)
      .border_color(c.line)
      .child(
        h_flex()
          .id("factory-map-header")
          .h(52)
          .flex_none()
          .px(10)
          .gap(6)
          .items_center()
          .justify_between()
          .bg(c.bg)
          .border_b(1)
          .border_color(c.line)
          .child(
            h_flex()
              .items_center()
              .gap(7)
              .min_w(0)
              .flex_1()
              .child(svg(`${ASSET}/mark.svg`).size(18).flex_none().text_color(c.accent))
              .child(
                v_flex()
                  .min_w(0)
                  .child(div().text_size(12.8).font_weight(600).text_color(c.text).truncate().child(sp?.name ?? "Darkfactory"))
                  .when(showSnapError, (el) =>
                    el.child(div().text_size(10).text_color(c.danger).truncate().whitespace_nowrap().child(this.error)),
                  ),
              ),
          )
          .child(
            h_flex()
              .items_center()
              .gap(5)
              .flex_none()
              .child(
                h_flex()
                  .id("factory-map-tabs")
                  .p(2)
                  .gap(2)
                  .rounded(8)
                  .bg(c.surface)
                  .border(1)
                  .border_color(c.line)
                  .child(seg("fleet", "Usage"))
                  .child(seg("df3", "Book", openQCount > 0))
                  .child(seg("sessions", "Sessions")),
              )
              .child(
                div()
                  .id("df3-web-btn")
                  .px(7)
                  .py(4)
                  .rounded(6)
                  .border(1)
                  .border_color(c.line)
                  .bg(c.surface)
                  .text_size(10.5)
                  .font_weight(600)
                  .text_color(c.accent)
                  .whitespace_nowrap()
                  .cursor_pointer()
                  .hover((s) => s.bg(c.hover).border_color(c.accent))
                  .on_click((_e, cx) => {
                    cx.spawn(async (cx2) => {
                      await this.openWebObservatory();
                      cx2.notify();
                    });
                  })
                  .child("Web ↗"),
              )
              .child(
                div()
                  .id("toggle-expand")
                  .size(26)
                  .flex()
                  .items_center()
                  .justify_center()
                  .rounded(6)
                  .border(1)
                  .border_color(c.line)
                  .bg(c.surface)
                  .text_color(c.dim)
                  .cursor_pointer()
                  .hover((s) => s.bg(c.hover).text_color(c.text))
                  .on_click(() => this.toggleExpand())
                  .child(svg(`${ASSET}/${this.expanded ? "collapse" : "expand"}.svg`).size(13)),
              ),
          ),
      )
      .when(Boolean(df3.webError), (el) => el.child(
        div().id("df3-web-error").flex_none().px(12).py(6).text_size(11).text_color(c.danger).child(df3.webError),
      ))
      .when(Boolean(event), (el) => el.child(
        h_flex().id("factory-event-banner").flex_none().min_w(0).gap(7).items_center()
          .px(12).py(6).bg(u.tileBg).border_b(1).border_color(u.border)
          .child(div().text_size(11).font_weight(600).text_color(event.level === "warning" ? c.accent : c.soft)
            .whitespace_nowrap().child(event.title))
          .child(div().flex_1().min_w(0).text_size(11).text_color(c.dim).truncate().child(event.body)),
      ))
      .child(
        this.tab === "df3"
          ? df3.render(c, u, mono, this.expanded)
          : this.tab === "sessions"
            ? this.renderSessionsView(c)
            : this.renderFleetView(c),
      );
  }
}
