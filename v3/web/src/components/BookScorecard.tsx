import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { BarChart3, BookOpen, Check, Cpu, Minus, Search, TriangleAlert } from "lucide-react";
import { readScorecard, type Connection, type ScorecardReport } from "../api";
import {
  formatScorecardRate,
  list,
  parseScorecardWindow,
  SCORECARD_WINDOWS,
  scorecardWindowLabel,
  type ScorecardWindowSummary,
  type ScorecardWindow,
  type State,
} from "../model";
import { Bar, Latency, Quotas, Trend, Usage, utc } from "./Charts";
import { Stamp, usePage } from "./Shared";

const roles = ["worker", "critic", "spec_critic", "arbiter"] as const;

function outcomes(s: ScorecardWindowSummary) {
  // Stopped can overlap rework. It is NOT a fourth segment of the denominator.
  const remaining = s.attributed_terminal - s.done_first_pass - s.reworked;
  return [
    { title: "С первого раза", count: s.done_first_pass, rate: s.first_pass_rate },
    { title: "С доработкой", count: s.reworked, rate: s.rework_rate },
    {
      title: "Остальные",
      count: remaining,
      rate: s.attributed_terminal ? remaining / s.attributed_terminal : null,
    },
  ];
}

function Comparison({ connection, report }: { connection: Connection; report: ScorecardReport }) {
  const [metric, choose] = useState(0);
  // One explicitly requested historical cut. summary_7d and summary_24h both
  // end at at_ms and must not masquerade as consecutive observations.
  const [at] = useState(() => previousCut(report));
  const previous = useQuery({
    queryKey: ["scorecard", connection.mode, report.project ?? "", report.window, at],
    queryFn: ({ signal }) => readScorecard(connection, at, report.window, signal, report.project),
    staleTime: "static",
  });
  if (previous.isError)
    return (
      <p role="alert" className="red">
        Не удалось получить прошлый срез. Повторите сравнение.
      </p>
    );
  if (!previous.data) return <p role="status">Загружаем прошлый срез…</p>;
  const rows = outcomes(report.summary);
  const points = [previous.data, report].map((r) => {
    const { rate, count } = outcomes(r.summary)[metric];
    return { at: r.at_ms, value: rate, note: `Задачи: ${count}/${r.summary.attributed_terminal}` };
  });
  return (
    <>
      <div className="actions" role="group" aria-label="Показатель качества">
        {rows.map((row, i) => (
          <button key={row.title} aria-pressed={metric === i} onClick={() => choose(i)}>
            {row.title}
          </button>
        ))}
      </div>
      <Trend label={rows[metric].title} points={points} format={formatScorecardRate} ceiling={1} />
    </>
  );
}

function previousCut(r: ScorecardReport) {
  return r.window === "all" ? r.at_ms - 7 * 86_400_000 : r.from_ms - 1;
}

function Quality({ report, connection }: { report: ScorecardReport; connection?: Connection }) {
  const [compare, toggle] = useState(false);
  const s = report.summary;
  return (
    <section className="card stack quality">
      <div className="spread">
        <h2>Качество кода</h2>
        <span className="context">
          Запусков: <span className="num">{s.total_runs}</span>
        </span>
      </div>
      <dl className="shipments">
        <div>
          <dt>Принято в книге</dt>
          <dd className="num">{s.accepted_in_book}</dd>
        </div>
        <div>
          <dt>Подтверждено выпусков</dt>
          <dd className="num">{s.published}</dd>
        </div>
      </dl>
      <p className="muted">
        Квитанция не означает выкладку. Промежуточных результатов:{" "}
        <span className="num">{s.intermediate_workers_done}</span>.
      </p>
      <table className="chart-table metrics">
        <caption>
          Завершённые задачи с автором: <span className="num">{s.attributed_terminal}</span>
        </caption>
        <thead>
          <tr>
            <th scope="col">Исход</th>
            <th scope="col">Задачи</th>
            <th scope="col">Доля</th>
          </tr>
        </thead>
        <tbody>
          {outcomes(s).map(({ title, count, rate }) => (
            <tr key={title}>
              <th scope="row">{title}</th>
              <td>{count}</td>
              <td>
                {formatScorecardRate(rate)}
                <Bar value={rate} total={1} />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="muted">
        Без автора: <span className="num">{s.unattributed}</span> (не входят в доли). Остановлено:{" "}
        <span className="num">{s.stopped}</span>. Эти задачи могут входить в число доработанных.
      </p>
      {connection && previousCut(report) > 0 && (
        <>
          <button aria-expanded={compare} onClick={() => toggle(!compare)}>
            {compare
              ? "Скрыть сравнение"
              : report.window === "all"
                ? "Сравнить с итогом неделю назад"
                : "Сравнить с предыдущим периодом"}
          </button>
          {compare && <Comparison connection={connection} report={report} />}
        </>
      )}
    </section>
  );
}

function Models({ report }: { report: ScorecardReport }) {
  return (
    <section className="card stack models">
      <h2>
        <Cpu aria-hidden />
        Запуски кода по моделям
      </h2>
      {!!report.models?.length && (
        <table>
          <caption className="sr-only">Запуски кода по модели, семейству и роли</caption>
          <thead>
            <tr>
              <th scope="col">Модель</th>
              {roles.map((role) => (
                <th key={role} scope="col">
                  {role}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {report.models.map((row) => (
              <tr key={JSON.stringify([row.provider, row.family, row.model])}>
                <th scope="row">
                  <code>{row.model || row.provider}</code>
                  <span className="context">
                    {row.provider} {row.family}
                  </span>
                </th>
                {roles.map((role) => (
                  <td key={role} data-role={role}>
                    <span>{role}</span>
                    {row[role].total_runs}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {!report.models?.length && <p className="muted">За выбранный период запусков моделей нет</p>}
    </section>
  );
}

export function Scorecard({
  report,
  window,
  change,
  error,
  state,
  connection,
}: {
  report?: ScorecardReport;
  window: ScorecardWindow;
  change: (value: ScorecardWindow) => void;
  error: boolean;
  state?: State;
  connection?: Connection;
}) {
  return (
    <>
      <div className="spread summary">
        <div>
          <h2>
            <BarChart3 aria-hidden />
            Сводка
          </h2>
          {report && (
            <p className="context">
              <code>{report.project || "Все проекты"}</code>
              <code>
                {window === "all" ? "С начала" : utc(report.from_ms)} — {utc(report.at_ms)}
              </code>
            </p>
          )}
        </div>
        <div className="segments" role="group" aria-label="Период сводки">
          {SCORECARD_WINDOWS.map((w) => (
            <button
              key={w}
              aria-pressed={w === window}
              title={scorecardWindowLabel(w)}
              onClick={() => change(w)}
            >
              {w}
            </button>
          ))}
        </div>
      </div>
      {error && (
        <p role="alert" className="red">
          Сводка недоступна. Проверьте проект и обновите данные.
        </p>
      )}
      {!report && !error && <p role="status">Загружаем сводку…</p>}
      {report && (
        <>
          <div
            className="widgets bottom-row score-charts"
            key={JSON.stringify([report.project, window])}
          >
            <div className="stack">
              <Usage report={report} />
              {state && <Latency report={report} state={state} />}
            </div>
            <div className="stack">
              <Quality report={report} connection={connection} />
              <Quotas report={report} state={state} />
            </div>
          </div>
          <Models report={report} />
        </>
      )}
    </>
  );
}

type Bounds = Pick<ScorecardReport, "from_ms" | "at_ms">;

export function proofRows(state: State, project: string, query: string, bounds?: Bounds) {
  const term = query.trim().toLowerCase();
  return list(state.Proofs)
    .flatMap((proof) => {
      const task = state.Tasks?.[proof.Task];
      if (project && task?.Project !== project) return [];
      if (bounds && (!proof.At || proof.At < bounds.from_ms || proof.At > bounds.at_ms)) return [];
      const models = new Set<string>();
      for (const id of [
        proof.Worker,
        proof.L1,
        proof.L2,
        proof.L2Spec,
        proof.Arbiter,
        proof.SpecArbiter,
        proof.SimplifyFinder,
        proof.SimplifyApply,
        proof.SimplifyCheck,
      ]) {
        const run = id && state.Runs?.[id];
        if (run && run.Model) models.add(run.Model);
      }
      const search = [proof.ID, proof.SHA, proof.Task, proof.SimplifiedFrom, ...models].join(" ");
      if (!search.toLowerCase().includes(term)) return [];
      return [{ proof, task, models: [...models] }];
    })
    .sort((a, b) => (b.proof.At ?? 0) - (a.proof.At ?? 0));
}

function Gate({ name, recorded, sha }: { name: string; recorded?: string; sha?: string }) {
  if (recorded && sha !== undefined && recorded !== sha) {
    return (
      <span className="red" title={recorded}>
        <TriangleAlert aria-hidden />
        {name}: другой SHA
      </span>
    );
  }
  return (
    <span className={recorded ? "green" : "muted"} title={recorded || "Нет отметки"}>
      {recorded ? <Check aria-hidden /> : <Minus aria-hidden />}
      {name}
      <span className="sr-only">{recorded ? ` отметка: ${recorded}` : " нет отметки"}</span>
    </span>
  );
}

export function Ledger({
  state,
  project,
  bounds,
}: {
  state: State;
  project: string;
  bounds?: Bounds;
}) {
  const [query, search] = useState("");
  const items = proofRows(state, project, query, bounds);
  const { rows, pager, reset } = usePage(items, 8, "Страницы квитанций");
  return (
    <section className="card ledger">
      <div className="spread">
        <h2>
          <BookOpen aria-hidden />
          Книга квитанций <span className="num">{items.length}</span>
        </h2>
        <label className="search">
          <Search aria-hidden />
          <input
            aria-label="Поиск квитанций"
            type="search"
            name="search"
            placeholder="ID, SHA или модель…"
            autoComplete="off"
            spellCheck={false}
            value={query}
            onChange={(e) => {
              search(e.target.value);
              reset();
            }}
          />
        </label>
      </div>
      <ul>
        {rows.map(({ proof: p, task, models }) => (
          <li key={p.ID} className="record proof">
            <div>
              <div className="context">
                <code>{p.ID}</code>
                <code>{p.Task}</code>
                {task && <span>{state.Projects?.[task.Project]?.Name || task.Project}</span>}
              </div>
              <strong>{task?.Title || p.Task}</strong>
            </div>
            <div>
              <div className="context">
                <code title={p.SHA}>{p.SHA.slice(0, 9)}</code>
                {p.SimplifiedFrom && (
                  <span className="badge" title={p.SimplifiedFrom}>
                    Simplify
                  </span>
                )}
                {p.L2Skipped && <span className="badge">L2 пропущен</span>}
              </div>
              <code>{models.join(", ")}</code>
            </div>
            <div>
              <div className="gates">
                <Gate name="L1" recorded={p.L1} />
                <Gate name="5A" recorded={p.L2Skipped ? undefined : p.L2Spec} />
                <Gate name="5B" recorded={p.L2Skipped ? undefined : p.L2} />
                <Gate name="Hygiene" recorded={p.Hygiene} sha={p.SHA} />
                <Gate name="Арбитр 5A" recorded={p.L2Skipped ? undefined : p.SpecArbiter} />
                <Gate name="Арбитр 5B" recorded={p.L2Skipped ? undefined : p.Arbiter} />
                {!p.SimplifiedFrom && <Gate name="Simplify" />}
              </div>
              <div className="gates">
                <Gate name="Merge" recorded={p.Merge} sha={p.SHA} />
                <Gate name="Push" recorded={p.Push} sha={p.SHA} />
                <Gate name="CI" recorded={p.CI} sha={p.SHA} />
                <Gate name="Deploy" recorded={p.Deploy} sha={p.SHA} />
                <Gate name="Smoke" recorded={p.Smoke} sha={p.SHA} />
              </div>
              {p.Failed && <p className="red">Сбой выпуска: {p.Failed}</p>}
              {p.Rollback && (
                <p className="amber">
                  Откат: <code>{p.Rollback}</code>
                </p>
              )}
            </div>
            <Stamp at={p.At} />
          </li>
        ))}
      </ul>
      {!items.length && (
        <p className="empty">{query ? "Нет совпадений. Измените запрос." : "Квитанций нет"}</p>
      )}
      {pager}
    </section>
  );
}

export function BookScorecard({
  connection,
  state,
  project,
  at,
}: {
  connection: Connection;
  state: State;
  project: string;
  at: number;
}) {
  const [period, setPeriod] = useState(() =>
    parseScorecardWindow(new URLSearchParams(location.search).get("window")),
  );
  const report = useQuery({
    queryKey: ["scorecard", connection.mode, project, period, at],
    enabled: navigator.onLine,
    queryFn: ({ signal }) => readScorecard(connection, at, period, signal, project),
  });
  function change(value: ScorecardWindow) {
    setPeriod(value);
    const url = new URL(location.href);
    url.searchParams.set("window", value);
    history.replaceState(null, "", url);
  }
  const data = report.isError ? undefined : report.data;
  const scope = JSON.stringify([project, period, at]);
  return (
    <div className="stack book-scorecard">
      <Scorecard
        report={data}
        window={period}
        change={change}
        error={report.isError || !navigator.onLine}
        state={state}
        connection={connection}
      />
      {data && <Ledger key={scope} state={state} project={project} bounds={data} />}
    </div>
  );
}
