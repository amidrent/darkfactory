import { Activity, Boxes, ChevronRight, Gauge, ListOrdered } from "lucide-react";
import { dur, label, type State } from "../model";
import { pipeline } from "../pipeline";
import { Stamp, Status, usePage, type Scope } from "./Shared";

export function Capacity({ state, occupied }: { state: State; occupied: number }) {
  const quota = Object.entries(state.Quota ?? {});
  return (
    <section className="card stack capacity">
      <h2>
        <Gauge aria-hidden />
        Слоты и квоты
      </h2>
      <div className="meter">
        <div className="spread">
          <strong>Занято слотов</strong>
          <span className="num">
            {occupied} / {state.Slots || "—"}
          </span>
        </div>
        {state.Slots > 0 && <progress aria-label="Занято слотов" max={state.Slots} value={occupied} />}
      </div>
      <h3>Остаток квоты</h3>
      {quota.map(([model, percent]) => (
        <div className={`meter ${percent < 10 ? "low" : ""}`} key={model}>
          <div className="spread">
            <code>{model}</code>
            <span className="num">{percent}%</span>
          </div>
          <progress aria-label={model} value={percent} max={100} />
        </div>
      ))}
      {!quota.length && <p className="muted">Нет данных о квотах</p>}
    </section>
  );
}

type Data = ReturnType<typeof pipeline>;
function Runs({ state, data }: { state: State; data: Data }) {
  const { rows, pager } = usePage(data.recent, 4, "Страницы запусков");
  return (
    <section className="card runs">
      <h2>
        <Activity aria-hidden />
        Запуски <span className="num">{data.recent.length}</span>
      </h2>
      <ul>
        {rows.map((r) => {
          const task = state.Tasks?.[r.Task];
          const review = data.reviews.get(r.ID);
          const project = data.projectOf(r);
          const sha = r.SHA || task?.SHA;
          return (
            <li key={r.ID} className="record run">
              <div>
                <strong>{state.Projects?.[project]?.Name || project}</strong>
                <div className="context">
                  <code>{review?.ID || r.Task || r.ID}</code>
                  <span title={r.Role}>{label(r.Role)}</span>
                </div>
              </div>
              <div>
                <code>{r.Model || r.Provider || r.Machine}</code>
                <div className="context">
                  <code>{r.Family}</code>
                  {review?.PanelSize && (
                    <span className={review.PanelDegraded ? "amber" : ""}>
                      Панель: {review.PanelSize}/2
                    </span>
                  )}
                </div>
              </div>
              <div className="run-source">
                <code>{task?.Branch || review?.SpecPath}</code>
                {sha && (
                  <code className="muted" title={sha}>
                    {sha.slice(0, 8)}
                  </code>
                )}
              </div>
              <div className="run-result">
                <Status
                  value={r.Verdict && r.Verdict !== "DONE" && r.Status === "ok" ? r.Verdict : r.Status}
                />
                <span className="num">{dur(Math.max(0, (r.End || state.At) - r.Start))}</span>
              </div>
            </li>
          );
        })}
      </ul>
      {!rows.length && <p className="empty">Запусков нет</p>}
      {pager}
    </section>
  );
}

function Queue({ state, data }: { state: State; data: Data }) {
  const { rows, pager } = usePage(data.queue, 6, "Страницы очереди");
  return (
    <section className="card queue">
      <h2>
        <ListOrdered aria-hidden />
        Живая очередь <span className="num">{data.queue.length}</span>
      </h2>
      <ul>
        {rows.map((id) => {
          const candidate = data.candidates.get(id);
          const task = state.Tasks?.[id];
          const deps = candidate?.Needs ?? task?.Deps;
          const project = task?.Project ?? "";
          return (
            <li key={id} className="record">
              <div className="spread">
                <strong>
                  {task?.Title.replace(/^Восстановление\s+\u00b7\s+/, "Восстановление: ") || id}
                </strong>
                <Status value={task?.Status || "queued"} />
              </div>
              <div className="context">
                <code>{id}</code>
                <span>{state.Projects?.[project]?.Name || project}</span>
                <span>
                  Приоритет <span className="num">{candidate?.Priority ?? task?.Priority}</span>
                </span>
                {!!deps?.length && (
                  <span>
                    Зависит от <code>{deps.join(", ")}</code>
                  </span>
                )}
                {candidate?.Blocked && <span className="amber">{label(candidate.Blocked)}</span>}
                {(task?.Simplify || task?.Simplification) && (
                  <span title={task.SimplifyReason}>Simplify {task.Simplification}</span>
                )}
              </div>
            </li>
          );
        })}
      </ul>
      {!rows.length && <p className="empty">Очередь пуста</p>}
      {pager}
    </section>
  );
}

export function LivePipeline({ state, project, select }: Scope) {
  const data = pipeline(state, project);
  return (
    <div className="stack">
      <div className="widgets top-row">
        <Capacity state={state} occupied={data.occupied} />
        <Runs key={project} state={state} data={data} />
      </div>
      <div className="widgets bottom-row">
        <Queue key={project} state={state} data={data} />
        <section className="card projects">
          <h2>
            <Boxes aria-hidden />
            Подключённые проекты
          </h2>
          {data.projects.map((p) => (
            <button
              key={p.ID}
              className="record"
              aria-pressed={project === p.ID}
              onClick={() => select(p.ID)}
            >
              <span>
                <strong>{p.Name || p.ID}</strong>
                <span className="context">
                  Задачи: <span className="num">{p.tasks}</span> Квитанции:{" "}
                  <span className="num">{p.proofs}</span>
                </span>
              </span>
              <Stamp at={p.last} />
              <ChevronRight aria-hidden />
            </button>
          ))}
          {!data.projects.length && <p className="empty">Нет подключённых проектов</p>}
        </section>
      </div>
    </div>
  );
}
