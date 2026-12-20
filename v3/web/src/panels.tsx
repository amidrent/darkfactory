import { useState, useEffect, useLayoutEffect, useRef } from "react";
import {
  Search,
  Plus,
  ArrowUpRight,
  ChevronRight,
  ShieldCheck,
  GitBranch,
  GitCommitHorizontal,
  AlertTriangle,
  Cpu,
  HardDrive,
  MemoryStick,
  Gauge,
  ShieldAlert,
  PauseCircle,
} from "lucide-react";
import {
  list,
  label,
  tone,
  title,
  dur,
  lanes,
  profiles,
  taskStages,
  actionableSpecReviews,
  type Decision,
  type SpecFinding,
  type SpecReview,
  type Run,
  type Row,
  type Host,
  type AuthWarning,
  type MemGuard,
} from "./model";
import { useUI, Switch, Empty, Status, mini } from "./main";
import { specDecisionPayload, type FindingOutcome } from "./owner";
export { Timeline, Ledger, Detail, Diagnostics };

const HOST_ORDER: Record<string, number> = {
  "cloud-worker": 1,
  "cloud-hub": 2,
  "cloud-brain": 3,
  laptop: 4,
};

function sortHostNames(names: string[]) {
  return [...names].sort((a, b) => {
    const oa = HOST_ORDER[a] ?? 99;
    const ob = HOST_ORDER[b] ?? 99;
    if (oa !== ob) return oa - ob;
    return a.localeCompare(b);
  });
}

function meterTone(pct: number, invert = false) {
  const v = invert ? 100 - pct : pct;
  if (v >= 85) return "red";
  if (v >= 65) return "amber";
  return "green";
}

function quotaTone(pct: number) {
  if (pct < 15) return "red";
  if (pct < 40) return "amber";
  return "green";
}

function FleetSummary({
  hosts,
  hostMap,
  activeRunsByHost,
  quota,
  probes,
  authWarnings,
  memGuards,
  slots,
  freeMiB,
  clock,
}: {
  hosts: string[];
  hostMap: Record<string, Host | null>;
  activeRunsByHost: Record<string, Run[]>;
  quota: Record<string, number> | null;
  probes?: Record<string, string>;
  authWarnings?: AuthWarning[];
  memGuards?: MemGuard[];
  slots: number;
  freeMiB: number;
  clock: (t: number) => string;
}) {
  const quotaEntries = Object.entries(quota ?? {}).sort(([a], [b]) =>
    a.localeCompare(b),
  );
  const probeOnly = Object.entries(probes ?? {})
    .filter(
      ([prov]) =>
        !quotaEntries.some(([k]) =>
          k.toLowerCase().startsWith(prov.toLowerCase()),
        ),
    )
    .sort(([a], [b]) => a.localeCompare(b));

  return (
    <div className="fleetSummary">
      <section className="fleetHosts">
        <div className="line wrap">
          <h2>Узлы парка · {hosts.length}</h2>
          <span className="muted">
            Мест · <code>{slots || "—"}</code> · Свободно ·{" "}
            <code>{freeMiB ? `${freeMiB} МиБ` : "—"}</code>
          </span>
        </div>
        {hosts.length ? (
          <div className="hostCards">
            {hosts.map((id) => {
              const h = hostMap[id];
              const active = activeRunsByHost[id] ?? [];
              const total = h?.Total ?? 0;
              const usedMiB = total > 0 ? Math.max(0, total - (h?.Free ?? 0)) : 0;
              const ramPct = total > 0 ? Math.round((usedMiB * 100) / total) : 0;
              const cpuPct = Math.round(h?.CPU ?? 0);
              const diskPct = Math.round(h?.Disk ?? 0);
              const online = Boolean(h && h.Online !== false);
              return (
                <div className="hostCard" key={id}>
                  <div className="hostCardHead">
                    <span className="flex items-center gap-2">
                      <i className={"led " + (online ? "green" : "muted")} />
                      <b>{id}</b>
                    </span>
                    <span className="hostRole">
                      {h?.Role ? label(h.Role) : "Нет замера"}
                    </span>
                  </div>
                  {h ? (
                    <>
                      <div className="metricRows">
                        <div className="metricRow">
                          <span className="metricLabel">
                            <Cpu /> ЦП
                          </span>
                          <div className="barTrack">
                            <div
                              className={"barFill " + meterTone(cpuPct)}
                              style={{ width: `${Math.min(100, Math.max(0, cpuPct))}%` }}
                            />
                          </div>
                          <code>{cpuPct}%</code>
                        </div>
                        <div className="metricRow">
                          <span className="metricLabel">
                            <MemoryStick /> ОЗУ
                          </span>
                          <div className="barTrack">
                            <div
                              className={"barFill " + meterTone(ramPct)}
                              style={{ width: `${Math.min(100, Math.max(0, ramPct))}%` }}
                            />
                          </div>
                          <code>
                            {total > 0
                              ? `${h.Free}/${total} МиБ`
                              : `${h.Free} МиБ`}
                          </code>
                        </div>
                        <div className="metricRow">
                          <span className="metricLabel">
                            <HardDrive /> Диск
                          </span>
                          <div className="barTrack">
                            <div
                              className={"barFill " + meterTone(diskPct)}
                              style={{ width: `${Math.min(100, Math.max(0, diskPct))}%` }}
                            />
                          </div>
                          <code>{diskPct}%</code>
                        </div>
                        <div className="metricRow compact">
                          <span className="metricLabel">
                            <Gauge /> LA
                          </span>
                          <code>
                            {typeof h.Load === "number"
                              ? h.Load.toFixed(2)
                              : "—"}
                          </code>
                          <span className="muted">
                            {h.At ? clock(h.At) : ""} · Активных:{" "}
                            <code>{active.length}</code>
                          </span>
                        </div>
                      </div>
                      {active.length > 0 && (
                        <div className="runChips">
                          {active.map((r) => {
                            const usage = h.Runs?.[r.ID];
                            return (
                              <code className="runChip" key={r.ID}>
                                {r.Task} · {label(r.Role)}
                                {usage
                                  ? ` · ${Math.round(usage.CPU)}% · ${usage.MiB} МиБ`
                                  : ""}
                              </code>
                            );
                          })}
                        </div>
                      )}
                    </>
                  ) : (
                    <p className="hostOffline">
                      Замер ещё не поступал. Запустите{" "}
                      <code>dfc meter</code> на узле.
                    </p>
                  )}
                </div>
              );
            })}
          </div>
        ) : (
          <Empty>Узлы ещё не зарегистрированы</Empty>
        )}
      </section>

      <section className="quotaPanel">
        <div className="line">
          <h2>Квоты провайдеров</h2>
        </div>
        <div className="pad stack">
          {quotaEntries.length > 0 || probeOnly.length > 0 ? (
            <>
              {quotaEntries.map(([provider, pct]) => (
                <div className="quotaRow" key={provider}>
                  <div className="flex justify-between">
                    <code>{provider}</code>
                    <b className={quotaTone(pct)}>{pct}%</b>
                  </div>
                  <div className="barTrack">
                    <div
                      className={"barFill " + quotaTone(pct)}
                      style={{
                        width: `${Math.min(100, Math.max(0, pct))}%`,
                      }}
                    />
                  </div>
                </div>
              ))}
              {probeOnly.map(([prov, state]) => (
                <div className="quotaRow" key={prov}>
                  <div className="flex justify-between">
                    <code>{prov}</code>
                    <span className="muted">{label(state)}</span>
                  </div>
                  <div className="barTrack">
                    <div className="barFill muted" style={{ width: "0%" }} />
                  </div>
                </div>
              ))}
            </>
          ) : (
            <Empty>Данные о квотах провайдеров ещё не получены</Empty>
          )}
          {((authWarnings?.length ?? 0) > 0 || (memGuards?.length ?? 0) > 0) && (
            <div className="fleetGuards">
              {(authWarnings ?? []).map((w) => (
                <div
                  key={`${w.provider}-${w.code}`}
                  className={
                    "guardBadge " + (w.severity === "crit" ? "crit" : "warn")
                  }
                >
                  <ShieldAlert aria-hidden="true" />
                  <span>
                    <code>{w.provider}</code> · {w.message}
                  </span>
                </div>
              ))}
              {(memGuards ?? []).map((g) => (
                <div
                  key={`${g.machine}-${g.code}`}
                  className={
                    "guardBadge " + (g.severity === "crit" ? "crit" : "warn")
                  }
                >
                  <PauseCircle aria-hidden="true" />
                  <span>{g.message}</span>
                </div>
              ))}
            </div>
          )}
        </div>
      </section>
    </div>
  );
}

function Timeline({ machines }: { machines: boolean }) {
  const { s, project, open, clock } = useUI(),
    [machine, choose] = useState(""),
    tasks = list(s.Tasks).filter((t) => !project || project === t.Project),
    runs = list(s.Runs).filter(
      (r) =>
        tasks.some((t) => t.ID === r.Task) &&
        (!machine || r.Machine === machine),
    ),
    hosts = sortHostNames(Object.keys(s.Hosts ?? {})),
    start = Math.min(...runs.map((r) => r.Start), s.At - 60000),
    span = Math.max(1, s.At - start);

  const activeRunsByHost: Record<string, Run[]> = {};
  for (const r of list(s.Runs)) {
    if (!r.End) {
      (activeRunsByHost[r.Machine] ??= []).push(r);
    }
  }

  const groups = machines
    ? hosts
        .filter((h) => !machine || machine === h)
        .map((h) => ({ id: h, rows: runs.filter((r) => r.Machine === h) }))
    : tasks
        .map((t) => ({ id: t.ID, rows: runs.filter((r) => r.Task === t.ID) }))
        .filter((v) => v.rows.length);

  const axis = useRef<HTMLDivElement>(null),
    [width, size] = useState(240);
  useLayoutEffect(() => {
    if (!axis.current) return;
    const ro = new ResizeObserver(([entry]) =>
      size(Math.max(44, entry.contentRect.width)),
    );
    ro.observe(axis.current);
    return () => ro.disconnect();
  }, []);

  const hit = (r: Run) => {
    const x = ((r.Start - start) * width) / span,
      length = Math.max(2, (((r.End || s.At) - r.Start) * width) / span),
      target = Math.max(44, length),
      left = Math.max(0, Math.min(width - target, x - (target - length) / 2));
    return {
      left,
      right: left + target,
      target,
      offset: Math.min(x - left, target - length),
      length,
    };
  };

  const run = (r: Run) => {
    const rect = hit(r);
    const host = s.Hosts?.[r.Machine]?.Runs?.[r.ID],
      name = `${r.Task} · ${machines ? s.Tasks?.[r.Task]?.Title : r.Machine} · ${label(r.Role)} · ${label(r.Status)}`;
    return (
      <button
        type="button"
        title={name}
        aria-label={name}
        className="runTarget"
        key={r.ID}
        onClick={() => open(r.Task)}
        style={{ left: rect.left, width: rect.target }}
      >
        <span
          className={
            "bar " +
            tone(r.Status) +
            (r.Rework ? " retry" : "") +
            (r.Limit ? " limit" : "")
          }
          style={{ left: rect.offset, width: rect.length }}
        >
          <span className="short">
            {machines
              ? r.Task
              : r.Limit
                ? "Ⅱ"
                : ((
                    {
                      "cloud-worker": "W",
                      "cloud-hub": "H",
                      "cloud-brain": "B",
                      laptop: "L",
                    } as Record<string, string>
                  )[r.Machine] ?? r.Machine.slice(0, 1))}
          </span>
          <span className="medium">
            {machines ? r.Task : r.Limit ? "Лимит" : r.Machine}
          </span>
          <span className="long">
            {r.Limit ? "Лимит" : r.Rework ? "↻ " : ""}{" "}
            {machines ? r.Task : r.Machine} · {label(r.Role)}{" "}
            {host && `${Math.round(host.CPU)}% · ${host.MiB} МиБ`}
          </span>
        </span>
      </button>
    );
  };

  return (
    <>
      {machines && (
        <FleetSummary
          hosts={hosts}
          hostMap={s.Hosts ?? {}}
          activeRunsByHost={activeRunsByHost}
          quota={s.Quota}
          probes={s.Probes}
          authWarnings={s.auth_warnings}
          memGuards={s.mem_guards}
          slots={s.Slots}
          freeMiB={s.Free}
          clock={clock}
        />
      )}
      <section>
        <div className="line">
          <h2>{machines ? "По узлам" : "По задачам"}</h2>
          <select
            aria-label="Машина"
            value={machine}
            onChange={(e) => choose(e.target.value)}
          >
            <option value="">Все машины</option>
            {hosts.map((h) => (
              <option key={h}>{h}</option>
            ))}
          </select>
        </div>
        <div className="track">
          <small>{machines ? "Узел" : "Задача"}</small>
          <div className="axis" ref={axis}>
            {[0, 1, 2, 3, 4].map((i) => (
              <code key={i}>{clock(start + (span * i) / 4)}</code>
            ))}
          </div>
        </div>
        {!machines && (
          <div className="hostKey">
            {hosts
              .filter((id) => runs.some((r) => r.Machine === id))
              .map((id) => (
                <small key={id}>
                  <b>
                    {{
                      "cloud-worker": "W",
                      "cloud-hub": "H",
                      "cloud-brain": "B",
                      laptop: "L",
                    }[id] ?? id[0]}
                  </b>{" "}
                  {id}
                </small>
              ))}
          </div>
        )}
        {groups.length ? (
          groups.map(({ id, rows }) => {
            const h = s.Hosts?.[id],
              t = s.Tasks?.[id];
            return (
              <div className="track" key={id}>
                {machines ? (
                  <div>
                    <b className="flex items-center gap-2">
                      <i
                        className={
                          "led " + (h && h.Online !== false ? "green" : "muted")
                        }
                      />
                      {id}
                    </b>
                    {h ? (
                      <>
                        <small>{label(h.Role)}</small>
                        <small>ЦП · {Math.round(h.CPU)}%</small>
                        <small>
                          Своб. {h.Free}
                          {h.Total ? `/${h.Total}` : ""} МиБ
                        </small>
                        <small>Диск · {Math.round(h.Disk)}%</small>
                      </>
                    ) : (
                      <small>Нет замера</small>
                    )}
                  </div>
                ) : (
                  <button
                    type="button"
                    className="taskName"
                    onClick={() => open(id)}
                  >
                    <code>{id}</code>
                    {t?.Title}
                  </button>
                )}
                <div className="tracks">
                  {lanes(rows, s.At, hit).map((l) => (
                    <div key={l[0].ID} className="lane">
                      {l.map(run)}
                    </div>
                  ))}
                  {machines && (
                    <small>
                      {h
                        ? `Прочие процессы · ${Math.round(h.Other)}%${typeof h.Load === "number" ? ` · LA ${h.Load.toFixed(2)}` : ""}`
                        : "Нет замера"}
                    </small>
                  )}
                </div>
              </div>
            );
          })
        ) : (
          <Empty />
        )}
        <div className="line wrap">
          {["running", "done", "fail", "rework", "rate_limited"].map((v) => (
            <Status key={v} status={v} />
          ))}
        </div>
      </section>
    </>
  );
}

export function SpecReviewActions() {
  const { s, project } = useUI();
  const [success, setSuccess] = useState("");
  const actions = actionableSpecReviews(s).filter(
    ({ review }) => !project || review.Project === project,
  );
  useEffect(() => {
    if (!success) return;
    const timer = setTimeout(() => setSuccess(""), 6000);
    return () => clearTimeout(timer);
  }, [success]);
  if (!actions.length && !success) return null;
  return (
    <section
      className="specActions pad stack"
      aria-label="Решения по спецификациям"
    >
      {actions.length > 0 && (
        <h2 className="amber">Нужен владелец · Проверка спецификаций</h2>
      )}
      {success && (
        <p className="green" role="status">
          {success}
        </p>
      )}
      {actions.map(
        ({ review, maxRounds, needsRoundCapReset, pendingDecisions }) => (
          <div className="specCase" key={review.ID}>
            <div className="badgeRow">
              <strong>{review.Project}</strong>
              <code>{review.CaseID}</code>
              <code>
                {review.ID} · Round {review.Round}/{maxRounds}
              </code>
            </div>
            <small>{review.SpecPath}</small>
            {needsRoundCapReset && (
              <SpecDecision review={review} onSuccess={setSuccess} />
            )}
            {pendingDecisions.map((finding) => (
              <SpecDecision
                key={finding.ID}
                review={review}
                finding={finding}
                onSuccess={setSuccess}
              />
            ))}
          </div>
        ),
      )}
    </section>
  );
}

function SpecDecision({
  review,
  finding,
  onSuccess,
}: {
  review: SpecReview;
  finding?: SpecFinding;
  onSuccess: (message: string) => void;
}) {
  const { s, write, at } = useUI();
  const [comment, setComment] = useState("");
  const [choice, setChoice] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const ref = finding?.ID ?? "ROUND_CAP";
  const submit = async (outcome: FindingOutcome) => {
    if (busy || (outcome === "selected_option" && !choice.trim())) return;
    setBusy(true);
    setError(false);
    onSuccess("");
    try {
      await write(
        "decide",
        specDecisionPayload(review, ref, outcome, comment, choice),
        { stayOpen: true },
      );
      onSuccess(`${review.ID} · ${ref}: решение записано в Книгу.`);
    } catch {
      setError(true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="specDecision" aria-busy={busy}>
      {finding ? (
        <div>
          <b>
            {finding.ID} · {finding.Category}
          </b>
          <p>
            {finding.EvidenceRef?.slice(0, 320)}
            {(finding.EvidenceRef?.length ?? 0) > 320 && "…"}
          </p>
        </div>
      ) : (
        <p>
          Лимит исчерпан. Сброс разрешает новый кейс с первого раунда. По
          замечаниям нужны отдельные решения.
        </p>
      )}
      {s.Writable && !at ? (
        <div className="decisionBtns">
          <input
            aria-label={`Комментарий · ${ref}`}
            placeholder="Комментарий (необязательно)"
            maxLength={240}
            value={comment}
            disabled={busy}
            onChange={(e) => setComment(e.target.value)}
          />
          {finding && (
            <input
              aria-label={`Вариант · ${ref}`}
              placeholder="Ваш вариант"
              maxLength={240}
              value={choice}
              disabled={busy}
              onChange={(e) => setChoice(e.target.value)}
            />
          )}
          <button
            type="button"
            className="key accentKey"
            disabled={busy}
            onClick={() => submit("approved")}
          >
            {finding ? "Одобрить" : "Снять лимит раундов (ROUND_CAP)"}
          </button>
          {finding && (
            <>
              <button
                type="button"
                className="key"
                disabled={busy || !choice.trim()}
                onClick={() => submit("selected_option")}
              >
                Выбрать вариант
              </button>
              {review.Round < (s.MaxSpecReviewRounds ?? 5) && (
                <button
                  type="button"
                  className="key red"
                  disabled={busy}
                  onClick={() => submit("rejected")}
                >
                  Отклонить
                </button>
              )}
            </>
          )}
        </div>
      ) : (
        <small>Только просмотр</small>
      )}
      {busy && <small role="status">Записываем решение…</small>}
      {error && (
        <p role="alert" className="red">
          Решение не записано. Обновите Книгу, проверьте доступ и уберите из
          текста личные данные и ключи.
        </p>
      )}
    </div>
  );
}

const lenses = {
  Tasks: "Задачи",
  Requests: "Просьбы",
  Words: "Слова",
  Questions: "Вопросы",
  Decisions: "Решения",
} as const;

function Ledger({ filter }: { filter: (p: string) => void }) {
  const { s, project, open, name } = useUI(),
    [lens, setLens] = useState<keyof typeof lenses>("Tasks"),
    [view, setView] = useState("Список"),
    [show, setShow] = useState("Все"),
    [query, search] = useState(""),
    [state, setState] = useState("");
  const entities = list<Row | Decision>(s[lens]).map((r) => ({
    ...r,
    SHA: r.SHA ?? "",
    Project:
      r.Project ||
      s.Tasks?.[r.Task ?? ""]?.Project ||
      s.Requests?.[r.Request ?? ""]?.Project ||
      "",
    Status: r.Status || lenses[lens],
  }));
  const rows = entities.filter(
    (r) =>
      (!project || r.Project === project) &&
      (!state || r.Status === state) &&
      (show === "Все" ||
        !["done", "stopped", "answered", "cancelled", "auto_accepted"].includes(
          r.Status,
        )) &&
      `${r.ID} ${title(r)}`.toLowerCase().includes(query.toLowerCase()),
  );
  const row = (r: Row) => (
    <button
      type="button"
      className="row"
      key={r.ID}
      onClick={() => open(r.ID)}
    >
      <code>{r.ID}</code>
      <span>
        <b>{title(r)}</b>
        <small>
          {name(r.Project)}
          {r.Profile ? ` · ${r.Profile}` : ""}
        </small>
      </span>
      <Status status={r.Status} />
      <ChevronRight />
    </button>
  );
  return (
    <div className="ledger">
      <aside>
        <select
          className="lensPick"
          aria-label="Сущность"
          value={lens}
          onChange={(e) => {
            setLens(e.target.value as keyof typeof lenses);
            setState("");
          }}
        >
          {(Object.keys(lenses) as (keyof typeof lenses)[]).map((k) => (
            <option key={k} value={k}>
              {lenses[k]} · {list<Row | Decision>(s[k]).length}
            </option>
          ))}
        </select>
        <div className="lenses">
          {(Object.keys(lenses) as (keyof typeof lenses)[]).map((k) => (
            <button
              type="button"
              aria-pressed={lens === k}
              key={k}
              onClick={() => {
                setLens(k);
                setState("");
              }}
            >
              {lenses[k]} <code>{list<Row | Decision>(s[k]).length}</code>
            </button>
          ))}
        </div>
        <div className="wide">
          <h3>Проекты по важности</h3>
          {[
            "",
            ...list(s.Projects)
              .sort((a, b) => a.Rank - b.Rank)
              .map((p) => p.ID),
          ].map((p) => (
            <button
              type="button"
              aria-pressed={p === project}
              key={p}
              onClick={() => filter(p)}
            >
              {name(p) || "Все проекты"}{" "}
              <code>
                {entities.filter((r) => !p || r.Project === p).length}
              </code>
            </button>
          ))}
        </div>
      </aside>
      <section>
        <div className="line wrap">
          <Switch
            options={["Список", "Доска", "Путь"]}
            value={view}
            change={setView}
          />
          {!mini && (
            <button
              type="button"
              aria-label="Новая просьба"
              className="key"
              onClick={() => open("new", { jumpToNew: false })}
            >
              <Plus />
              <span className="wide">Новая просьба</span>
            </button>
          )}
        </div>
        <div className="line wrap">
          <Switch options={["Все", "Активные"]} value={show} change={setShow} />
          <label className="search">
            <Search />
            <input
              type="search"
              aria-label="Поиск"
              placeholder="Поиск"
              value={query}
              onChange={(e) => search(e.target.value)}
            />
          </label>
          <select
            aria-label="Статус"
            value={state}
            onChange={(e) => setState(e.target.value)}
          >
            <option value="">Все статусы</option>
            {[...new Set(entities.map((r) => r.Status))].map((v) => (
              <option value={v} key={v}>
                {label(v)}
              </option>
            ))}
          </select>
        </div>
        {!rows.length ? (
          <Empty />
        ) : view === "Список" ? (
          rows.map(row)
        ) : view === "Доска" ? (
          <div className="board">
            {Object.entries(Object.groupBy(rows, (r) => r.Status)).map(
              ([st, rs]) => (
                <div key={st}>
                  <h3 className={tone(st)}>
                    {label(st)} · {rs?.length}
                  </h3>
                  {rs?.map((r) => (
                    <button
                      type="button"
                      key={r.ID}
                      className="entry"
                      onClick={() => open(r.ID)}
                    >
                      <code>
                        {r.ID}
                        {s.Tasks?.[r.ID] && ` · P${s.Tasks[r.ID].Priority}`}
                      </code>
                      <b>{title(r)}</b>
                      <small>{name(r.Project)}</small>
                    </button>
                  ))}
                </div>
              ),
            )}
          </div>
        ) : (
          <div className="path">
            {rows
              .sort(
                (a, b) => (a.Created || a.At || 0) - (b.Created || b.At || 0),
              )
              .map((r) => (
                <div key={r.ID}>
                  <small>
                    {[
                      r.Request,
                      r.Task,
                      r.Question,
                      ...(s.Tasks?.[r.ID]?.Deps ?? []),
                    ]
                      .filter(Boolean)
                      .join(" → ")}{" "}
                    → {r.ID}
                  </small>
                  {row(r)}
                </div>
              ))}
          </div>
        )}
      </section>
    </div>
  );
}

function Tests({ runs }: { runs: Run[] }) {
  const { s } = useUI(),
    files = list(s.Checks)
      .filter((f) => runs.some((r) => r.ID === f.Run))
      .sort((a, b) => b.MiB - a.MiB);
  return (
    <>
      <h3>Проверки по файлам</h3>
      {files.length ? (
        <table>
          <thead>
            <tr>
              <th>Файл · итог</th>
              <th>Время</th>
              <th>ЦП, мс</th>
              <th>МиБ</th>
            </tr>
          </thead>
          <tbody>
            {files.map((f) => (
              <tr key={f.ID}>
                <td>
                  {f.Path}
                  <small>
                    {f.Passed} ✓ · {f.Failed} × · {f.Skipped} — · код {f.Exit}
                  </small>
                  <span className="red">{f.Failure}</span>
                </td>
                <td>{dur(f.Duration)}</td>
                <td>{f.CPU}</td>
                <td>{f.MiB}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <Empty />
      )}
    </>
  );
}

function Detail({ id }: { id: string }) {
  const { s, clock, name, write, open, newJump, project } = useUI(),
    r = [
      ...list<Row>(s.Tasks),
      ...list(s.Requests),
      ...list(s.Words),
      ...list(s.Questions),
      ...list(s.Decisions),
    ].find((v) => v.ID === id),
    t = s.Tasks?.[id],
    parentReq = t?.Request ? s.Requests?.[t.Request] : undefined,
    reqWord = parentReq
      ? list(s.Words).find((w) => w.Request === parentReq.ID && !w.Task)
      : undefined,
    runs = list(s.Runs)
      .filter((a) => a.Task === id)
      .sort((a, b) => b.Start - a.Start),
    proof = t
      ? list(s.Proofs)
          .filter((p) => p.Task === t.ID)
          .sort((a, b) => (b.At ?? 0) - (a.At ?? 0))[0]
      : undefined,
    taskOpenQ = t
      ? list(s.Questions).find((q) => q.Task === t.ID && q.Status === "open")
      : undefined,
    stages = t
      ? taskStages(t, list(s.Runs), list(s.Checks), list(s.Proofs), s.At)
      : [],
    [error, setError] = useState(false),
    [quickReason, setQuickReason] = useState(""),
    [submittingQ, setSubmittingQ] = useState(false),
    orderedProjects = list(s.Projects).sort((a, b) => a.Rank - b.Rank),
    defaultProj =
      orderedProjects.find((p) => p.ID === project) ?? orderedProjects[0],
    [formProj, setFormProj] = useState(defaultProj?.ID ?? ""),
    [formProfile, setFormProfile] = useState(
      defaultProj?.DefaultProfile || "feature",
    ),
    fresh = id === "new",
    q = s.Questions?.[id];

  if (!r && !fresh) return <Empty />;

  const handleQuickAnswer = async (
    question: Row,
    choice: number,
    optText: string,
  ) => {
    setSubmittingQ(true);
    setError(false);
    try {
      await write(
        "answer",
        {
          ID: question.ID,
          SHA: question.SHA,
          Choice: choice,
          Reason: quickReason.trim() || optText,
        },
        { stayOpen: true },
      );
      setQuickReason("");
    } catch {
      setError(true);
    } finally {
      setSubmittingQ(false);
    }
  };

  return (
    <div className="pad stack">
      {r && (
        <div className="inspectorHead">
          <h2>{title(r)}</h2>
          <div className="badgeRow">
            {r.Status && <Status status={r.Status} />}
            {(t?.Profile || r.Profile || parentReq?.Profile) && (
              <span className="profileTag">
                {t?.Profile || r.Profile || parentReq?.Profile}
              </span>
            )}
            {t && <code className="shaChip">P{t.Priority}</code>}
            {r.SHA && (
              <code className="shaChip">
                <GitCommitHorizontal /> {r.SHA.slice(0, 7)}
              </code>
            )}
            {t?.Branch && (
              <code className="shaChip">
                <GitBranch /> {t.Branch}
              </code>
            )}
          </div>
          {!t && (
            <p>
              {[r.Outcome || name(r.Project ?? ""), r.Kind && label(r.Kind)]
                .filter(Boolean)
                .join(" · ")}
            </p>
          )}
        </div>
      )}

      {t && taskOpenQ && (
        <div className="decisionCard">
          <div className="flex items-center gap-2 amber">
            <AlertTriangle />
            <b>
              Нужен владелец · {taskOpenQ.ID}
              {taskOpenQ.Kind ? ` · ${label(taskOpenQ.Kind)}` : ""}
            </b>
          </div>
          <p>{taskOpenQ.Text}</p>
          {s.Writable ? (
            <div className="stack">
              <input
                type="text"
                aria-label="Комментарий к решению"
                placeholder="Комментарий (необязательно)"
                value={quickReason}
                onChange={(e) => setQuickReason(e.target.value)}
              />
              <div className="decisionBtns">
                {taskOpenQ.Options?.map((opt, idx) => (
                  <button
                    key={idx}
                    type="button"
                    disabled={submittingQ}
                    className={opt.Recommended ? "key accentKey" : "key"}
                    onClick={() => void handleQuickAnswer(taskOpenQ, idx, opt.Text)}
                  >
                    {opt.Text}
                    {opt.Recommended ? " ★" : ""}
                  </button>
                ))}
              </div>
              {error && (
                <p role="alert" className="red">
                  Решение отклонено. Проверьте SHA или состояние задачи.
                </p>
              )}
            </div>
          ) : (
            <small>Войдите ключом владельца для принятия решения в 1 клик.</small>
          )}
        </div>
      )}

      {t && (
        <>
          <div className="contextCard">
            <div className="flex justify-between">
              <small>{name(t.Project)}</small>
              <small>
                Возвраты · <code>{t.Rework}</code>
                {t.Max ? `/${t.Max}` : ""}
              </small>
            </div>
            {parentReq && (
              <>
                <p className="reqText">
                  <b>{parentReq.ID}:</b> {reqWord?.Text || parentReq.Title}
                </p>
                {parentReq.Outcome && (
                  <small className="reqOutcome">Критерий: {parentReq.Outcome}</small>
                )}
              </>
            )}
            {t.Feedback && <p className="red">Замечание: {t.Feedback}</p>}
          </div>

          <div className="stageSummary">
            {stages.map((st) => (
              <div className={"stageBox " + tone(st.status)} key={st.key}>
                <span className="flex items-center gap-1">
                  <i className={"led " + tone(st.status)} />
                  <b>{st.name}</b>
                </span>
                <small>{st.meta}</small>
              </div>
            ))}
          </div>

          <div className="proofCard">
            <div className="flex justify-between">
              <span className="flex items-center gap-2">
                <ShieldCheck
                  className={
                    t.Verified || (proof && !proof.Failed) ? "green" : "muted"
                  }
                />
                <b>
                  {proof
                    ? `Book Proof ${proof.ID}`
                    : "Доказательство в книге"}
                </b>
              </span>
              <b
                className={
                  t.Verified || (proof && !proof.Failed)
                    ? "green"
                    : proof?.Failed
                      ? "red"
                      : ""
                }
              >
                {t.Verified
                  ? label(t.Release)
                  : proof && !proof.Failed
                    ? "Принято в книге"
                    : label(t.Release)}
              </b>
            </div>
            {proof && (
              <div className="proofPills">
                {proof.SHA && <code>SHA {proof.SHA.slice(0, 7)}</code>}
                {proof.Files ? <code>L1 · {proof.Files}</code> : null}
                {proof.L2Skipped ? (
                  <code>L2 · quick</code>
                ) : proof.L2 ? (
                  <code>L2 ✓</code>
                ) : null}
                {proof.Arbiter && <code>Arbiter ✓</code>}
                {proof.Merge && <code>Merge ✓</code>}
                {proof.Push && <code>Push ✓</code>}
                {proof.CI && <code>CI ✓</code>}
                {proof.Deploy && <code>Deploy ✓</code>}
                {proof.Smoke && <code>Smoke ✓</code>}
                {proof.Rollback && (
                  <code className="amber">Rollback {proof.Rollback.slice(0, 7)}</code>
                )}
                {proof.Failed && <code className="red">Сбой: {proof.Failed}</code>}
              </div>
            )}
          </div>

          <h3>Запуски ({runs.length})</h3>
          {runs.length ? (
            runs.map((a) => (
              <div className="fact" key={a.ID}>
                <div className="flex justify-between">
                  <b>
                    {clock(a.Start)} · {label(a.Role)} · #{a.Attempt}
                  </b>
                  <Status status={a.Status} />
                </div>
                <p>
                  {[a.Provider, a.Model, a.Family && `(${a.Family})`]
                    .filter(Boolean)
                    .join(" ")}
                  {" · "}
                  {a.Machine} · {dur((a.End || s.At) - a.Start)}
                </p>
                {s.Hosts?.[a.Machine]?.Runs?.[a.ID] && (
                  <p>
                    ЦП {s.Hosts[a.Machine]!.Runs[a.ID].CPU.toFixed(1)}% ·{" "}
                    {s.Hosts[a.Machine]!.Runs[a.ID].MiB} МиБ
                  </p>
                )}
                {(a.Verdict && a.Verdict !== "DONE") || a.Error ? (
                  <span className={tone(a.Verdict || a.Status)}>
                    {[
                      a.Verdict && a.Verdict !== "DONE" ? label(a.Verdict) : "",
                      a.Error,
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </span>
                ) : null}
              </div>
            ))
          ) : (
            <Empty />
          )}
          <Tests runs={runs} />
          <h3>Слова и решения</h3>
          {[...list(s.Words), ...list(s.Questions), ...list(s.Decisions)]
            .filter(
              (v) => v.Task === id || (!v.Task && v.Request === t.Request),
            )
            .map((v) => (
              <button
                type="button"
                key={v.ID}
                onClick={() => open(v.ID)}
              >
                {v.ID} · {title(v)} <ArrowUpRight />
              </button>
            ))}
        </>
      )}

      {(fresh || q?.Status === "open") &&
        (s.Writable ? (
          <form
            className="stack"
            onSubmit={async (e) => {
              e.preventDefault();
              setError(false);
              const values = Object.fromEntries(new FormData(e.currentTarget));
              try {
                await write(
                  fresh ? "request" : "answer",
                  fresh
                    ? {
                        Project: String(values.Project ?? ""),
                        Profile: String(values.Profile ?? "feature"),
                        Text: String(values.Text ?? ""),
                        Outcome: String(values.Outcome ?? ""),
                      }
                    : {
                        ID: id,
                        SHA: q?.SHA,
                        Choice: Number(values.Choice),
                        Reason: values.Reason,
                      },
                  { jumpToNew: fresh && newJump },
                );
              } catch {
                setError(true);
              }
            }}
          >
            {fresh ? (
              <>
                <label>
                  Проект
                  <select
                    name="Project"
                    value={formProj}
                    onChange={(e) => {
                      const next = e.target.value;
                      setFormProj(next);
                      const p = s.Projects?.[next];
                      if (p?.DefaultProfile) setFormProfile(p.DefaultProfile);
                    }}
                  >
                    {orderedProjects.map((p) => (
                      <option key={p.ID} value={p.ID}>
                        №{p.Rank} {p.Name}
                        {p.DefaultProfile ? ` (${p.DefaultProfile})` : ""}
                      </option>
                    ))}
                  </select>
                </label>
                <label>
                  Профиль
                  <select
                    name="Profile"
                    value={formProfile}
                    onChange={(e) => setFormProfile(e.target.value)}
                  >
                    {profiles.map((pr) => (
                      <option key={pr.id} value={pr.id}>
                        {pr.label} — {pr.hint}
                      </option>
                    ))}
                  </select>
                </label>
                <label>
                  Просьба
                  <textarea
                    required
                    rows={4}
                    name="Text"
                    placeholder="Опишите задачу, контекст и ограничения"
                  />
                </label>
                <label>
                  Результат
                  <input
                    required
                    name="Outcome"
                    placeholder="Как проверяем готовность (критерий приёмки)"
                  />
                </label>
              </>
            ) : (
              <>
                <label>
                  Выбор
                  <select name="Choice">
                    {q?.Options?.map((o, i) => (
                      <option key={i} value={i}>
                        {o.Text}
                        {o.Recommended ? " · рекомендуется" : ""}
                      </option>
                    ))}
                  </select>
                </label>
                <label>
                  Обоснование
                  <textarea name="Reason" required />
                </label>
              </>
            )}
            <button className="key">Записать в книгу</button>
            {error && <p role="alert">Запись отклонена. Проверьте данные.</p>}
          </form>
        ) : (
          <p>
            Только просмотр. Для записи нужен доступ владельца и текущий момент.
          </p>
        ))}
    </div>
  );
}

function Diagnostics({
  from,
  setFrom,
}: {
  from: number | "7d";
  setFrom: (n: number | "7d") => void;
}) {
  const { s, clock } = useUI(),
    d = s.Diagnostics,
    week = from === "7d",
    custom = typeof from === "number" && from > 0 && from < s.At,
    start = week ? s.At - 604800000 : custom ? from : s.At - 86400000;
  return (
    <div className="pad stack">
      <div className="flex gap-2">
        <Switch
          options={["24 часа", "7 дней"]}
          value={week ? "7 дней" : custom ? "" : "24 часа"}
          change={(v) => setFrom(v === "24 часа" ? 0 : "7d")}
        />
      </div>
      <label>
        Начало периода · местное время
        <input
          type="datetime-local"
          value={new Date(start - new Date(start).getTimezoneOffset() * 60000)
            .toISOString()
            .slice(0, 16)}
          onChange={(e) => {
            const t = new Date(e.target.value).getTime();
            if (t < s.At) setFrom(t);
          }}
        />
      </label>
      <h3>Время без двойного учёта</h3>
      {Object.entries({
        Work: "Работа",
        Check: "Проверка",
        Both: "Работа и проверка одновременно",
        Rework: "Переделка",
        Wait: "Ожидание",
      }).map(([k, v]) => (
        <div key={k}>
          <div className="flex justify-between">
            <span>{v}</span>
            <code>{dur(d[k])}</code>
          </div>
          <meter
            className={k}
            value={d[k]}
            max={Math.max(1, d.Work + d.Check + d.Both + d.Rework + d.Wait)}
          />
        </div>
      ))}
      {Object.entries({
        Limits: "Лимиты за сутки",
        Stops: "Остановки за 24 ч",
        Misses: "Пропуски по расписанию",
        Repeats: "Повторные тревоги",
        Deviations: "Отклонения от очереди",
      }).map(([k, v]) => (
        <div key={k} className="flex justify-between">
          {week || custom ? v.split(" за ")[0] : v}
          <code>{d[k]}</code>
        </div>
      ))}
      <div className="flex justify-between">
        Сигнал диспетчера{" "}
        <code>{d.Heartbeat ? clock(d.Heartbeat) : "Нет сигнала"}</code>
      </div>
      <Tests
        runs={list(s.Runs).filter(
          (r) => (r.End || s.At) > start && r.Start <= s.At,
        )}
      />
    </div>
  );
}
