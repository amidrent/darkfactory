import { useMemo, useState } from "react";
import { ChevronLeft, ChevronRight, TriangleAlert } from "lucide-react";
import {
  measurement,
  type FinOps,
  type FinOpsBucket,
  type Measure,
  type QuotaPoint,
  type ScorecardReport,
  type Telemetry,
} from "../api";
import { list, type ScorecardWindow, type State } from "../model";
import { usePage } from "./Shared";
import "../charts.css";

const number = new Intl.NumberFormat("ru-RU");
const usd = new Intl.NumberFormat("ru-RU", { minimumFractionDigits: 2, maximumFractionDigits: 6 });
const stamp = new Intl.DateTimeFormat("ru-RU", {
  timeZone: "UTC",
  dateStyle: "short",
  timeStyle: "medium",
});
const month = new Intl.DateTimeFormat("ru-RU", {
  timeZone: "UTC",
  month: "short",
  year: "numeric",
});
const day = new Intl.DateTimeFormat("ru-RU", { timeZone: "UTC", dateStyle: "short" });
const hour = new Intl.DateTimeFormat("ru-RU", {
  timeZone: "UTC",
  dateStyle: "short",
  timeStyle: "short",
});
const HOUR = 3_600_000;
const PAGE = 24;

export function utc(at: number) {
  return `${stamp.format(at)} UTC`;
}

function bucket(at: number, window: ScorecardWindow) {
  if (window === "all") {
    const date = new Date(at);
    return Date.UTC(date.getUTCFullYear(), date.getUTCMonth(), 1);
  }
  const size = window === "24h" ? HOUR : 24 * HOUR;
  return Math.floor(at / size) * size;
}

type Point = { at: number; value: number | null; note: string };
type TrendProps = {
  label: string;
  points: Point[];
  format: (value: number) => string;
  window?: ScorecardWindow;
  ceiling?: number;
};

// Time, not array index, sets the horizontal position. Only adjacent observed
// UTC buckets may share a segment; missing and unmetered buckets leave gaps.
function geometry(points: Point[], window?: ScorecardWindow, ceiling?: number) {
  const peak = points.reduce<number | null>(
    (max, p) => (p.value == null || (max != null && max >= p.value) ? max : p.value),
    null,
  );
  const top = ceiling ?? peak;
  const first = points[0].at;
  const span = points[points.length - 1].at - first;
  const x = (p: Point) => (span ? 2 + (96 * (p.at - first)) / span : 50);
  const y = (value: number) => (top ? 120 - (112 * value) / top : 120);
  const path = points
    .map((point, i) => {
      if (point.value == null) return "";
      const prev = points[i - 1];
      const join = prev?.value != null && (!window || bucket(point.at - 1, window) === prev.at);
      return `${join ? "L" : "M"}${x(point)},${y(point.value)}`;
    })
    .join(" ");
  return { top, x, y, path };
}

export function Trend({ label, points, format, window, ceiling }: TrendProps) {
  const [selected, select] = useState<number>();
  const plot = useMemo(
    () => (points.length ? geometry(points, window, ceiling) : null),
    [points, window, ceiling],
  );
  if (!plot) return <p className="muted">За этот период нет наблюдений.</p>;

  const { top, x, y, path } = plot;
  const date = !window ? stamp : window === "all" ? month : window === "24h" ? hour : day;
  const last = points.length - 1;
  const found = selected == null ? -1 : points.findIndex((p) => p.at === selected);
  const index = found < 0 ? last : found;
  const current = points[index];
  const start = Math.floor(index / PAGE) * PAGE;
  const show = (p: Point) => (p.value == null ? "—" : format(p.value));
  const move = (n: number) => select(points[Math.max(0, Math.min(last, n))].at);
  function inspect(svg: SVGSVGElement, clientX: number) {
    const box = svg.getBoundingClientRect();
    const target = (100 * (clientX - box.left)) / box.width;
    let lo = 0,
      hi = last;
    while (lo < hi) {
      const i = (lo + hi) >> 1;
      if (target < (x(points[i]) + x(points[i + 1])) / 2) hi = i;
      else lo = i + 1;
    }
    move(lo);
  }
  return (
    <figure className="trend">
      <figcaption className="spread">
        <strong>{label}</strong>
        <span className="muted">
          {window === "all" ? "Месяцы" : window === "24h" ? "Часы" : window ? "Дни" : "Время"} · UTC
        </span>
      </figcaption>
      <div className="trend-graph">
        {top != null && (
          <div className="trend-scale num">
            <span>{top > 0 && format(top)}</span>
            <span>0</span>
          </div>
        )}
        <svg
          className="trend-plot"
          width="100%"
          height="128"
          role="slider"
          tabIndex={0}
          aria-label={label}
          aria-keyshortcuts="ArrowLeft ArrowRight Home End PageUp PageDown"
          aria-valuemin={1}
          aria-valuemax={points.length}
          aria-valuenow={index + 1}
          aria-valuetext={`${date.format(current.at)} UTC, ${show(current)}, ${current.note}`}
          onKeyDown={(event) => {
            const next: Record<string, number> = {
              ArrowLeft: index - 1,
              ArrowDown: index - 1,
              ArrowRight: index + 1,
              ArrowUp: index + 1,
              Home: 0,
              End: last,
              PageUp: index + PAGE,
              PageDown: index - PAGE,
            };
            if (Object.hasOwn(next, event.key)) {
              event.preventDefault();
              move(next[event.key]);
            }
          }}
          onPointerMove={(e) => {
            if (e.pointerType !== "touch") inspect(e.currentTarget, e.clientX);
          }}
          onClick={(e) => inspect(e.currentTarget, e.clientX)}
        >
          <title>
            {label} · {date.format(current.at)} UTC · {show(current)} · {current.note}
          </title>
          {[8, 64, 120].map((v) => (
            <line key={v} x2="100%" y1={v} y2={v} className="trend-grid" />
          ))}
          <svg viewBox="0 0 100 128" preserveAspectRatio="none" width="100%" height="128">
            <path d={path} className="trend-line" vectorEffect="non-scaling-stroke" />
          </svg>
          <line
            x1={`${x(current)}%`}
            x2={`${x(current)}%`}
            y1="2"
            y2="126"
            className="trend-cursor"
          />
          {points.map(
            (p, i) =>
              p.value != null &&
              (points.length <= 200 ||
                i === index ||
                (points[i - 1]?.value == null && points[i + 1]?.value == null)) && (
                <circle
                  key={p.at}
                  cx={`${x(p)}%`}
                  cy={y(p.value)}
                  r={i === index ? 5 : 3}
                  data-at-ms={p.at}
                  data-value={p.value}
                  className={i === index ? "inspected" : undefined}
                />
              ),
          )}
        </svg>
      </div>
      <div className="trend-ends num" aria-hidden="true">
        <span>{date.format(points[0].at)}</span>
        {last > 0 && <span>{date.format(points[last].at)}</span>}
      </div>
      <div className="trend-inspect">
        <button
          className="icon-button plain"
          aria-label="Предыдущая точка"
          disabled={!index}
          onClick={() => move(index - 1)}
        >
          <ChevronLeft aria-hidden />
        </button>
        <output data-at-ms={current.at} data-value={current.value}>
          <time dateTime={new Date(current.at).toISOString()}>{date.format(current.at)} UTC</time>
          <strong className="num">{show(current)}</strong>
          <span>{current.note}</span>
        </output>
        <button
          className="icon-button plain"
          aria-label="Следующая точка"
          disabled={index === last}
          onClick={() => move(index + 1)}
        >
          <ChevronRight aria-hidden />
        </button>
      </div>
      <details>
        <summary>Таблица значений · {points.length}</summary>
        <table className="chart-table">
          <caption className="sr-only">{label}</caption>
          <thead>
            <tr>
              <th scope="col">Время UTC</th>
              <th scope="col">Значение</th>
              <th scope="col">Детали</th>
            </tr>
          </thead>
          <tbody>
            {points.slice(start, start + PAGE).map((p) => (
              <tr key={p.at} data-at-ms={p.at} data-value={p.value} aria-current={p === current}>
                <th scope="row">
                  <button
                    className="plain num"
                    aria-pressed={p === current}
                    onClick={() => select(p.at)}
                  >
                    {date.format(p.at)}
                  </button>
                </th>
                <td>{show(p)}</td>
                <td>{p.note}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {points.length > PAGE && (
          <div className="spread pager">
            <button disabled={!start} onClick={() => move(start - 1)}>
              Раньше
            </button>
            <span className="num">
              {start + 1}–{Math.min(start + PAGE, points.length)}
            </span>
            <button disabled={start + PAGE > last} onClick={() => move(start + PAGE)}>
              Позже
            </button>
          </div>
        )}
      </details>
    </figure>
  );
}

const fields = {
  tokens_in: "Вход",
  tokens_out: "Выход",
  cached_tokens: "Из кэша",
  cost_micro: "Стоимость",
  charge_micro: "Доплата",
};

function amount(field: Measure, value: number) {
  return field === "cost_micro" || field === "charge_micro"
    ? `${usd.format(value / 1_000_000)} USD`
    : number.format(value);
}

function reading(row: Telemetry, field: Measure) {
  const { value, known, total } = measurement(row, field);
  const count = known == null ? "" : ` ${known}/${total}`;
  const note =
    total === 0
      ? "Нет запусков"
      : value == null
        ? `Нет замера${count}`
        : `${known === total ? "Измерено" : "Частично"}${count}`;
  return { value, note, text: value == null ? "—" : amount(field, value) };
}

export function Bar({ value, total }: { value: number | null; total: number }) {
  if (value == null || !total) return null;
  return (
    <svg className="chart-bar" width="100%" height="6" aria-hidden="true">
      <rect width={`${(100 * value) / total}%`} height="6" rx="3" />
    </svg>
  );
}

function Breakdown({ title, data, field }: { title: string; data: FinOpsBucket; field: Measure }) {
  const total = reading(data, field);
  const { rows, pager } = usePage(data.groups, 8, title);
  return (
    <details className="usage-split">
      <summary>
        <span>{title}</span> · <span className="num">{total.text}</span> · {total.note}
        {data.unresolved_runs > 0 && (
          <span className="amber"> · Исход неизвестен: {data.unresolved_runs}</span>
        )}
      </summary>
      {rows.length > 0 && (
        <table className="chart-table">
          <caption className="sr-only">
            {title} · {fields[field]}
          </caption>
          <thead>
            <tr>
              <th scope="col">Проект и модель</th>
              <th scope="col">{fields[field]}</th>
              <th scope="col">Покрытие</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((g) => {
              const item = reading(g, field);
              return (
                <tr key={JSON.stringify([g.project, g.kind, g.provider, g.family, g.model])}>
                  <th scope="row">
                    {g.project || "Без проекта"} {g.kind}
                    <code>{g.model || "—"}</code>
                    <code>
                      {g.provider} · {g.family}
                    </code>
                  </th>
                  <td>
                    {item.text}
                    {total.value != null && <Bar value={item.value} total={total.value} />}
                  </td>
                  <td>
                    {item.note}
                    {g.unresolved_runs > 0 && (
                      <div className="amber">Исход неизвестен: {g.unresolved_runs}</div>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      {pager}
    </details>
  );
}

export function UsageTrend({
  series,
  field,
  window,
}: {
  series: FinOps["series"];
  field: Measure;
  window: ScorecardWindow;
}) {
  return (
    <Trend
      label={`${fields[field]} · ${field.endsWith("_micro") ? "USD" : "токены"}`}
      points={series.map((p) => ({ at: p.at_ms, ...reading(p, field) }))}
      format={(v) => amount(field, v)}
      window={window}
    />
  );
}

export function Usage({ report }: { report: ScorecardReport }) {
  const [field, choose] = useState<Measure>("tokens_in");
  const { finops, summary, window } = report;
  const total = finops?.combined ?? summary;
  return (
    <section className="card stack usage">
      <div className="spread">
        <h2>Токены и затраты</h2>
        <span className="context">
          {finops ? "Код и R&D" : "Только код"} · запусков:{" "}
          <span className="num">{total.total_runs}</span>
        </span>
      </div>
      <div className="usage-fields" role="group" aria-label="Показатель графика">
        {(Object.keys(fields) as Measure[]).map((key) => {
          const r = reading(total, key);
          const content = (
            <>
              {fields[key]}
              <strong className="num">{r.text}</strong>
              <span>{r.note}</span>
            </>
          );
          return finops ? (
            <button
              key={key}
              data-measure={key}
              aria-pressed={field === key}
              onClick={() => choose(key)}
            >
              {content}
            </button>
          ) : (
            <div key={key}>{content}</div>
          );
        })}
      </div>
      <p className="muted">
        Кэш входит во входные токены. Стоимость — цена ресурсов, доплата — сумма к списанию. В
        суммах учтены только измеренные запуски.
      </p>
      {finops ? (
        <>
          <UsageTrend series={finops.series} field={field} window={window} />
          <div>
            <h3>По проектам, семействам и моделям</h3>
            <Breakdown title="Код" data={finops.code} field={field} />
            <Breakdown title="R&D" data={finops.track} field={field} />
            <Breakdown title="Вместе" data={finops.combined} field={field} />
          </div>
        </>
      ) : (
        <p className="muted">История расхода недоступна. Показаны только итоги по коду.</p>
      )}
    </section>
  );
}

function remaining(p: QuotaPoint) {
  return p.status === "observed" || p.status === "unverified" ? p.remaining : null;
}

export function Quotas({ report, state }: { report: ScorecardReport; state?: State }) {
  const groups = useMemo(
    () =>
      Map.groupBy(
        (report.quota_series ?? []).filter(
          (p) => p.at_ms >= report.from_ms && p.at_ms <= report.at_ms,
        ),
        (p) => p.seat,
      ),
    [report],
  );
  const [choice, choose] = useState("");
  const seat = groups.has(choice) ? choice : groups.keys().next().value;
  const series = seat ? groups.get(seat)! : [];
  let refills = 0;
  const points = series.map((p, i) => {
    const value = remaining(p);
    const prev = series[i - 1];
    const before = prev?.status === "observed" ? prev.remaining : null;
    const increased = p.status === "observed" && value != null && before != null && value > before;
    if (increased) refills++;
    const note =
      value == null
        ? "Недоступно"
        : p.status === "unverified"
          ? "Не подтверждено"
          : increased
            ? `Пополнение +${value - before} п. п.`
            : "Остаток";
    return { at: p.at_ms, value, note };
  });
  return (
    <section className="card stack quotas">
      <h2>Глобальные квоты</h2>
      <p className="muted">Для всех проектов. Рост остатка означает пополнение, а не расход.</p>
      {report.telemetry_as_of_ms != null && (
        <p>
          Последний замер: <code>{utc(report.telemetry_as_of_ms)}</code>
        </p>
      )}
      {(report.stale || !!report.lost) && (
        <p className="amber" role="status">
          Данные устарели или неполны.{!!report.lost && ` Потеряно: ${report.lost}.`}
        </p>
      )}
      {seat ? (
        <>
          <div className="actions" role="group" aria-label="Источник квоты">
            {Array.from(groups, ([id, samples]) => {
              const latest = samples[samples.length - 1];
              const value = remaining(latest);
              const old = report.at_ms - latest.at_ms >= 15 * 60_000;
              return (
                <button key={id} aria-pressed={id === seat} onClick={() => choose(id)}>
                  <code>{id}</code>{" "}
                  <span className="num">{value == null ? "Нет замера" : `${value}%`}</span>
                  {value != null && value < 10 && (
                    <span className="red">
                      <TriangleAlert aria-hidden /> Ниже 10%
                    </span>
                  )}
                  {old && "Устарело"}
                  {latest.status === "unverified" && "Не подтверждено"}
                </button>
              );
            })}
          </div>
          {refills > 0 && (
            <p>
              Пополнений между замерами: <span className="num">{refills}</span>
            </p>
          )}
          <Trend
            key={seat}
            label={`Остаток · ${seat}`}
            points={points}
            ceiling={100}
            format={(v) => `${v}%`}
          />
        </>
      ) : state?.Demo && state.Quota && Object.keys(state.Quota).length > 0 ? (
        <>
          <p className="muted">
            Демоснимок на <code>{utc(state.At)}</code>. Истории квот нет.
          </p>
          <dl>
            {Object.entries(state.Quota).map(([id, value]) => (
              <div className="spread" key={id}>
                <dt>
                  <code>{id}</code>
                </dt>
                <dd className="num">{value}%</dd>
              </div>
            ))}
          </dl>
        </>
      ) : (
        <p className="muted">Нет замеров квоты за этот период.</p>
      )}
    </section>
  );
}

// Match scorecard.RunProjects for taskless panels. A conflicting binding is
// global only. Duration comes from closed code runs, never from a track or SLA.
export function latency(state: State, report: ScorecardReport) {
  const panels = new Map<string, string>();
  for (const review of list(state.SpecReviews)) {
    for (const id of [review.RunID, ...(review.Members ?? []).map((m) => m.RunID)]) {
      if (id)
        panels.set(id, panels.has(id) && panels.get(id) !== review.Project ? "" : review.Project);
    }
  }
  const buckets = new Map<number, { samples: number[]; total: number }>();
  for (const r of list(state.Runs)) {
    if (!(r.End > 0 && r.End >= report.from_ms && r.End <= report.at_ms && r.End <= state.At))
      continue;
    const project = r.Task
      ? state.Tasks?.[r.Task]?.Project
      : r.Role === "spec_review" && panels.get(r.ID);
    if (report.project && project !== report.project) continue;
    const at = bucket(r.End, report.window);
    const group = buckets.get(at) ?? { samples: [], total: 0 };
    group.total++;
    if (r.Start > 0 && r.Start <= r.End) group.samples.push(r.End - r.Start);
    buckets.set(at, group);
  }
  return [...buckets]
    .sort(([a], [b]) => a - b)
    .map(([at, { samples, total }]) => {
      samples.sort((a, b) => a - b);
      const value = samples[Math.ceil(samples.length / 2) - 1] ?? null;
      return { at, value, note: `Измерено ${samples.length}/${total}` };
    });
}

export function Latency({ report, state }: { report: ScorecardReport; state: State }) {
  const points = useMemo(() => latency(state, report), [state, report]);
  return (
    <section className="card stack">
      <h2>Длительность запусков кода</h2>
      <p className="muted">
        Медиана по времени завершения. Срез запусков: <code>{utc(state.At)}</code>
      </p>
      <Trend
        label="Медиана · мс"
        points={points}
        window={report.window}
        format={(v) => `${number.format(v)} мс`}
      />
    </section>
  );
}
