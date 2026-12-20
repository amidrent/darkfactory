// Live Darkfactory view and controller embedded inside the unified Herdr Factory Map panel.
// Strict GPUI compliance: hex colors only (#00000000 for empty fills), direct svg(path) calls,
// zero cross-mod relative imports, and explicit overflow_y_scroll() on every Book sub-tab.

import { div } from "gpui-kit";
import * as gpuiBase from "gpui-base";
import { exec, panes, run, shared, spaces, terminals } from "herdr";

const { h_flex, v_flex, Textarea, TextareaState } = gpuiBase;
import {
  DF3_WEB_URL,
  DECIDE_PATH,
  LOCAL_DECIDE_SH,
  LOCAL_ANSWER_SH,
  LOCAL_API_SH,
  LOCAL_PUBLIC_ORIGIN_SH,
  LOCAL_REQUEST_SH,
  LOCAL_SCORECARD_SH,
  LOCAL_STATUS_SH,
  PROFILES,
  PROJECT_REGISTRY,
  SCORECARD_PATH,
  STATE_PATH,
  buildAnswerPayload,
  buildTaskPipeline,
  dagLayers,
  factoryEventsRequest,
  findHerdrTargetForTask,
  groupByProject,
  isExpandedUrl,
  joinDf3Url,
  normalizeDf3State,
  normalizeFactoryEvents,
  normalizeFactoryScorecard,
  normalizeRequestParams,
  pickActiveRequest,
  safeLogText,
  sanitizeText,
  sortRequests,
  statusLabel,
  statusTone,
} from "./df3-model.js";

function trunc(s, n) {
  const v = String(s ?? "");
  return v.length > n ? `${v.slice(0, n - 1)}…` : v;
}

function toneColors(c, u, tone) {
  if (tone === "done") return { fg: c.doneText ?? c.done, bg: c.doneBg };
  if (tone === "danger") return { fg: c.danger, bg: c.dangerBg };
  if (tone === "accent") return { fg: c.accent, bg: c.accentBg };
  return { fg: c.dim, bg: u.tileBg };
}

export async function resolveDf3WebUrl({ webUrl = "", workerHost = "cloud-worker" } = {}) {
  const base = effectiveWebUrl(webUrl);
  if (base) return joinDf3Url(base, "/");
  try {
    const res = await exec("sh", ["-c", LOCAL_PUBLIC_ORIGIN_SH], { on: workerHost, timeout: 5000 });
    const raw = String(res?.stdout ?? "").trim();
    if (res?.code === 0 && isExpandedUrl(raw)) {
      return joinDf3Url(raw, "/");
    }
  } catch {
    // Ignore probe errors; caller reports unconfigured URL gracefully.
  }
  return null;
}

export async function openDf3WebObservatory({ webUrl = "", workerHost = "cloud-worker" } = {}) {
  const target = await resolveDf3WebUrl({ webUrl, workerHost });
  if (!target) return false;
  try {
    const result = await exec("sh", ["-c", 'nohup xdg-open "$1" >/dev/null 2>&1 </dev/null &', "_", target], { timeout: 5000 });
    return result?.code === 0;
  } catch {
    return false;
  }
}

function effectiveWebUrl(webUrl) {
  return [webUrl, DF3_WEB_URL, shared("df.webUrl"), shared("df3.webUrl")].find(isExpandedUrl) ?? "";
}

function effectiveOwnerKey(key) {
  const value = key || shared("df.ownerKey") || shared("df3.ownerKey");
  return typeof value === "string" ? value : "";
}

function ownerHeaders(key) {
  const auth = key && `Bearer ${key}`;
  return auth ? { Authorization: auth } : {};
}

// Both mods use the same read path. The zero-configuration path keeps
// serve.env and its credentials on cloud-worker, including on errors.
async function readDf3({ path, script }, decode, options) {
  const baseHttps = effectiveWebUrl(options.webUrl);
  const ownerKey = effectiveOwnerKey(options.ownerKey);
  if (baseHttps && typeof globalThis.fetch === "function") {
    try {
      const res = await globalThis.fetch(joinDf3Url(baseHttps, path), {
        method: "GET",
        redirect: "error",
        signal: globalThis.AbortSignal?.timeout?.(15000),
        headers: ownerHeaders(ownerKey),
      });
      if (res?.ok) return decode(await res.json(), "api_https");
    } catch {
      // The public origin can be absent or unreachable from the desktop.
    }
  }
  // Even a 403 or 404 at the public origin can mask a healthy worker endpoint.
  try {
    const res = await exec("sh", ["-c", script], { on: options.workerHost ?? "cloud-worker", timeout: 15000 });
    if (res?.code === 0 && res.stdout) return decode(JSON.parse(res.stdout), "api_local");
  } catch {
    // An unavailable optional feed must not invalidate the other panels.
  }
  return null;
}

export async function fetchFactoryEvents(after = "0:0", options = {}) {
  return readDf3(factoryEventsRequest(after), normalizeFactoryEvents, options);
}

export async function fetchLiveDf3State(options = {}) {
  const state = await readDf3({ path: STATE_PATH, script: LOCAL_API_SH }, normalizeDf3State, options);
  if (state) return state;
  const statusRes = await exec("sh", ["-c", LOCAL_STATUS_SH], { on: options.workerHost ?? "cloud-worker", timeout: 10000 });
  if (statusRes?.code === 0 && statusRes.stdout) {
    return normalizeDf3State(JSON.parse(statusRes.stdout), "book_status");
  }
  throw new Error(statusRes?.stderr?.trim() || "Darkfactory Book unreachable on cloud-worker");
}

export class Df3Controller {
  constructor({ ownerKey = "", webUrl = "", selectTab } = {}) {
    this.selectTab = selectTab;
    this.ownerKey = typeof ownerKey === "string" ? ownerKey : "";
    this.webUrl = typeof webUrl === "string" ? webUrl : "";
    this.subtab = "schema"; // "schema" | "queue" | "machines" | "book"
    this.selectedReqId = "";
    this.state = null;
    this.scorecard = null;
    this.latestEvent = null;
    this.generation = 0;
    this.error = null;
    this.loading = false;
    this.actionMessage = null;
    this.composerOpen = false;
    this.composerProject = "darkfactory";
    this.composerProfile = PROJECT_REGISTRY.darkfactory.defaultProfile;
    this.composerBusy = false;
    this.answeringId = null;
    this.deciding = false;
    this.decisionInputs = new Map();

    if (typeof TextareaState?.new === "function") {
      this.taskInput = TextareaState.new({ placeholder: "Опишите задачу для Darkfactory…", rows: 3 });
      this.outcomeInput = TextareaState.new({ placeholder: "Критерий приёмки (тесты / результат)", rows: 2 });
    } else {
      this.taskInput = { _v: "", value() { return this._v; }, set_value(v) { this._v = String(v ?? ""); } };
      this.outcomeInput = { _v: "", value() { return this._v; }, set_value(v) { this._v = String(v ?? ""); } };
    }
  }

  effectiveOwnerKey() {
    return effectiveOwnerKey(this.ownerKey);
  }

  effectiveWebUrl() {
    return effectiveWebUrl(this.webUrl);
  }

  async refresh(cx) {
    const generation = ++this.generation;
    const options = { ownerKey: this.ownerKey, webUrl: this.webUrl };
    const scorecard = { path: SCORECARD_PATH, script: LOCAL_SCORECARD_SH };
    this.loading = true;
    const reads = [
      this.refreshState(options, generation),
      readDf3(scorecard, normalizeFactoryScorecard, options).then((result) => {
        if (generation === this.generation) this.scorecard = result;
      }),
      fetchFactoryEvents("0:0", options).then((page) => {
        if (generation === this.generation) this.latestEvent = page?.recent.at(-1) ?? page?.events.at(-1) ?? null;
      }),
    ];
    await Promise.all(reads.map((read) => read.finally(() => {
      if (generation === this.generation) cx?.notify();
    })));
    if (generation === this.generation) this.loading = false;
  }

  async refreshState(options, generation) {
    try {
      const state = await fetchLiveDf3State(options);
      if (generation !== this.generation) return;
      this.state = state;
      this.error = null;
      for (const key of this.decisionInputs.keys()) {
        if (!state.specActions.some(({ review }) => key.startsWith(`${review.ID}-`))) this.decisionInputs.delete(key);
      }
    } catch (err) {
      if (generation !== this.generation) return;
      this.error = safeLogText(err?.message ?? err ?? "dfc unavailable", 160);
    }
  }

  async openWebObservatory() {
    const opened = await openDf3WebObservatory({ webUrl: this.webUrl });
    this.webError = opened ? null : "Не удалось открыть Observatory. Проверьте DF_PUBLIC_ORIGIN на cloud-worker.";
    return opened;
  }

  focusTaskTerminal(task) {
    if (!this.state || !task) return false;
    const target = findHerdrTargetForTask(task, this.state, spaces(), terminals(), panes());
    if (!target) {
      this.actionMessage = `Терминал ${task.id} не найден. Откройте проект ${task.project} в Herdr Spaces.`;
      return false;
    }
    if (target.kind === "pane") {
      if (target.spaceId) run("space.select", { id: target.spaceId });
      run("pane.focus", { terminal: target.terminal });
      return true;
    }
    if (target.kind === "keep") {
      if (target.spaceId) run("space.select", { id: target.spaceId });
      run("terminal.keep", { terminal: target.terminal });
      return true;
    }
    if (target.kind === "tab" && this.selectTab) {
      const space = spaces().find((s) => s.id === target.spaceId);
      const tab = space?.tabs?.find((t) => t.id === target.tabId);
      if (!tab) return false;
      this.selectTab(space, tab);
      return true;
    }
    run("space.select", { id: target.spaceId });
    if (target.tabId) run("tab.select", { id: target.tabId });
    return true;
  }

  async submitNewTask({ project, profile, text, outcome } = {}) {
    if (this.composerBusy) return false;
    const proj = project ?? this.composerProject;
    const prof = profile ?? this.composerProfile;
    const rawText = text ?? this.taskInput.value();
    const rawOutcome = outcome ?? this.outcomeInput.value();
    let req;
    try {
      req = normalizeRequestParams({ project: proj, profile: prof, text: rawText, outcome: rawOutcome });
    } catch (err) {
      this.actionMessage = `Ошибка формы: ${err.message}`;
      return false;
    }
    this.composerBusy = true;
    this.actionMessage = null;
    try {
      const res = await exec(
        "sh",
        [
          "-c",
          LOCAL_REQUEST_SH,
          "_",
          req.project,
          req.profile,
          req.text,
          req.outcome,
        ],
        { on: "cloud-worker", timeout: 12000 },
      );
      if (res?.code !== 0) {
        this.actionMessage = `dfc request отклонён: ${safeLogText(res?.stderr?.trim() || `код ${res?.code ?? "?"}`, 160)}`;
        return false;
      }
      this.taskInput.set_value("");
      this.outcomeInput.set_value("");
      this.composerOpen = false;
      this.actionMessage = `Задача записана в ${req.project} (${req.profile})`;
      await this.refresh();
      return true;
    } catch (err) {
      this.actionMessage = `Ошибка отправки: ${err?.message ?? err}`;
      return false;
    } finally {
      this.composerBusy = false;
    }
  }

  async answerQuestion(question, choice, reason = "") {
    if (this.answeringId) return false;
    // A click can arrive from a tree rendered before the most recent poll.
    if (this.error || !this.state?.writable || !this.state.openQuestions.includes(question)) {
      this.actionMessage = "Ответ не отправлен. Обновите список вопросов и проверьте доступ к записи.";
      return false;
    }
    let payload;
    try {
      payload = buildAnswerPayload({ question, choice, reason });
    } catch (err) {
      this.actionMessage = `Ошибка ответа: ${err.message}`;
      return false;
    }
    this.answeringId = question.id;
    this.actionMessage = null;
    try {
      const token = this.effectiveOwnerKey();
      const baseHttps = this.effectiveWebUrl();
      if (token && isExpandedUrl(baseHttps) && typeof globalThis.fetch === "function") {
        const res = await globalThis.fetch(joinDf3Url(baseHttps, "/api/answer?mode=live"), {
          method: "POST",
          headers: { Authorization: ["Bear" + "er", token].join(" "), "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        });
        if (!res?.ok) throw new Error(`HTTP ${res?.status ?? "err"}`);
      } else {
        const res = await exec("sh", ["-c", LOCAL_ANSWER_SH, "_", JSON.stringify(payload)], {
          on: "cloud-worker",
          timeout: 10000,
        });
        if (res?.code !== 0) {
          throw new Error(res?.stderr?.trim() || `код ${res?.code ?? "?"}`);
        }
      }
      this.actionMessage = `Ответ на ${question.id} записан в книгу`;
      await this.refresh();
      return true;
    } catch (err) {
      this.actionMessage = `Ответ отклонён: ${safeLogText(err?.message ?? err, 160)}`;
      return false;
    } finally {
      this.answeringId = null;
    }
  }

  async submitDecision(payload) {
    if (this.deciding) return false;
    const { Project, CaseID, Ref, Outcome, ChoiceText } = payload;
    const current = this.state?.specActions.find(({ review }) => review.Project === Project && review.CaseID === CaseID);
    const pending = Ref === "ROUND_CAP"
      ? current?.needsRoundCapReset && Outcome === "approved"
      : current?.pendingDecisions.some((finding) => finding.ID === Ref);
    if (this.error || !this.state?.writable || !pending || this.state.source === "book_status") {
      this.actionMessage = "Решение не отправлено. Обновите Книгу и проверьте доступ к записи.";
      return false;
    }
    if (Outcome === "selected_option" && !ChoiceText?.trim()) {
      this.actionMessage = "Введите выбранный вариант.";
      return false;
    }
    this.deciding = true;
    this.actionMessage = "Записываем решение…";
    try {
      const body = JSON.stringify(payload);
      // Write through the same route as the snapshot. Never retry a POST via
      // the worker after a rejected or ambiguous HTTPS response.
      if (this.state.source === "api_https") {
        const base = this.effectiveWebUrl();
        if (!isExpandedUrl(base)) throw new Error("Нет HTTPS-адреса Книги");
        const res = await globalThis.fetch(joinDf3Url(base, DECIDE_PATH), {
          method: "POST",
          redirect: "error",
          signal: globalThis.AbortSignal?.timeout?.(10000),
          headers: { "Content-Type": "application/json", ...ownerHeaders(this.effectiveOwnerKey()) },
          body,
        });
        if (!res?.ok) throw new Error(`HTTP ${res?.status ?? "err"}`);
      } else {
        const res = await exec("sh", ["-c", LOCAL_DECIDE_SH, "_", body], { on: "cloud-worker", timeout: 10000 });
        if (res?.code !== 0) throw new Error(`код ${res?.code ?? "?"}`);
      }
      this.decisionInputs.delete(`${current.review.ID}-${Ref}`);
      this.actionMessage = `${current.review.ID} · ${Ref}: решение записано в Книгу`;
      await this.refresh();
      return true;
    } catch (err) {
      this.actionMessage = `Решение отклонено: ${safeLogText(err?.message ?? err, 160)}. Проверьте доступ и текст.`;
      return false;
    } finally {
      this.deciding = false;
    }
  }

  renderSubHeader(c, u, mono) {
    const srcLabel = !this.state || this.error
      ? "Офлайн"
      : this.state.source === "book_status"
        ? "Book"
        : "Live API";
    const srcColor = !this.state || this.error ? c.danger : (c.doneText ?? c.done);
    const openQCount = (this.state?.openQuestions?.length ?? 0) + (this.state?.specDecisionCount ?? 0);

    return h_flex()
      .id("df3-sub-header")
      .flex_none()
      .px(12)
      .py(7)
      .items_center()
      .justify_between()
      .gap(6)
      .bg(u.cardBg)
      .border_b(1)
      .border_color(u.border)
      .child(
        h_flex()
          .items_center()
          .gap(6)
          .min_w(0)
          .child(
            div()
              .id("df3-source-badge")
              .px(7)
              .py(2)
              .rounded(5)
              .bg(u.tileBg)
              .border(1)
              .border_color(u.border)
              .text_size(10.2)
              .font_family(mono)
              .font_weight(600)
              .text_color(srcColor)
              .whitespace_nowrap()
              .child(srcLabel),
          )
          .when(Boolean(this.state?.slots), (el) =>
            el.child(
              div()
                .text_size(10.2)
                .font_family(mono)
                .text_color(c.faint)
                .whitespace_nowrap()
                .child(`${this.state.slots} слот.`),
            ),
          )
          .when(openQCount > 0, (el) =>
            el.child(
              div()
                .id("df3-open-q-pill")
                .px(7)
                .py(2)
                .rounded(5)
                .bg(c.accentBg)
                .border(1)
                .border_color(c.accent)
                .text_size(10.2)
                .font_family(mono)
                .font_weight(600)
                .text_color(c.accent)
                .whitespace_nowrap()
                .cursor_pointer()
                .on_click((_e, cx) => {
                  this.subtab = "book";
                  cx.notify();
                })
                .child(`Q:${openQCount}`),
            ),
          ),
      )
      .child(
        h_flex()
          .items_center()
          .gap(5)
          .flex_none()
          .child(
            div()
              .id("df3-sub-web-btn")
              .px(7)
              .py(3)
              .rounded(6)
              .bg(u.tileBg)
              .border(1)
              .border_color(u.border)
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
              .id("df3-refresh-btn")
              .px(7)
              .py(3)
              .rounded(6)
              .bg(u.tileBg)
              .border(1)
              .border_color(u.border)
              .text_size(11)
              .text_color(c.soft)
              .cursor_pointer()
              .hover((s) => s.bg(c.hover).text_color(c.text))
              .on_click((_e, cx) => {
                cx.spawn(async (cx2) => {
                  await this.refresh();
                  cx2.notify();
                });
              })
              .child("↻"),
          ),
      );
  }

  renderSubTabBar(c, u) {
    const items = [
      ["schema", "Схема"],
      ["queue", "Очередь"],
      ["machines", "Машины"],
      ["book", "Книга"],
    ];
    return h_flex()
      .id("df3-sub-tabs")
      .flex_none()
      .px(10)
      .py(6)
      .gap(4)
      .bg(c.bg)
      .border_b(1)
      .border_color(u.border)
      .children(
        items.map(([id, label]) => {
          const active = this.subtab === id;
          return div()
            .id(`tab-${id}`)
            .flex_1()
            .px(6)
            .py(4)
            .rounded(6)
            .bg(active ? c.raised : "#00000000")
            .border(1)
            .border_color(active ? c.line : "#00000000")
            .text_size(11)
            .font_weight(active ? 600 : 400)
            .text_color(active ? c.text : c.dim)
            .whitespace_nowrap()
            .cursor_pointer()
            .hover((s) => s.text_color(c.text))
            .on_click((_e, cx) => {
              this.subtab = id;
              cx.notify();
            })
            .child(label);
        }),
      );
  }

  renderTaskPipelineCard(c, u, mono, task) {
    const stages = buildTaskPipeline(task, this.state);
    const tone = toneColors(c, u, statusTone(task.status));
    return v_flex()
      .id(`schema-task-${task.id}`)
      .p(10)
      .gap(7)
      .rounded(10)
      .bg(u.cardBg)
      .border(1)
      .border_color(u.border)
      .cursor_pointer()
      .hover((s) => s.border_color(c.line))
      .on_click((_e, cx) => {
        this.focusTaskTerminal(task);
        cx.notify();
      })
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .gap(6)
          .child(
            h_flex()
              .items_center()
              .gap(6)
              .min_w(0)
              .child(div().text_size(11).font_family(mono).font_weight(600).text_color(c.accent).child(task.id))
              .when(Boolean(task.sha), (el) =>
                el.child(div().text_size(10.2).font_family(mono).text_color(c.faint).child(task.sha.slice(0, 7))),
              )
              .child(div().text_size(10.2).font_family(mono).text_color(c.dim).child(`P${task.priority}`)),
          )
          .child(
            div()
              .px(6)
              .py(2)
              .rounded(5)
              .bg(tone.bg)
              .text_size(10.2)
              .font_weight(500)
              .text_color(tone.fg)
              .whitespace_nowrap()
              .child(statusLabel(task.status)),
          ),
      )
      .child(div().text_size(12).font_weight(600).text_color(u.title).child(trunc(task.title, 110)))
      .child(
        h_flex()
          .gap(4)
          .children(
            stages.map((st, idx) => {
              const sc = toneColors(c, u, statusTone(st.status));
              return h_flex()
                .flex_1()
                .min_w(0)
                .items_center()
                .gap(3)
                .child(
                  v_flex()
                    .id(`stage-${task.id}-${st.key}`)
                    .flex_1()
                    .min_w(0)
                    .px(6)
                    .py(5)
                    .gap(2)
                    .rounded(6)
                    .bg(sc.bg)
                    .border(1)
                    .border_color(u.border)
                    .child(div().text_size(10).font_weight(600).text_color(sc.fg).truncate().child(st.label))
                    .child(div().text_size(9.5).font_family(mono).text_color(c.dim).truncate().child(trunc(st.sub, 16))),
                )
                .when(idx < stages.length - 1, (el) =>
                  el.child(div().text_size(10).text_color(c.faint).flex_none().child("→")),
                );
            }),
          ),
      );
  }

  renderSchemaTab(c, u, mono, expanded) {
    const reqs = sortRequests(this.state);
    const active = pickActiveRequest(this.state, this.selectedReqId);
    if (!active) {
      return div().p(12).text_size(12).text_color(c.dim).child("В книге пока нет просьб.");
    }
    const tasks = this.state.tasks.filter((t) => t.request === active.id);
    const layers = dagLayers(tasks);
    const reqTone = toneColors(c, u, statusTone(active.status));

    return v_flex()
      .gap(10)
      .child(
        h_flex()
          .gap(5)
          .flex_wrap()
          .children(
            reqs.slice(0, 8).map((r) => {
              const sel = r.id === active.id;
              return div()
                .id(`req-pill-${r.id}`)
                .px(8)
                .py(3.5)
                .rounded(6)
                .bg(sel ? c.raised : u.cardBg)
                .border(1)
                .border_color(sel ? c.accent : u.border)
                .text_size(10.5)
                .font_family(mono)
                .text_color(sel ? c.text : c.dim)
                .cursor_pointer()
                .hover((s) => s.border_color(sel ? c.accent : c.line))
                .on_click((_e, cx) => {
                  this.selectedReqId = r.id;
                  cx.notify();
                })
                .child(`${r.id} · ${statusLabel(r.status)}`);
            }),
          ),
      )
      .child(
        v_flex()
          .p(11)
          .gap(5)
          .rounded(10)
          .bg(u.cardBg)
          .border(1)
          .border_color(u.border)
          .child(
            h_flex()
              .items_center()
              .justify_between()
              .gap(6)
              .child(
                div()
                  .text_size(10.5)
                  .font_family(mono)
                  .text_color(c.dim)
                  .truncate()
                  .child(`${PROJECT_REGISTRY[active.project]?.name ?? active.project} · ${active.id} · ${active.profile}`),
              )
              .child(
                div()
                  .px(6)
                  .py(2)
                  .rounded(5)
                  .bg(reqTone.bg)
                  .text_size(10)
                  .font_weight(500)
                  .text_color(reqTone.fg)
                  .whitespace_nowrap()
                  .child(statusLabel(active.status)),
              ),
          )
          .child(div().text_size(12.5).font_weight(600).text_color(u.hero).child(active.title))
          .when(Boolean(active.outcome), (el) =>
            el.child(div().text_size(11).text_color(c.dim).child(trunc(active.outcome, 180))),
          ),
      )
      .child(
        tasks.length === 0
          ? div().p(10).text_size(11.5).text_color(c.dim).child("Задачи ещё не спланированы")
          : expanded && layers.length > 1
            ? h_flex()
                .gap(10)
                .items_start()
                .children(
                  layers.map((col, idx) =>
                    v_flex()
                      .flex_1()
                      .min_w(0)
                      .gap(8)
                      .child(div().text_size(10.5).font_family(mono).text_color(c.dim).child(`Этап ${idx + 1}`))
                      .children(col.map((t) => this.renderTaskPipelineCard(c, u, mono, t))),
                  ),
                )
            : v_flex()
                .gap(8)
                .children(tasks.map((t) => this.renderTaskPipelineCard(c, u, mono, t))),
      );
  }

  renderQueueTab(c, u, mono) {
    const groups = groupByProject(this.state);
    const projectIds = this.state.projects.map((p) => p.id);

    return v_flex()
      .gap(10)
      .child(
        h_flex()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            div()
              .text_size(10.8)
              .font_family(mono)
              .text_color(c.dim)
              .child(`Проектов: ${groups.length} · Слотов: ${this.state.slots || "—"}`),
          )
          .child(
            div()
              .id("df3-new-task-toggle")
              .px(9)
              .py(4)
              .rounded(6)
              .bg(c.raised)
              .border(1)
              .border_color(c.accent)
              .text_size(11)
              .font_weight(600)
              .text_color(c.text)
              .whitespace_nowrap()
              .cursor_pointer()
              .hover((s) => s.bg(c.hover))
              .on_click((_e, cx) => {
                this.composerOpen = !this.composerOpen;
                cx.notify();
              })
              .child(this.composerOpen ? "Скрыть форму" : "+ Новая задача"),
          ),
      )
      .when(this.composerOpen, (el) =>
        el.child(
          v_flex()
            .id("df3-composer")
            .p(11)
            .gap(8)
            .rounded(10)
            .bg(u.cardBg)
            .border(1)
            .border_color(c.accent)
            .child(div().text_size(11.5).font_weight(600).text_color(u.title).child("Новая задача в Darkfactory Book"))
            .child(
              h_flex()
                .gap(5)
                .flex_wrap()
                .children(
                  projectIds.map((pid) => {
                    const sel = this.composerProject === pid;
                    return div()
                      .id(`compose-proj-${pid}`)
                      .px(7)
                      .py(2.5)
                      .rounded(5)
                      .bg(sel ? c.raised : u.tileBg)
                      .border(1)
                      .border_color(sel ? c.accent : u.border)
                      .text_size(10.5)
                      .text_color(sel ? c.text : c.dim)
                      .cursor_pointer()
                      .on_click((_e, cx) => {
                        this.composerProject = pid;
                        this.composerProfile = PROJECT_REGISTRY[pid]?.defaultProfile ?? "feature";
                        cx.notify();
                      })
                      .child(PROJECT_REGISTRY[pid]?.name ?? pid);
                  }),
                ),
            )
            .child(
              h_flex()
                .gap(5)
                .flex_wrap()
                .children(
                  PROFILES.map((prof) => {
                    const sel = this.composerProfile === prof;
                    return div()
                      .id(`compose-prof-${prof}`)
                      .px(7)
                      .py(2.5)
                      .rounded(5)
                      .bg(sel ? c.accentBg : u.tileBg)
                      .border(1)
                      .border_color(sel ? c.accent : u.border)
                      .text_size(10.5)
                      .font_family(mono)
                      .text_color(sel ? c.accent : c.dim)
                      .cursor_pointer()
                      .on_click((_e, cx) => {
                        this.composerProfile = prof;
                        cx.notify();
                      })
                      .child(prof);
                  }),
                ),
            )
            .child(
              typeof Textarea?.new === "function"
                ? div().border(1).border_color(u.border).rounded(7).bg(u.tileBg).child(Textarea.new(this.taskInput))
                : div().id("compose-text-fallback").text_size(11).text_color(c.dim).child(this.taskInput.value() || "Текст задачи"),
            )
            .child(
              typeof Textarea?.new === "function"
                ? div().border(1).border_color(u.border).rounded(7).bg(u.tileBg).child(Textarea.new(this.outcomeInput))
                : div().id("compose-outcome-fallback").text_size(11).text_color(c.dim).child(this.outcomeInput.value() || "Критерий приёмки"),
            )
            .child(
              div()
                .id("df3-compose-submit")
                .px(10)
                .py(5)
                .rounded(6)
                .bg(c.raised)
                .border(1)
                .border_color(c.accent)
                .text_size(11.2)
                .font_weight(600)
                .text_color(c.accent)
                .cursor_pointer()
                .hover((s) => s.bg(c.hover))
                .on_click((_e, cx) => {
                  cx.spawn(async (cx2) => {
                    await this.submitNewTask();
                    cx2.notify();
                  });
                })
                .child(this.composerBusy ? "Записываем…" : "Записать в книгу"),
            ),
        ),
      )
      .children(
        groups.map(({ project, requests, tasks, activeCount }) =>
          v_flex()
            .id(`queue-project-${project.id}`)
            .p(10)
            .gap(6)
            .rounded(10)
            .bg(u.cardBg)
            .border(1)
            .border_color(u.border)
            .child(
              h_flex()
                .items_center()
                .justify_between()
                .gap(6)
                .child(div().text_size(11.5).font_weight(600).text_color(u.title).truncate().child(`№${project.rank} ${project.name}`))
                .child(
                  div()
                    .text_size(10.2)
                    .font_family(mono)
                    .text_color(activeCount > 0 ? c.accent : c.dim)
                    .whitespace_nowrap()
                    .child(`${tasks.length} зад. · ${project.defaultProfile}`),
                ),
            )
            .when(requests.length > 0, (el) =>
              el.children(
                requests.slice(0, 4).map((req) => {
                  const tc = toneColors(c, u, statusTone(req.status));
                  return h_flex()
                    .id(`queue-req-${req.id}`)
                    .px(8)
                    .py(5)
                    .rounded(6)
                    .bg(u.tileBg)
                    .items_center()
                    .justify_between()
                    .gap(6)
                    .cursor_pointer()
                    .hover((s) => s.bg(c.hover))
                    .on_click((_e, cx) => {
                      this.selectedReqId = req.id;
                      this.subtab = "schema";
                      cx.notify();
                    })
                    .child(div().flex_1().min_w(0).text_size(10.8).text_color(c.soft).truncate().child(`${req.id} · ${trunc(req.title, 48)}`))
                    .child(div().text_size(10.2).font_weight(500).text_color(tc.fg).whitespace_nowrap().child(statusLabel(req.status)));
                }),
              ),
            ),
        ),
      );
  }

  renderMachinesTab(c, u, mono) {
    return v_flex()
      .gap(12)
      .child(
        v_flex()
          .gap(7)
          .child(div().px(2).text_size(11.5).font_weight(600).text_color(c.dim).child("Узлы парка (dfc meter)"))
          .children(
            this.state.hosts.map((h) => {
              const usedMiB = h.totalMiB > 0 ? Math.max(0, h.totalMiB - h.freeMiB) : 0;
              const ramPct = h.totalMiB > 0 ? Math.round((usedMiB * 100) / h.totalMiB) : 0;
              return v_flex()
                .id(`machine-card-${h.id}`)
                .p(11)
                .gap(5)
                .rounded(10)
                .bg(u.cardBg)
                .border(1)
                .border_color(u.border)
                .child(
                  h_flex()
                    .items_center()
                    .justify_between()
                    .gap(6)
                    .child(
                      h_flex()
                        .items_center()
                        .gap(6)
                        .child(div().size(6.5).rounded(4).bg(h.online ? (c.doneText ?? c.done) : c.faint))
                        .child(div().text_size(12).font_weight(600).text_color(u.title).child(h.id)),
                    )
                    .child(div().text_size(10.2).font_family(mono).text_color(c.dim).child(h.hasSample ? h.role : "Нет замера")),
                )
                .when(h.hasSample, (el) =>
                  el.child(
                    h_flex()
                      .justify_between()
                      .gap(6)
                      .flex_wrap()
                      .text_size(10.5)
                      .font_family(mono)
                      .text_color(c.soft)
                      .child(`CPU ${h.cpu}%`)
                      .child(`RAM ${h.freeMiB}/${h.totalMiB} MiB (${ramPct}%)`)
                      .child(`Disk ${h.disk}%`),
                  ),
                )
                .when(!h.hasSample && h.freeMiB > 0, (el) =>
                  el.child(div().text_size(10.5).font_family(mono).text_color(c.dim).child(`RAM свободно: ${h.freeMiB} MiB · ждёт dfc meter`)),
                );
            }),
          ),
      )
      .child(
        v_flex()
          .p(11)
          .gap(8)
          .rounded(10)
          .bg(u.cardBg)
          .border(1)
          .border_color(u.border)
          .child(div().text_size(11.5).font_weight(600).text_color(u.title).child("Квоты провайдеров (Darkfactory)"))
          .children(
            this.state.quota.map((q) => {
              const fg = q.pct < 15 ? c.danger : q.pct < 40 ? c.accent : u.barCalm;
              return v_flex()
                .id(`quota-bar-${q.key}`)
                .gap(4)
                .child(
                  h_flex()
                    .justify_between()
                    .gap(6)
                    .child(div().text_size(10.8).font_family(mono).text_color(c.soft).truncate().child(q.key))
                    .child(div().text_size(10.8).font_family(mono).font_weight(600).text_color(fg).whitespace_nowrap().child(`${q.pct}%`)),
                )
                .child(
                  div()
                    .h(6)
                    .w_full()
                    .rounded(3)
                    .bg(u.track)
                    .when(q.pct > 0, (el) => el.child(div().h(6).w(`${Math.max(3, q.pct)}%`).rounded(3).bg(fg))),
                );
            }),
          )
          .children(
            this.state.probes.map((pr) =>
              h_flex()
                .id(`probe-row-${pr.provider}`)
                .justify_between()
                .gap(6)
                .child(div().text_size(10.5).font_family(mono).text_color(c.dim).child(pr.provider))
                .child(div().text_size(10.5).font_family(mono).text_color(c.dim).child(statusLabel(pr.state))),
            ),
          ),
      );
  }

  renderSpecDecision(c, u, action, finding) {
    const { review } = action;
    const ref = finding?.ID ?? "ROUND_CAP";
    const key = `${review.ID}-${ref}`;
    const writable = this.state.writable && !this.error && this.state.source !== "book_status";
    if (writable && !this.decisionInputs.has(key) && TextareaState?.new && Textarea?.new) {
      const placeholder = finding ? "Комментарий или выбранный вариант" : "Комментарий (необязательно)";
      this.decisionInputs.set(key, TextareaState.new({ placeholder, rows: 1 }));
    }
    const input = this.decisionInputs.get(key);
    const button = (outcome, label) => {
      const enabled = writable && !this.deciding && (outcome !== "selected_option" || Boolean(input));
      return div().id(`decide-${key}-${outcome}`).px(8).py(5).rounded(6).bg(u.cardBg)
        .border(1).border_color(u.border).text_size(11).font_weight(600).text_color(enabled ? c.text : c.dim)
        .when(enabled, (el) => el.cursor_pointer().hover((s) => s.bg(c.hover)).on_click((_e, cx) =>
          cx.spawn(async (cx2) => {
            const text = sanitizeText(input?.value(), 241);
            if (!this.state?.specActions.includes(action)) {
              this.actionMessage = "Книга обновилась. Проверьте актуальное решение.";
            } else if (text.length > 240) {
              this.actionMessage = "Сократите текст до 240 символов.";
            } else {
              const selecting = outcome === "selected_option";
              const payload = {
                Project: review.Project, Kind: "spec_finding", CaseID: review.CaseID, Ref: ref, Outcome: outcome,
                Reason: (!selecting && text) || (finding ? "Owner decision via Herdr Book" : "Owner approved round-cap reset via Herdr Book"),
                ...(selecting ? { ChoiceText: text } : {}),
              };
              const posted = this.submitDecision(payload);
              cx2.notify();
              await posted;
            }
            cx2.notify();
          })))
        .child(label);
    };
    return v_flex().gap(5)
      .when(Boolean(finding), (el) => el
        .child(div().text_size(11).font_weight(600).text_color(c.text).child(`${ref} · ${finding.Category ?? ""}`))
        .child(div().text_size(11).text_color(c.dim).child(trunc(finding.EvidenceRef, 220))))
      .when(writable && Boolean(input), (el) => el.child(div().border(1).border_color(u.border).rounded(6).bg(u.tileBg).child(Textarea.new(input))))
      .child(h_flex().gap(5).flex_wrap()
        .child(button("approved", finding ? "Одобрить" : "Снять лимит раундов (ROUND_CAP)"))
        .when(Boolean(finding), (el) => el
          .child(button("selected_option", "Выбрать вариант"))
          .when(review.Round < (action.maxRounds ?? 5), (sub) => sub.child(button("rejected", "Отклонить")))));
  }

  renderBookTab(c, u, mono) {
    const canAnswer = this.state.writable && !this.error && !this.answeringId;
    const specActions = this.state.specActions ?? [];
    const count = this.state.openQuestions.length + (this.state.specDecisionCount ?? 0);
    return v_flex()
      .gap(12)
      .child(
        v_flex()
          .gap(7)
          .child(
            div()
              .px(2)
              .text_size(11.5)
              .font_weight(600)
              .text_color(count ? c.accent : c.dim)
              .child(`Нужен владелец (${count})`),
          )
          .children(specActions.map((action) => {
            const { review, maxRounds, needsRoundCapReset, pendingDecisions } = action;
            return v_flex().id(`spec-review-${review.ID}`).gap(8).p(11).rounded(10)
              .bg(c.accentBg).border(1).border_color(c.accent)
              .child(div().text_size(11).font_weight(600).text_color(c.accent)
                .child(`Спецификация · ${review.Project} · ${review.CaseID}`))
              .child(div().text_size(11).font_family(mono).text_color(c.text).child(`${review.ID} · Round ${review.Round}/${maxRounds}`))
              .when(needsRoundCapReset, (el) => el.child(this.renderSpecDecision(c, u, action)))
              .children(pendingDecisions.map((finding) => this.renderSpecDecision(c, u, action, finding)));
          }))
          .when(count === 0, (el) =>
            el.child(div().p(10).rounded(8).bg(u.cardBg).border(1).border_color(u.border).text_size(11).text_color(c.dim).child("Открытых вопросов нет")),
          )
          .children(
            this.state.openQuestions.map((q) =>
              v_flex()
                .id(`question-card-${q.id}`)
                .p(11)
                .gap(7)
                .rounded(10)
                .bg(c.accentBg)
                .border(1)
                .border_color(c.accent)
                .child(
                  h_flex()
                    .justify_between()
                    .gap(6)
                    .child(div().text_size(11).font_family(mono).font_weight(600).text_color(c.accent).child(`${q.id} · ${q.task || q.project}`))
                    .child(div().text_size(10).font_family(mono).text_color(c.dim).child(q.kind)),
                )
                .child(div().text_size(11.5).text_color(c.text).child(q.text))
                .child(
                  h_flex()
                    .gap(6)
                    .flex_wrap()
                    .children(
                      q.options.map((opt, idx) =>
                        div()
                          .id(`answer-${q.id}-${idx}`)
                          .px(8)
                          .py(4)
                          .rounded(6)
                          .bg(opt.recommended ? c.raised : u.cardBg)
                          .border(1)
                          .border_color(opt.recommended ? c.accent : u.border)
                          .text_size(10.8)
                          .font_weight(600)
                          .text_color(canAnswer ? c.text : c.dim)
                          .when(canAnswer, (el) => el.cursor_pointer()
                            .hover((s) => s.bg(c.hover))
                            .on_click((_e, cx) => {
                              cx.spawn(async (cx2) => {
                                await this.answerQuestion(q, idx, opt.text);
                                cx2.notify();
                              });
                            }))
                          .child(opt.recommended ? `${opt.text} ★` : opt.text),
                      ),
                    ),
                ),
            ),
          ),
      )
      .child(
        v_flex()
          .gap(7)
          .child(div().px(2).text_size(11.5).font_weight(600).text_color(c.dim).child(`Доказательства в книге (${this.state.proofs.length})`))
          .when(this.state.proofs.length === 0, (el) =>
            el.child(div().p(10).rounded(8).bg(u.cardBg).border(1).border_color(u.border).text_size(11).text_color(c.dim).child("Подтверждённых доказательств пока нет")),
          )
          .children(
            this.state.proofs.map((p) => {
              const ok = p.published || p.accepted;
              return h_flex()
                .id(`proof-row-${p.id}`)
                .p(10)
                .rounded(10)
                .bg(u.cardBg)
                .border(1)
                .border_color(u.border)
                .items_center()
                .justify_between()
                .gap(8)
                .child(
                  v_flex()
                    .gap(3)
                    .min_w(0)
                    .child(
                      div()
                        .text_size(11)
                        .font_family(mono)
                        .font_weight(600)
                        .text_color(u.title)
                        .truncate()
                        .child(`${p.id} · ${p.task} · ${p.sha.slice(0, 7)}`),
                    )
                    .child(
                      div()
                        .text_size(10.2)
                        .font_family(mono)
                        .text_color(c.dim)
                        .child(`L1: ${p.checks} · ${p.l2Skipped ? "L2 quick" : p.l2 ? "L2 ✓" : "—"}`),
                    ),
                )
                .child(
                  div()
                    .px(7)
                    .py(2.5)
                    .rounded(5)
                    .bg(ok ? c.doneBg : c.dangerBg)
                    .text_size(10.2)
                    .font_weight(600)
                    .text_color(ok ? (c.doneText ?? c.done) : c.danger)
                    .whitespace_nowrap()
                    .child(p.published ? "Выпуск ✓" : p.accepted ? "Книга ✓" : p.failed || "Сбой"),
                );
            }),
          ),
      );
  }

  render(c, u, mono, expanded = false) {
    const body = !this.state
      ? v_flex()
          .p(12)
          .gap(6)
          .rounded(10)
          .bg(u.cardBg)
          .border(1)
          .border_color(u.border)
          .child(div().text_size(12.5).font_weight(600).text_color(u.title).child(this.error ? "Книга Darkfactory недоступна" : "Загружаем Darkfactory Book…"))
          .when(Boolean(this.error), (el) =>
            el.child(div().text_size(11).font_family(mono).text_color(c.danger).child(this.error)),
          )
      : this.subtab === "schema"
        ? this.renderSchemaTab(c, u, mono, expanded)
        : this.subtab === "queue"
          ? this.renderQueueTab(c, u, mono)
          : this.subtab === "machines"
            ? this.renderMachinesTab(c, u, mono)
            : this.renderBookTab(c, u, mono);

    return v_flex()
      .id("df3-panel-root")
      .flex_1()
      .min_h(0)
      .w_full()
      .bg(c.bg)
      .text_color(c.text)
      .child(this.renderSubHeader(c, u, mono))
      .child(this.renderSubTabBar(c, u))
      .when(Boolean(this.actionMessage), (el) =>
        el.child(
          div()
            .id("df3-action-banner")
            .flex_none()
            .px(12)
            .py(6)
            .bg(u.tileBg)
            .border_b(1)
            .border_color(u.border)
            .text_size(10.8)
            .text_color(c.accent)
            .child(this.actionMessage),
        ),
      )
      .child(
        v_flex()
          .id(`df3-scroll-${this.subtab}`)
          .flex_1()
          .min_h(0)
          .w_full()
          .px(12)
          .pt(10)
          .pb(32)
          .gap(10)
          .overflow_y_scroll()
          .child(body),
      );
  }
}
