import { useMemo } from "react";
import {
  Activity,
  Boxes,
  ChevronRight,
  FlaskConical,
  Gauge,
  ListOrdered,
  TriangleAlert,
} from "lucide-react";
import { dur, label, type OwnerTrackRun, type State } from "../model";
import { pipeline, runStatus, trackUsage } from "../pipeline";
import { PipelineGraph } from "./PipelineGraph";
import { Stamp, Status, usePage, type Scope } from "./Shared";

export function Capacity({
  state,
  occupied,
  unconfirmed = 0,
}: {
  state: State;
  occupied: number;
  unconfirmed?: number;
}) {
  const quota = new Map<string, number | null>(Object.entries(state.Quota ?? {}));
  for (const point of state.quota_latest ?? []) quota.set(point.seat, point.remaining);
  return (
    <section className="card stack capacity">
      <h2>
        <Gauge aria-hidden />
        Слоты и квоты
      </h2>
      <div className="meter">
        <div className="spread">
          <strong>Занято слотов · все проекты</strong>
          <span className="num">
            {occupied} / {state.Slots || "—"}
          </span>
        </div>
        {state.Slots > 0 && (
          <progress aria-label="Занято слотов" max={state.Slots} value={occupied} />
        )}
        <p className="context">Оценка по открытым запускам. Без свежего сигнала: {unconfirmed}</p>
      </div>
      <h3>Остаток квоты · все проекты</h3>
      {state.stale && <p className="amber">Телеметрия устарела</p>}
      {[...quota].map(([model, percent]) => {
        const low = percent !== null && percent < 10;
        return (
          <div className={`meter ${low ? "low" : ""}`} key={model}>
            <div className="spread">
              <code>{model}</code>
              <span className="num">{percent === null ? "—" : `${percent}%`}</span>
            </div>
            {percent !== null && <progress aria-label={model} value={percent} max={100} />}
            {low && (
              <span className="quota-alert">
                <TriangleAlert aria-hidden /> Осталось меньше 10%
              </span>
            )}
          </div>
        );
      })}
      {!quota.size && <p className="muted">Нет данных о квотах</p>}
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
          const status = runStatus(state, r, project);
          const end = r.End || (status === "running" ? state.At : 0);
          return (
            <li key={r.ID} className="record run">
              <div>
                <strong>{state.Projects?.[project]?.Name || project}</strong>
                <div className="context">
                  <code>{review?.ID || r.Task || r.ID}</code>
                  <span title={r.Role}>{label(r.Role)}</span>
                  {r.Attempt > 0 && (
                    <span>
                      Попытка <span className="num">{r.Attempt}</span>
                    </span>
                  )}
                </div>
              </div>
              <div>
                <code>{r.Model || r.Provider || r.Machine}</code>
                <div className="context">
                  <code>{r.Family}</code>
                  {!!review?.PanelSize && (
                    <span className={review.PanelDegraded ? "amber" : ""}>
                      Панель: {review.PanelSize}
                      {(review.PanelSize === 2 || review.PanelDegraded) && "/2"}
                    </span>
                  )}
                </div>
              </div>
              <div className="run-source">
                <code>{task?.Branch || review?.SpecPath}</code>
                {r.SHA && (
                  <code className="muted" title={r.SHA}>
                    {r.SHA.slice(0, 8)}
                  </code>
                )}
              </div>
              <div className="run-result">
                <Status value={status} />
                {status === "conflict" && task && <span>Задача: {label(task.Status)}</span>}
                {status === "running" && (
                  <span>
                    Сигнал проекта: <Stamp at={state.heartbeats?.[project]} />
                  </span>
                )}
                <span className="num">{end && end >= r.Start ? dur(end - r.Start) : "—"}</span>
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
          const node = data.graph.nodes.get(id);
          const deps = node?.prerequisites ?? candidate?.Needs;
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
                {node?.blocked && <span className="amber">{node.blocked}</span>}
                {!!node?.conflicts.length && <span className="red">Конфликт статусов</span>}
                {(task?.Simplify || task?.Simplification) && (
                  <span title={task.SimplifyReason}>
                    Simplify: {task.Simplification ? label(task.Simplification) : "—"}
                  </span>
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

const number = new Intl.NumberFormat("ru-RU");
const usd = new Intl.NumberFormat("ru-RU", { minimumFractionDigits: 2, maximumFractionDigits: 6 });
const kinds = {
  research: "Исследование",
  colab: "Colab",
  benchmark: "Бенчмарк",
  experiment: "Эксперимент",
};

function Track({ run }: { run: OwnerTrackRun }) {
  const usage = trackUsage(run);
  const count = (n: number | null) => (n === null ? "—" : number.format(n));
  const money = (n: number | null) => (n === null ? "—" : usd.format(n / 1_000_000));
  return (
    <li className="record track-row">
      <div>
        <div className="context">
          {run.Status === "running" ? (
            <span className="amber">Запуск без отметки о завершении</span>
          ) : (
            <Status value={run.Status} />
          )}
          <Stamp at={run.Start} />
          <span>
            Длительность: <span className="num">{run.End ? dur(run.DurationMS) : "—"}</span>
          </span>
          <span>
            Код выхода: <code>{run.Exit ?? "—"}</code>
          </span>
          {run.SummaryCode && <code>{run.SummaryCode}</code>}
        </div>
        <code>{run.ID}</code>
        {run.ParentID && (
          <p>
            Продолжение <code>{run.ParentID}</code>
          </p>
        )}
        {run.Model !== "none" && (
          <p>
            <code>
              {run.Provider} · {run.Family} · {run.Model}
            </code>
          </p>
        )}
      </div>
      <dl className="track-usage">
        <div>
          <dt>Токены · вход</dt>
          <dd>{count(usage.input)}</dd>
        </div>
        <div>
          <dt>Выход</dt>
          <dd>{count(usage.output)}</dd>
        </div>
        <div>
          <dt>Из кэша</dt>
          <dd>{count(usage.cache)}</dd>
        </div>
        <div>
          <dt>Стоимость, USD</dt>
          <dd>{money(usage.cost)}</dd>
        </div>
        <div>
          <dt>Списано, USD</dt>
          <dd>{money(usage.charge)}</dd>
        </div>
      </dl>
    </li>
  );
}

function TrackGroup({
  group,
  state,
  select,
}: {
  group: OwnerTrackRun[];
  state: State;
  select: Scope["select"];
}) {
  const { Project, Kind } = group[0];
  const name = state.Projects?.[Project]?.Name || Project;
  const { rows, pager } = usePage(group, 3, `Запуски: ${name}, ${kinds[Kind]}`);
  return (
    <section className="track-group">
      <h3>
        <button
          className="plain"
          onClick={() => select(Project)}
          aria-label={`Фильтровать по проекту: ${name}`}
        >
          {name} <ChevronRight aria-hidden />
        </button>
        {kinds[Kind]} <span className="num">{group.length}</span>
      </h3>
      <ul>
        {rows.map((run) => (
          <Track key={run.ID} run={run} />
        ))}
      </ul>
      {pager}
    </section>
  );
}

function ResearchLane({
  data,
  state,
  select,
}: {
  data: Data;
  state: State;
  select: Scope["select"];
}) {
  const { rows, pager } = usePage(data.tracks, 3, "Группы R&D и Ops");
  return (
    <section className="card stack research-lane" aria-label="Исследования и операции">
      <h2>
        <FlaskConical aria-hidden /> R&amp;D / Ops
      </h2>
      {!rows.length ? (
        <p className="muted">В этом срезе нет данных об исследованиях.</p>
      ) : (
        <>
          <p className="context">
            Эти запуски не входят в приёмку кода. Прочерк означает, что данных нет. Артефакты в этом
            представлении недоступны.
          </p>
          {rows.map((group) => (
            <TrackGroup
              key={`${group[0].Project}:${group[0].Kind}`}
              group={group}
              state={state}
              select={select}
            />
          ))}
          {pager}
        </>
      )}
    </section>
  );
}

export function LivePipeline({ state, project, select }: Scope) {
  const data = useMemo(() => pipeline(state, project), [state, project]);
  return (
    <div className="stack live-pipeline">
      <PipelineGraph key={`graph:${project}`} state={state} graph={data.graph} />
      <div className="widgets top-row">
        <Capacity state={state} occupied={data.occupied} unconfirmed={data.unconfirmed} />
        <Runs key={project} state={state} data={data} />
      </div>
      <ResearchLane key={`tracks:${project}`} data={data} state={state} select={select} />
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
                  {!!p.tracks && (
                    <>
                      {" "}
                      R&amp;D / Ops: <span className="num">{p.tracks}</span>
                    </>
                  )}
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
