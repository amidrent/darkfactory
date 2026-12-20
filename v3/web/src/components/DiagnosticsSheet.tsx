import { Download, History, LogOut, Server, ShieldAlert, Wifi } from "lucide-react";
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
  const { busy, run, error } = useAction();
  const index = at ? marks.findLastIndex((m) => m.At <= at) : marks.length;
  const hosts = Object.entries(state.Hosts ?? {});
  const probes = Object.entries(state.Probes ?? {});
  const warnings = [...(state.auth_warnings ?? []), ...(state.mem_guards ?? [])];
  return (
    <Sheet title="Диагностика и время" close={close}>
      <div className="stack diagnostics">
        <section>
          <div className="spread">
            <h3>
              <History aria-hidden />
              История
            </h3>
            <Stamp at={at || state.At} />
          </div>
          <label className="muted">
            {at ? "Исторический срез, только чтение" : "Текущее состояние"}
            <input
              type="range"
              name="timeline"
              aria-label="Момент в истории"
              min={0}
              max={marks.length}
              disabled={!marks.length}
              value={Math.max(0, index)}
              onChange={(e) => seek(marks[e.target.valueAsNumber]?.At ?? 0)}
            />
          </label>
          {at > 0 && <button onClick={() => seek(0)}>Вернуться к текущим данным</button>}
        </section>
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
            Скачать снимок
          </a>
        )}
        {error}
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
