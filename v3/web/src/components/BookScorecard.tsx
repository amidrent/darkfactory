import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { BarChart3, BookOpen, Check, Cpu, Minus, Search } from "lucide-react";
import { readScorecard, type Connection } from "../api";
import {
  formatScorecardCost,
  formatScorecardRate,
  formatScorecardTokens,
  list,
  parseScorecardWindow,
  SCORECARD_WINDOWS,
  scorecardWindowLabel,
  type ScorecardReport,
  type ScorecardWindow,
  type State,
} from "../model";
import { Stamp, usePage } from "./Shared";

const roles = ["worker", "critic", "spec_critic", "arbiter"] as const;

export function Scorecard({
  report,
  window,
  change,
  error,
  scoped,
}: {
  report?: ScorecardReport;
  window: ScorecardWindow;
  change: (value: ScorecardWindow) => void;
  error: boolean;
  scoped: boolean;
}) {
  const summary = report?.summary;
  return (
    <div className="widgets top-row">
      <section className="card stack summary">
        <h2>
          <BarChart3 aria-hidden />
          Сводка
        </h2>
        {scoped && (
          <p className="muted">Метрики и модели по всем проектам. Фильтр действует на квитанции.</p>
        )}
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
        {error && (
          <p role="alert" className="red">
            Сводка недоступна. Обновите данные.
          </p>
        )}
        {summary ? (
          <dl className="metrics">
            <div>
              <dt>Принято в книге</dt>
              <dd>{summary.accepted_in_book}</dd>
            </div>
            <div>
              <dt>Запуски</dt>
              <dd>{summary.total_runs}</dd>
            </div>
            <div>
              <dt>С первого раза</dt>
              <dd>{formatScorecardRate(summary.first_pass_rate)}</dd>
            </div>
            <div>
              <dt>С доработкой</dt>
              <dd>{formatScorecardRate(summary.rework_rate)}</dd>
            </div>
          </dl>
        ) : (
          !error && <p role="status">Загружаем сводку…</p>
        )}
      </section>
      <section className="card stack models">
        <h2>
          <Cpu aria-hidden />
          Запуски по моделям
        </h2>
        {!!report?.models?.length && (
          <table>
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
        {report && !report.models?.length && (
          <p className="muted">За выбранный период запусков моделей нет</p>
        )}
        {summary && (
          <details>
            <summary>Токены и стоимость</summary>
            <p>
              Токены:{" "}
              <code>
                {
                  formatScorecardTokens(
                    summary.tokens_in,
                    summary.tokens_out,
                    summary.known_token_runs,
                    summary.total_runs,
                  ).text
                }
              </code>
            </p>
            <p>
              Стоимость:{" "}
              <code>
                {
                  formatScorecardCost(summary.cost_micro, summary.known_cost_runs, summary.total_runs)
                    .text
                }
              </code>
            </p>
          </details>
        )}
      </section>
    </div>
  );
}

export function proofRows(state: State, project: string, query: string) {
  const term = query.trim().toLowerCase();
  return list(state.Proofs)
    .flatMap((proof) => {
      const task = state.Tasks?.[proof.Task];
      if (project && task?.Project !== project) return [];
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

function Gate({ name, recorded }: { name: string; recorded?: string }) {
  return (
    <span className={recorded ? "green" : "muted"}>
      {recorded ? <Check aria-hidden /> : <Minus aria-hidden />}
      {name}
      <span className="sr-only">{recorded ? " пройдено" : " нет отметки"}</span>
    </span>
  );
}

export function Ledger({ state, project }: { state: State; project: string }) {
  const [query, search] = useState("");
  const items = proofRows(state, project, query);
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
              </div>
              <code>{models.join(", ")}</code>
            </div>
            <div>
              <div className="gates">
                <Gate name="L1" recorded={p.L1} />
                <Gate
                  name={p.L2Skipped ? "L2 пропущен" : "L2"}
                  recorded={p.L2Skipped ? undefined : p.L2}
                />
                <Gate name="Hygiene" recorded={p.Hygiene} />
              </div>
              {p.Failed && <p className="red">Сбой выпуска: {p.Failed}</p>}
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
    queryKey: ["scorecard", connection.mode, period, at],
    enabled: navigator.onLine,
    queryFn: ({ signal }) => readScorecard(connection, at, period, signal),
  });
  function change(value: ScorecardWindow) {
    setPeriod(value);
    const url = new URL(location.href);
    url.searchParams.set("window", value);
    history.replaceState(null, "", url);
  }
  return (
    <div className="stack">
      <Scorecard
        report={report.data}
        window={period}
        change={change}
        error={report.isError}
        scoped={!!project}
      />
      <Ledger key={project} state={state} project={project} />
    </div>
  );
}
