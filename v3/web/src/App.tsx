import { useCallback, useEffect, useMemo, useState } from "react";
import {
  QueryCache,
  QueryClient,
  QueryClientProvider,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { Check, Plus, TriangleAlert, WifiOff } from "lucide-react";
import { denied, HttpError, readState, type Connection, type Mode } from "./api";
import { list } from "./model";
import { postOwnerAction, type Incident, type OwnerState, type Submit } from "./owner";
import { useSync } from "./sync";
import { useTheme } from "./theme";
import { ActionInbox, inboxItems } from "./components/ActionInbox";
import { AppShell, screens, useScreen } from "./components/AppShell";
import { AuthCard, saveSessionKey, sessionKey } from "./components/AuthCard";
import { BookScorecard } from "./components/BookScorecard";
import { DiagnosticsSheet } from "./components/DiagnosticsSheet";
import { LivePipeline } from "./components/LivePipeline";
import { NewTaskSheet } from "./components/NewTaskSheet";
import { ProjectFilter, Stamp, useAction } from "./components/Shared";

function mode(): Mode {
  const value = new URLSearchParams(location.search).get("mode");
  return value === "demo" || value === "live" ? value : "";
}

function initialCut() {
  const values = new URLSearchParams(location.search).getAll("at");
  if (!values.length) return 0;
  const at = Date.parse(values[0]);
  // A malformed historical link must not silently open a writable live view.
  return values.length === 1 && at > 0 ? at : -1;
}

// The local handler is HTTP on loopback. An HTTPS owner shell must never
// consult a saved bearer key, offer a password fallback or request demo data.
function loopback() {
  const { protocol, hostname } = location;
  return (
    protocol === "http:" &&
    (hostname === "localhost" || hostname === "[::1]" || /^127\.\d+\.\d+\.\d+$/.test(hostname))
  );
}

export function App({ mini, init }: { mini: boolean; init: string | null }) {
  const theme = useTheme();
  const local = !mini && loopback();
  const [session, setSession] = useState(() => ({
    id: 0,
    key: local ? sessionKey() : "",
    rejected: false,
    invalid: false,
  }));
  const login = useCallback(
    (value: string, rejected = false) => {
      // A response from a disposed session cannot sign out its successor.
      setSession((old) =>
        old.id === session.id
          ? {
              id: old.id + 1,
              key: local ? value : "",
              rejected,
              invalid: rejected && !!old.key,
            }
          : old,
      );
    },
    [local, session.id],
  );
  const reject = useCallback(() => login("", true), [login]);
  const client = useMemo(
    () =>
      new QueryClient({
        // History and nested scorecard queries are just as private as live state.
        queryCache: new QueryCache({
          onError: (error) => {
            if (denied(error)) reject();
          },
        }),
        defaultOptions: {
          queries: {
            retry: false,
            refetchOnWindowFocus: false,
            refetchOnReconnect: false,
            networkMode: "always",
            gcTime: 0,
          },
        },
      }),
    [reject],
  );
  useEffect(() => () => client.clear(), [client]);
  useEffect(() => {
    if (!mini && !session.key) saveSessionKey("");
  }, [mini, session.key]);
  const connection = useMemo<Connection>(() => {
    const auth = mini && init ? `tma ${init}` : session.key ? `Bearer ${session.key}` : "";
    const headers: Record<string, string> = auth ? { Authorization: auth } : {};
    return { headers, mini, mode: local || mini ? mode() : "live" };
  }, [local, mini, init, session.key]);

  if (session.rejected) {
    if (!local && !mini) {
      return (
        <main className="auth card stack">
          <h1>Нет доступа</h1>
          <p role="alert">Проверьте подключение к частной сети и учётную запись владельца.</p>
          <button className="primary" onClick={() => login("")}>
            Проверить доступ
          </button>
        </main>
      );
    }
    return (
      <AuthCard
        mini={mini}
        login={login}
        invalid={session.invalid}
        cancel={session.invalid && connection.mode !== "live" ? () => login("") : undefined}
      />
    );
  }
  return (
    <QueryClientProvider client={client} key={session.id}>
      <Dashboard
        connection={connection}
        local={local}
        ownerKey={session.key}
        login={login}
        reject={reject}
        theme={theme}
      />
    </QueryClientProvider>
  );
}

function IncidentRow({ incident, submit }: { incident: Incident; submit?: Submit }) {
  const { run, busy, error } = useAction();
  const { id, project, track_id, attempts, at_ms } = incident;
  return (
    <li className="record">
      <div className="spread">
        <div>
          <h3>{project} · Сбой инфраструктуры</h3>
          <p>
            Неудачных попыток: <span className="num">{attempts}</span>. Запуск{" "}
            <code>{track_id}</code>
          </p>
          <div className="context">
            Инцидент <code>{id}</code> <Stamp at={at_ms} />
          </div>
        </div>
        {submit && (
          <button
            disabled={busy}
            aria-label={`Подтвердить получение: ${project}, ${id}`}
            onClick={() => void run(() => submit("incidents/ack", { id, expected_at_ms: at_ms }))}
          >
            {busy ? "Подтверждаем…" : "Подтвердить получение"}
          </button>
        )}
      </div>
      {error}
    </li>
  );
}

function Telemetry({ state }: { state: OwnerState }) {
  if (state.Demo) return null;
  const { as_of_ms, telemetry_as_of_ms, revision, stale, lost } = state;
  return (
    <div className="context" aria-label="Свежесть телеметрии" role="group">
      <span>
        Срез: <Stamp at={as_of_ms || state.At} />
      </span>
      <span>
        Последний замер: {telemetry_as_of_ms ? <Stamp at={telemetry_as_of_ms} /> : "нет данных"}
      </span>
      {revision != null && (
        <span>
          Ревизия: <span className="num">{revision}</span>
        </span>
      )}
      {stale && <strong className="amber">Данные устарели</strong>}
      {!!lost && (
        <strong className="amber">
          Потеряно: <span className="num">{lost}</span>
        </strong>
      )}
    </div>
  );
}

function Dashboard({
  connection,
  local,
  ownerKey,
  login,
  reject,
  theme,
}: {
  connection: Connection;
  local: boolean;
  ownerKey: string;
  login: (value: string) => void;
  reject: () => void;
  theme: ReturnType<typeof useTheme>;
}) {
  const client = useQueryClient();
  const screen = useScreen();
  const [sheet, show] = useState<"task" | "diagnostics" | "login">();
  const [at, setAt] = useState(initialCut);
  const [project, select] = useState(
    () => new URLSearchParams(location.search).get("project") ?? "",
  );
  const [notice, notify] = useState("");
  const available = at >= 0 && navigator.onLine && !document.hidden;
  const live = useQuery<OwnerState>({
    queryKey: ["state"],
    enabled: (query) => available && (!at || !query.state.data),
    staleTime: Infinity, // invalidated explicitly across visibility, network and time boundaries
    queryFn: async ({ signal }) => {
      const state = await readState(connection, 0, signal);
      if (state.Demo && (connection.mode === "live" || (ownerKey && !state.Writable))) {
        throw new HttpError(403);
      }
      return state;
    },
  });
  const api = useMemo<Connection>(
    () => ({
      ...connection,
      mode: live.data ? (live.data.Demo ? "demo" : "live") : connection.mode,
    }),
    [connection, live.data?.Demo],
  );
  const historyView = useQuery<OwnerState>({
    queryKey: ["history", at],
    enabled: available && !!at && !!live.data,
    queryFn: async ({ signal }) => {
      const snapshot = await readState(api, at, signal);
      if (snapshot.At !== at || snapshot.Demo !== live.data?.Demo)
        throw Error("Срез не соответствует запросу");
      return snapshot;
    },
  });
  const { refresh, offline, hidden, streaming } = useSync(api, !!live.data, at, reject);
  const current = at ? historyView : live;
  const state = current.data;
  const unreachable = offline || current.isError || (!live.data && live.isError);
  const close = () => show(undefined);
  function seek(next: number) {
    if (!next) void client.invalidateQueries({ queryKey: ["state"], refetchType: "none" });
    setAt(next);
  }

  useEffect(() => {
    if (local && ownerKey && live.data) saveSessionKey(ownerKey);
  }, [local, ownerKey, live.data]);
  useEffect(() => {
    if (at < 0) return;
    const url = new URL(location.href);
    if (at) url.searchParams.set("at", new Date(at).toISOString());
    else url.searchParams.delete("at");
    if (project) url.searchParams.set("project", project);
    else url.searchParams.delete("project");
    history.replaceState(history.state, "", url);
  }, [project, at]);
  useEffect(() => {
    if (!notice) return;
    const id = setTimeout(() => notify(""), 3000);
    return () => clearTimeout(id);
  }, [notice]);

  const submit: Submit | undefined =
    state?.Writable && !api.mini && !at && !unreachable && !hidden && !live.isStale
      ? async (path, body) => {
          if (!navigator.onLine || document.hidden) throw Error("Нет связи");
          try {
            await postOwnerAction(path, body, state.Demo, api.headers, api.mini);
          } catch (error) {
            // A 403 may also be a stale finding/ack. Recheck authority with
            // a read only; never queue or retry a write, even on lost replies.
            if (denied(error)) {
              if (
                !navigator.onLine ||
                document.hidden ||
                (error instanceof HttpError && error.status === 401)
              ) {
                reject();
              } else {
                await client
                  .invalidateQueries({ queryKey: ["state"] }, { throwOnError: true })
                  .catch((err) => {
                    if (denied(err)) reject();
                  });
              }
            } else {
              await refresh();
            }
            throw error;
          }
          await refresh();
          notify(
            {
              request: "Заявка создана",
              answer: "Ответ принят",
              decide: "Решение записано",
              "decide/revoke": "Решение отозвано",
              "incidents/ack": "Получение подтверждено",
            }[path],
          );
        }
      : undefined;
  if (local && sheet === "login") {
    return <AuthCard mini={false} login={login} invalid={false} cancel={close} />;
  }
  const items = state && inboxItems(state);
  const incidents =
    !api.mini && !state?.Demo ? list(state?.Incidents).sort((a, b) => b.at_ms - a.at_ms) : [];
  return (
    <div className="desk">
      {live.data && (
        <AppShell
          {...theme}
          screen={screen}
          count={(items?.count ?? 0) + incidents.length}
          diagnose={() => show("diagnostics")}
          streaming={streaming && !at && !unreachable}
          updated={current.dataUpdatedAt || live.dataUpdatedAt}
          fetching={current.isFetching}
          refresh={refresh}
        />
      )}
      <main id="desk" tabIndex={-1} className="[&_.pipeline-graph_.segments]:w-56">
        {unreachable && (
          <div role="alert" className="banner amber">
            <WifiOff aria-hidden />
            {offline ? "Нет связи с сервером." : "Не удалось обновить данные."}{" "}
            {state && "Данные могут быть устаревшими."}
            <button onClick={refresh} disabled={current.isFetching || offline}>
              Повторить
            </button>
          </div>
        )}
        {at !== 0 && (
          <div role="status" className="banner">
            {at < 0 ? (
              "Неверная дата среза."
            ) : (
              <>
                Только чтение <Stamp at={at} />
              </>
            )}
            <button onClick={() => seek(0)}>Вернуться к текущим данным</button>
          </div>
        )}
        {!state && !unreachable && at >= 0 && (
          <p className="empty" role="status">
            Загружаем данные…
          </p>
        )}
        {state && items && (
          <>
            <div className="page-head spread">
              <div className="flex flex-wrap items-center gap-3">
                <h1>{screens[screen]}</h1>
                {state.Demo && <span className="badge demo">Демо</span>}
                {!at && !state.Writable && <span className="muted">Только чтение</span>}
              </div>
              <div className="actions">
                {!at && local && !state.Writable && !ownerKey && (
                  <button onClick={() => show("login")}>Войти по ключу</button>
                )}
                {screen === "inbox" ? (
                  state.Writable &&
                  !api.mini &&
                  !at &&
                  (!unreachable || sheet === "task") && (
                    <button
                      className="primary create"
                      disabled={!submit || !list(state.Projects).length}
                      title={!list(state.Projects).length ? "Нет подключённых проектов" : undefined}
                      aria-haspopup="dialog"
                      onClick={() => show("task")}
                    >
                      <Plus aria-hidden />
                      Новая задача
                    </button>
                  )
                ) : (
                  <ProjectFilter state={state} project={project} select={select} />
                )}
              </div>
            </div>
            {screen === "inbox" && !!incidents.length && (
              <section className="card mb-4" aria-label="Инциденты оператора">
                <h2>
                  <TriangleAlert aria-hidden /> Инциденты оператора{" "}
                  <span className="num">{incidents.length}</span>
                </h2>
                <p className="muted">
                  Подтверждение уберёт инцидент из списка. Оно не снимет блокировку, не запустит
                  работу и не ответит на вопросы.
                </p>
                <ul>
                  {incidents.map((incident) => (
                    <IncidentRow
                      key={`${incident.id}:${incident.at_ms}`}
                      incident={incident}
                      submit={submit}
                    />
                  ))}
                </ul>
              </section>
            )}
            {screen === "inbox" && <ActionInbox state={state} items={items} submit={submit} />}
            {screen !== "inbox" && <Telemetry state={state} />}
            {screen === "pipeline" && (
              <LivePipeline state={state} project={project} select={select} />
            )}
            {screen === "book" && (
              <BookScorecard state={state} connection={api} at={at} project={project} />
            )}
          </>
        )}
      </main>
      {sheet === "task" && state?.Writable && !at && (
        <NewTaskSheet state={state} submit={submit} close={close} />
      )}
      {sheet === "diagnostics" && live.data && (
        <DiagnosticsSheet
          // The sheet's restricted profile omits raw snapshot export. Only
          // loopback serves that route; never change the actual API base.
          connection={local ? api : { ...api, mini: true }}
          state={state ?? live.data}
          marks={live.data.History ?? []}
          at={at}
          seek={seek}
          close={close}
          logout={ownerKey ? () => login("") : undefined}
        />
      )}
      {notice && (
        <div className="notice" role="status">
          <Check aria-hidden />
          {notice}
        </div>
      )}
    </div>
  );
}
