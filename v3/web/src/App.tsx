import { useEffect, useMemo, useState } from "react";
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { Check, Plus, WifiOff } from "lucide-react";
import { denied, readState, type Connection, type Mode } from "./api";
import { list } from "./model";
import { postOwnerAction, type Submit } from "./owner";
import { useSync } from "./sync";
import { useTheme } from "./theme";
import { ActionInbox, inboxItems } from "./components/ActionInbox";
import { AppShell, screens, useScreen } from "./components/AppShell";
import { AuthCard, saveSessionKey, sessionKey } from "./components/AuthCard";
import { BookScorecard } from "./components/BookScorecard";
import { DiagnosticsSheet } from "./components/DiagnosticsSheet";
import { LivePipeline } from "./components/LivePipeline";
import { NewTaskSheet } from "./components/NewTaskSheet";
import { ProjectFilter, Stamp } from "./components/Shared";

function mode(): Mode {
  const value = new URLSearchParams(location.search).get("mode");
  return value === "demo" || value === "live" ? value : "";
}

export function App({ mini, init }: { mini: boolean; init: string | null }) {
  const [key, setKey] = useState(() => (mini ? "" : sessionKey()));
  const [session, setSession] = useState(0);
  // A private query cache per session. Never use credentials as query keys.
  const client = useMemo(
    () =>
      new QueryClient({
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
    [session],
  );
  const connection = useMemo<Connection>(() => {
    const auth = mini && init ? `tma ${init}` : key ? `Bearer ${key}` : "";
    const headers: Record<string, string> = auth ? { Authorization: auth } : {};
    return { headers, mini, mode: mode() };
  }, [mini, init, key]);
  function login(value: string) {
    saveSessionKey("");
    setKey(value);
    setSession((n) => n + 1);
  }
  return (
    <QueryClientProvider client={client} key={session}>
      <Dashboard connection={connection} ownerKey={key} login={login} />
    </QueryClientProvider>
  );
}

function Dashboard({
  connection,
  ownerKey,
  login,
}: {
  connection: Connection;
  ownerKey: string;
  login: (value: string) => void;
}) {
  const screen = useScreen();
  const theme = useTheme();
  const [sheet, show] = useState<"task" | "diagnostics" | "login">();
  const [at, seek] = useState(() =>
    Math.max(0, Date.parse(new URLSearchParams(location.search).get("at") ?? "") || 0),
  );
  const [project, select] = useState(() => new URLSearchParams(location.search).get("project") ?? "");
  const [notice, notify] = useState("");
  const live = useQuery({
    queryKey: ["state"],
    enabled: navigator.onLine,
    queryFn: ({ signal }) => readState(connection, 0, signal),
  });
  const api = useMemo<Connection>(
    () => ({
      ...connection,
      mode: live.data ? (live.data.Demo ? "demo" : "live") : connection.mode,
    }),
    [connection, live.data?.Demo],
  );
  const historyView = useQuery({
    queryKey: ["history", at],
    enabled: navigator.onLine && !!at && !!live.data,
    queryFn: ({ signal }) => readState(api, at, signal),
  });
  const rejected = denied(live.error);
  const { refresh, offline, streaming } = useSync(api, !!live.data && !rejected && !at);
  const current = at ? historyView : live;
  const state = current.data;
  const unreachable = offline || live.isError || current.isError;
  const close = () => show(undefined);
  const invalidKey = !!ownerKey && live.data?.Demo && !live.data.Writable;

  useEffect(() => {
    if (!connection.mini && ownerKey && (rejected || live.data)) {
      saveSessionKey(rejected || invalidKey ? "" : ownerKey);
    }
  }, [connection.mini, ownerKey, rejected, invalidKey, live.data]);
  useEffect(() => {
    const url = new URL(location.href);
    if (at) url.searchParams.set("at", new Date(at).toISOString());
    else url.searchParams.delete("at");
    if (project) url.searchParams.set("project", project);
    else url.searchParams.delete("project");
    history.replaceState(null, "", url);
  }, [project, at]);
  useEffect(() => {
    if (!notice) return;
    const id = setTimeout(() => notify(""), 3000);
    return () => clearTimeout(id);
  }, [notice]);

  const submit: Submit | undefined =
    state?.Writable && !api.mini && !at && !unreachable
      ? async (path, body) => {
          try {
            await postOwnerAction(path, body, state.Demo, api.headers, api.mini);
          } catch (error) {
            // A 403 can mean a stale decision as well as expired authentication.
            if (denied(error)) await refresh();
            throw error;
          }
          await refresh();
          notify(
            {
              request: "Заявка создана",
              answer: "Ответ принят",
              decide: "Решение записано",
              "decide/revoke": "Решение отозвано",
            }[path],
          );
        }
      : undefined;
  if (rejected || sheet === "login" || invalidKey) {
    return (
      <AuthCard
        mini={api.mini}
        login={login}
        invalid={!!ownerKey}
        cancel={invalidKey ? () => login("") : !rejected ? close : undefined}
      />
    );
  }
  const items = state && inboxItems(state);
  return (
    <div className="desk">
      {live.data && (
        <AppShell
          {...theme}
          screen={screen}
          count={items?.count ?? 0}
          diagnose={() => show("diagnostics")}
          streaming={streaming}
          updated={current.dataUpdatedAt || live.dataUpdatedAt}
          fetching={current.isFetching}
          refresh={refresh}
        />
      )}
      <main id="desk" tabIndex={-1}>
        {unreachable && (
          <div role="alert" className="banner amber">
            <WifiOff aria-hidden />
            Нет связи с сервером. {state && "Данные могут быть устаревшими."}
            <button onClick={() => void (live.data ? current : live).refetch()}>Повторить</button>
          </div>
        )}
        {at > 0 && (
          <div role="status" className="banner">
            Только чтение <Stamp at={at} />
            <button onClick={() => seek(0)}>Вернуться к текущим данным</button>
          </div>
        )}
        {!state && !unreachable && (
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
                {!at && !api.mini && !state.Writable && !ownerKey && (
                  <button onClick={() => show("login")}>Войти по ключу</button>
                )}
                {screen === "inbox" ? (
                  submit && (
                    <button
                      className="primary create"
                      disabled={!list(state.Projects).length}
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
            {screen === "inbox" && <ActionInbox state={state} items={items} submit={submit} />}
            {screen === "pipeline" && <LivePipeline state={state} project={project} select={select} />}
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
          connection={api}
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
