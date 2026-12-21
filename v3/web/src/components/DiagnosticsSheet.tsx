import { useId, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import {
  ChevronLeft,
  ChevronRight,
  Download,
  History,
  LogOut,
  Server,
  ShieldAlert,
  Wifi,
} from "lucide-react";
import { apiURL, downloadSnapshot, type Connection } from "../api";
import { dur, type Mark, type State } from "../model";
import { Sheet, Stamp, useAction } from "./Shared";

const names: Record<string, string> = {
  Work: "Работа",
  Check: "Проверки",
  Both: "Работа и проверки",
  Rework: "Доработка",
  Wait: "Ожидание",
  Heartbeat: "Связь",
  Limits: "Лимиты",
  Stops: "Остановки",
  Misses: "Пропуски",
  Repeats: "Повторы",
  Deviations: "Отклонения",
};
const times = new Set(["Work", "Check", "Both", "Rework", "Wait"]);

const timestamp = new Intl.DateTimeFormat("ru-RU", {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  fractionalSecondDigits: 3,
});

function Timeline({
  marks,
  at,
  now,
  seek,
}: {
  marks: Mark[];
  at: number;
  now: number;
  seek: (at: number) => void;
}) {
  // Keep a timestamp, not a moving index: live updates may replace the last mark.
  const [draft, preview] = useState<number>();
  const slider = useRef<HTMLInputElement>(null);
  const id = useId();
  const moment = draft ?? at;
  const index = moment
    ? Math.max(
        0,
        marks.findLastIndex((m) => m.At <= moment),
      )
    : marks.length;
  const changed = moment !== at;
  const text = moment ? timestamp.format(moment) : "Текущие данные";
  const expired = changed && moment > 0 && marks[index]?.At !== moment;
  const unavailable = !marks.length
    ? "В истории пока нет отметок."
    : expired
      ? "История обновилась. Выберите отметку заново."
      : !navigator.onLine
        ? "Нет связи. Срез можно открыть после подключения."
        : "";

  function move(next: number) {
    if (next === marks.length) preview(0);
    else if (marks[next]) preview(marks[next].At);
  }

  function commit(next: number) {
    if (next === at || (next && unavailable)) return;
    preview(undefined);
    seek(next);
    slider.current?.focus();
  }

  return (
    <section className="timeline">
      <h3>
        <History aria-hidden />
        История
      </h3>
      <p>{at ? "Исторический срез, только чтение" : "Текущее состояние"}</p>
      <time dateTime={new Date(at || now).toISOString()}>{timestamp.format(at || now)}</time>
      <div className="scrubber">
        <button
          type="button"
          className="icon-button"
          aria-label="Предыдущая отметка"
          title={index ? "Предыдущая отметка" : "Начало истории"}
          disabled={!index}
          onClick={() => move(index - 1)}
        >
          <ChevronLeft aria-hidden />
        </button>
        <input
          ref={slider}
          type="range"
          name="timeline"
          min={0}
          max={marks.length}
          value={index}
          aria-label="Момент в истории"
          aria-valuetext={text}
          aria-describedby={id}
          disabled={!marks.length}
          onChange={(event) => move(event.target.valueAsNumber)}
          onKeyDown={(event) => {
            if (event.key !== "Enter") return;
            event.preventDefault();
            commit(moment);
          }}
        />
        <button
          type="button"
          className="icon-button"
          aria-label="Следующая отметка"
          title={index === marks.length ? "Текущие данные" : "Следующая отметка"}
          disabled={index === marks.length}
          onClick={() => move(index + 1)}
        >
          <ChevronRight aria-hidden />
        </button>
      </div>
      <p id={id} className="muted" role="status">
        {changed && (
          <>
            Выбрано: <span className="num">{text}</span>{" "}
          </>
        )}
        {unavailable || (!changed && "Выберите отметку, чтобы открыть другой срез.")}
      </p>
      <div className="actions">
        {changed && moment > 0 && (
          <button
            className="primary"
            disabled={!!unavailable}
            aria-describedby={id}
            onClick={() => commit(moment)}
          >
            Показать срез
          </button>
        )}
        {at > 0 && <button onClick={() => commit(0)}>Вернуться к текущим данным</button>}
      </div>
    </section>
  );
}

export function DiagnosticsSheet({
  connection,
  state,
  marks,
  at,
  seek,
  close,
  logout,
}: {
  connection: Connection;
  state: State;
  marks: Mark[];
  at: number;
  seek: (at: number) => void;
  close: () => void;
  logout?: () => void;
}) {
  // Dashboard owns the abortable query. Never label its live fallback as historical data.
  const client = useQueryClient();
  const queryKey = ["history", at];
  const history = at ? client.getQueryState<State>(queryKey) : undefined;
  const snapshot = at ? history?.data : state;
  return (
    <Sheet title="Диагностика и время" close={close}>
      <div className="stack diagnostics">
        <Timeline marks={marks} at={at} now={state.At} seek={seek} />
        {history?.status === "error" && (
          <div className="actions" role="alert">
            Не удалось загрузить срез.
            <button onClick={() => void client.refetchQueries({ queryKey })}>Повторить</button>
          </div>
        )}
        {snapshot ? (
          <Diagnostics key={at} state={snapshot} connection={connection} at={at} />
        ) : (
          history?.status !== "error" && navigator.onLine && <p role="status">Загружаем срез…</p>
        )}
        {logout && (
          <button className="plain" onClick={logout}>
            <LogOut aria-hidden />
            Выйти
          </button>
        )}
      </div>
    </Sheet>
  );
}

function Diagnostics({
  state,
  connection,
  at,
}: {
  state: State;
  connection: Connection;
  at: number;
}) {
  const { busy, run, error } = useAction();
  const hosts = Object.entries(state.Hosts ?? {});
  const probes = Object.entries(state.Probes ?? {});
  const warnings = [...(state.auth_warnings ?? []), ...(state.mem_guards ?? [])];
  return (
    <>
      {!!warnings.length && (
        <section>
          <h3>
            <ShieldAlert aria-hidden />
            Предупреждения
          </h3>
          {warnings.map((warning, i) => (
            <p key={i} className={warning.severity === "crit" ? "red" : "amber"}>
              {warning.message}
            </p>
          ))}
        </section>
      )}
      <section>
        <h3>
          <Server aria-hidden />
          Хосты
        </h3>
        {hosts.map(([name, host]) => (
          <div className="record" key={name}>
            <div className="spread">
              <code>{name}</code>
              <span className={host?.Online ? "green" : "muted"}>
                {host?.Online ? "На связи" : "Нет связи"}
              </span>
            </div>
            {host && (
              <div className="context">
                <span>{host.Role}</span>
                <span className="num">CPU {host.CPU.toFixed(0)}%</span>
                <span>
                  Свободно <span className="num">{host.Free} МиБ</span>
                </span>
              </div>
            )}
          </div>
        ))}
        {!hosts.length && <p className="muted">Нет данных о хостах</p>}
      </section>
      <section>
        <h3>
          <Wifi aria-hidden />
          Проверки провайдеров
        </h3>
        {probes.map(([provider, result]) => (
          <p key={provider}>
            <code>{provider}</code> {result}
          </p>
        ))}
        {!probes.length && <p className="muted">Результатов пока нет</p>}
      </section>
      <section>
        <h3>За последние 24 часа</h3>
        <dl>
          {Object.entries(state.Diagnostics).map(([key, value]) => (
            <div className="spread" key={key}>
              <dt>{names[key] || key}</dt>
              <dd className="num">
                {key === "Heartbeat" ? (
                  value ? (
                    <Stamp at={value} />
                  ) : (
                    "—"
                  )
                ) : times.has(key) ? (
                  dur(value)
                ) : (
                  value
                )}
              </dd>
            </div>
          ))}
        </dl>
      </section>
      {!connection.mini && (
        <a
          className="button"
          href={apiURL(connection, "snapshot", at)}
          download="darkfactory.html"
          aria-disabled={busy}
          onClick={(e) => {
            e.preventDefault();
            void run(() => downloadSnapshot(connection, at));
          }}
        >
          <Download aria-hidden />
          {busy ? "Скачиваем снимок…" : "Скачать снимок"}
        </a>
      )}
      {error}
    </>
  );
}
