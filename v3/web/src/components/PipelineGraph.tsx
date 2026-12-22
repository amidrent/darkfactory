import { useId, useLayoutEffect, useRef, useState, type RefObject } from "react";
import { ArrowUpLeft, ChevronDown, GitFork, List, TriangleAlert } from "lucide-react";
import { dur, label, type PipelineDAG, type PipelineNode, type State } from "../model";
import { checkForRun, neighbor, pipelineStages, runStatus } from "../pipeline";
import { Stamp, Status } from "./Shared";
import "../graph.css";

type Buttons = Map<string, HTMLButtonElement>;
type Edge = { from: string; to: string; path: string };

// The buttons provide the text, focus and hit areas. Measure their actual
// wrapped positions so the same edges survive font scaling and a single column.
function Edges({
  graph,
  active,
  buttons,
}: {
  graph: PipelineDAG;
  active: string;
  buttons: RefObject<Buttons>;
}) {
  const svg = useRef<SVGSVGElement>(null);
  const marker = useId();
  const [edges, draw] = useState<Edge[]>([]);
  useLayoutEffect(() => {
    const canvas = svg.current!.parentElement!;
    function layout() {
      const edges: Edge[] = [];
      for (const node of graph.order) {
        const source = buttons.current.get(node.id);
        if (!source) continue;
        const y = source.offsetTop + source.offsetHeight;
        node.dependents.forEach((to, index) => {
          const target = buttons.current.get(to);
          if (!target) return;
          const parents = graph.nodes.get(to)!.prerequisites;
          const x =
            source.offsetLeft + (source.offsetWidth * (index + 1)) / (node.dependents.length + 1);
          const end =
            target.offsetLeft +
            (target.offsetWidth * (parents.indexOf(node.id) + 1)) / (parents.length + 1);
          const top = target.offsetTop - 3;
          // Non-adjacent edges use the outside gutter, never run under a node.
          const side = 5 + (edges.length % 4) * 5;
          const path =
            top > y && top - y <= 32
              ? `M${x} ${y} C${x} ${y + 16} ${end} ${top - 16} ${end} ${top}`
              : `M${x} ${y} v12 H${side} V${top - 12} H${end} V${top}`;
          edges.push({ from: node.id, to, path });
        });
      }
      draw(edges);
    }
    layout();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(layout);
    observer.observe(canvas);
    for (const button of buttons.current.values()) observer.observe(button);
    return () => observer.disconnect();
  }, [graph, buttons]);
  return (
    <svg className="dag-edges" ref={svg} aria-hidden="true" focusable="false">
      <defs>
        <marker
          id={marker}
          markerWidth="10"
          markerHeight="10"
          refX="9"
          refY="5"
          orient="auto"
          markerUnits="userSpaceOnUse"
        >
          <path d="M1 1 9 5 1 9Z" fill="context-stroke" />
        </marker>
      </defs>
      {edges.map(({ from, to, path }) => (
        <path
          key={`${from}:${to}`}
          d={path}
          data-from={from}
          data-to={to}
          className={from === active || to === active ? "related" : undefined}
          markerEnd={`url(#${marker})`}
        />
      ))}
    </svg>
  );
}

function NodeState({ node }: { node: PipelineNode }) {
  if (!node.task)
    return (
      <span className="amber">{node.missing === "outside" ? "Вне проекта" : "Нет данных"}</span>
    );
  return (
    <>
      <Status value={node.task.Status} />
      {!!node.conflicts.length && (
        <span className="red">
          <TriangleAlert aria-hidden /> Конфликт
        </span>
      )}
      {node.blocked && <span className="amber">{node.blocked}</span>}
    </>
  );
}

function Stages({ node, state }: { node: PipelineNode; state: State }) {
  return (
    <ol className="dag-stages" aria-label="Путь задачи" role="list">
      {pipelineStages(state, node).map((stage) => (
        <li key={stage.key}>
          <details>
            <summary>
              <strong>{stage.name}</strong>
              <span>{stage.summary}</span>
              <ChevronDown aria-hidden />
            </summary>
            <dl className="dag-facts">
              {stage.facts.map(([name, value]) => (
                <div key={name}>
                  <dt>{name}</dt>
                  <dd>{value}</dd>
                </div>
              ))}
            </dl>
            {stage.runs?.map((run) => {
              const check = checkForRun(state, run.ID);
              return (
                <div className="dag-attempt" key={run.ID}>
                  <div className="spread">
                    <strong>
                      {label(run.Role)} · попытка <span className="num">{run.Attempt || "—"}</span>
                    </strong>
                    <Status value={runStatus(state, run)} />
                  </div>
                  <div className="context">
                    <code>{run.ID}</code>
                    <code>{run.AttemptID}</code>
                    <code>
                      {run.Family} {run.Model}
                    </code>
                    <Stamp at={run.Start} />
                    {run.End > 0 && run.End >= run.Start && (
                      <span className="num">{dur(run.End - run.Start)}</span>
                    )}
                  </div>
                  {run.ArbiterTargetRunID && (
                    <p>
                      Для запуска <code>{run.ArbiterTargetRunID}</code>
                    </p>
                  )}
                  {check && (
                    <p>
                      Проверки: прошло {check.Passed}, ошибок {check.Failed}, пропущено{" "}
                      {check.Skipped}
                    </p>
                  )}
                  {run.SHA && <code>SHA {run.SHA}</code>}
                </div>
              );
            })}
          </details>
        </li>
      ))}
    </ol>
  );
}

function Relations({
  title,
  ids,
  inspect,
}: {
  title: string;
  ids: string[];
  inspect: (id: string) => void;
}) {
  if (!ids.length) return null;
  return (
    <div className="context dag-relations" role="group" aria-label={title}>
      {title}
      {ids.map((id) => (
        <button key={id} onClick={() => inspect(id)}>
          <code>{id}</code>
        </button>
      ))}
    </div>
  );
}

export function PipelineGraph({ graph, state }: { graph: PipelineDAG; state: State }) {
  const [listView, setListView] = useState(false);
  const [query, search] = useState("");
  const [cursor, move] = useState({ id: graph.initial, inspect: false });
  const buttons = useRef<Buttons>(new Map());
  const heading = useRef<HTMLHeadingElement>(null);
  const viewport = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const help = useId();
  const inspector = useId();
  const active = graph.nodes.get(cursor.id ?? "") ?? graph.nodes.get(graph.initial ?? "");
  const task = active?.task;
  const request = task?.Request ? state.Requests?.[task.Request] : undefined;
  const needle = query.trim().toLowerCase();
  const matches = listView
    ? graph.order.filter(({ id, task }) =>
        [
          id,
          task?.Title,
          task?.Request,
          task?.Project,
          state.Requests?.[task?.Request ?? ""]?.Title,
        ].some((s) => s?.toLowerCase().includes(needle)),
      )
    : [];

  // A long chain can start with the active task far below the first row.
  // Move only the graph viewport, never the page on mount or live refresh.
  useLayoutEffect(() => {
    const pane = viewport.current;
    const item = active && buttons.current.get(active.id);
    if (!pane || !item) return;
    const box = item.getBoundingClientRect();
    const bounds = pane.getBoundingClientRect();
    if (box.top < bounds.top + 8 || box.bottom > bounds.bottom - 8)
      pane.scrollTop += box.top - bounds.top - (bounds.height - box.height) / 2;
  }, [active?.id, listView]);

  useLayoutEffect(() => {
    if (cursor.inspect) {
      heading.current?.focus({ preventScroll: true });
      heading.current?.scrollIntoView({
        block: window.matchMedia("(max-width: 960px)").matches ? "start" : "nearest",
      });
    }
  }, [cursor]);

  function inspect(id: string) {
    if (listView && !buttons.current.has(id)) search("");
    move({ id, inspect: true });
  }
  function back() {
    if (active) (buttons.current.get(active.id) ?? input.current)?.focus();
  }
  function button(node: PipelineNode) {
    const { id, task, prerequisites, dependents } = node;
    return (
      <button
        key={id}
        ref={(el) => {
          if (el) buttons.current.set(id, el);
          else buttons.current.delete(id);
        }}
        className={`dag-node${node.missing ? " missing" : ""}`}
        aria-pressed={node === active}
        aria-controls={inspector}
        aria-keyshortcuts={
          listView ? undefined : "ArrowUp ArrowDown ArrowLeft ArrowRight Home End Enter"
        }
        tabIndex={listView || node === active ? 0 : -1}
        onFocus={() => move({ id, inspect: false })}
        onClick={() => inspect(id)}
        onKeyDown={(event) => {
          if (listView || event.altKey || event.metaKey || event.ctrlKey) return;
          const next = neighbor(graph, node, event.key);
          if (!next) return;
          event.preventDefault();
          buttons.current.get(next)?.focus();
        }}
      >
        <span className="context">
          <code>{id}</code>
          <NodeState node={node} />
        </span>
        {task && <strong className={listView ? "" : "line-clamp-2"}>{task.Title}</strong>}
        {listView && (
          <span className="context">
            {[task?.Project, task?.Request].filter(Boolean).join(" · ")}
          </span>
        )}
        <span className={listView ? "context" : "sr-only"}>
          Зависит от: {prerequisites.join(", ") || "—"}. Открывает: {dependents.join(", ") || "—"}.
        </span>
      </button>
    );
  }
  return (
    <section className="card stack pipeline-graph" aria-label="Зависимости и этапы">
      <header className="spread">
        <h2>
          <GitFork aria-hidden /> Связи задач
        </h2>
        {active && (
          <div className="segments" role="group" aria-label="Вид зависимостей">
            <button aria-pressed={!listView} onClick={() => setListView(false)}>
              <GitFork aria-hidden /> Граф
            </button>
            <button aria-pressed={listView} onClick={() => setListView(true)}>
              <List aria-hidden /> Список
            </button>
          </div>
        )}
      </header>
      {!active ? (
        <p className="muted">В этом срезе нет задач.</p>
      ) : (
        <div className="dag-layout">
          <div className="dag-browser">
            {listView ? (
              <input
                ref={input}
                type="search"
                name="task-search"
                aria-label="Найти задачу или заявку"
                placeholder="Задача или заявка…"
                autoComplete="off"
                value={query}
                onChange={(e) => search(e.target.value)}
              />
            ) : (
              <p className="context" id={help}>
                Стрелка ведёт к зависимой задаче.
                <span>
                  Вверх и вниз — по задачам, влево и вправо — по связям. Enter — детали, Esc —
                  назад.
                </span>
              </p>
            )}
            <div className="dag-window" ref={viewport} key={String(listView)}>
              {listView ? (
                <ul className="dag-list" role="list" aria-label="Задачи и связи">
                  {matches.map((n) => (
                    <li key={n.id}>{button(n)}</li>
                  ))}
                  {!matches.length && <li role="status">Ничего не найдено. Измените запрос.</li>}
                </ul>
              ) : (
                <div
                  className="dag-map"
                  role="group"
                  aria-label="Граф зависимостей"
                  aria-describedby={help}
                >
                  {graph.levels.map((level) => (
                    <div className="dag-level" key={level[0].id}>
                      {level.map(button)}
                    </div>
                  ))}
                  <Edges graph={graph} active={active.id} buttons={buttons} />
                </div>
              )}
            </div>
          </div>
          <section
            className="dag-inspector"
            id={inspector}
            aria-label="Инспектор задачи"
            onKeyDown={(event) => {
              if (event.key === "Escape") back();
            }}
          >
            <div className="spread">
              <h3 ref={heading} tabIndex={-1}>
                <code>{active.id}</code> {task?.Title}
              </h3>
              <button className="plain" onClick={back}>
                <ArrowUpLeft aria-hidden /> {listView ? "К списку" : "К графу"}
              </button>
            </div>
            <div className="context">
              <NodeState node={active} />
              {task && <strong>{state.Projects?.[task.Project]?.Name || task.Project}</strong>}
              {task?.Request && (
                <span>
                  Заявка <code>{task.Request}</code>{" "}
                  {request?.Project === task.Project && request.Title}
                </span>
              )}
            </div>
            {task && <code className="muted">SHA {task.SHA || "—"}</code>}
            {!!active.conflicts.length && <p className="red">{active.conflicts.join(". ")}</p>}
            <Relations title="Зависит от" ids={active.prerequisites} inspect={inspect} />
            <Relations title="Открывает" ids={active.dependents} inspect={inspect} />
            {task && <Stages key={active.id} node={active} state={state} />}
          </section>
        </div>
      )}
    </section>
  );
}
