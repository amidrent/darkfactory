import {
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { createRoot } from "react-dom/client";
import {
  QueryClient,
  QueryClientProvider,
  useQuery,
} from "@tanstack/react-query";
import {
  Workflow,
  ListOrdered,
  Server,
  ChartGantt,
  BookOpen,
  BarChart3,
  Moon,
  Sun,
  SlidersHorizontal,
  Play,
  Pause,
  ChevronLeft,
  ChevronRight,
  History,
  Radio,
  Flag,
  HelpCircle,
  Activity,
  X,
  CornerDownRight,
  Download,
  Plus,
  KeyRound,
  LogOut,
  ShieldCheck,
  AlertTriangle,
  Clock3,
  RefreshCw,
  PauseCircle,
  ShieldAlert,
} from "lucide-react";
import {
  list,
  label,
  dur,
  tone,
  layers,
  numericID,
  pickDefaultRequest,
  sortRequests,
  taskStages,
  taskStatusSince,
  candidateGuard,
  parseScorecardWindow,
  type State,
  type Task,
  type Mark,
  type ScorecardReport,
  type ScorecardWindow,
} from "./model";
import "@fontsource/ibm-plex-sans/latin-400.css";
import "@fontsource/ibm-plex-sans/cyrillic-400.css";
import "@fontsource/ibm-plex-sans/cyrillic-600.css";
import "@fontsource/ibm-plex-sans/latin-600.css";
import "@fontsource/ibm-plex-mono/latin-400.css";
import "@fontsource/ibm-plex-mono/cyrillic-400.css";
import "./style.css";
import { Timeline, Ledger, Detail, Diagnostics, SpecReviewActions } from "./panels";
import { ScorecardContent } from "./scorecard";
import { postOwnerAction } from "./owner";
import { Switch, Status } from "./controls";
export { useUI, mini, Switch, Empty, Status };

const OWNER_KEY_STORAGE = "df_owner_key";
const LEGACY_OWNER_KEY_STORAGE = "df3_owner_key";
const tabs = {
  map: ["Схема", Workflow],
  queue: ["Очередь", ListOrdered],
  machines: ["Машины", Server],
  gantt: ["Гант", ChartGantt],
  book: ["Книга", BookOpen],
  scorecard: ["Модели", BarChart3],
} as const;
type Page = keyof typeof tabs;
const pages = Object.keys(tabs) as Page[],
  url = new URL(location.href),
  mini = url.pathname.startsWith("/miniapp/"),
  init = new URLSearchParams(url.hash.slice(1)).get("tgWebAppData") ?? "";
if (mini) history.replaceState(null, "", url.pathname + url.search);
const client = new QueryClient({
  defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
});
const readStorage = (key: string) => {
  try {
    return localStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
};
const writeStorage = (key: string, val: string) => {
  try {
    if (val) localStorage.setItem(key, val);
    else localStorage.removeItem(key);
    return true;
  } catch {
    // ignore storage restrictions
    return false;
  }
};
const readOwnerKey = () => {
  if (mini) return "";
  return (
    readStorage(OWNER_KEY_STORAGE) ||
    readStorage(LEGACY_OWNER_KEY_STORAGE)
  );
};
const persistOwnerKey = (nextKey: string) => {
  if (mini) return;
  if (nextKey) {
    if (writeStorage(OWNER_KEY_STORAGE, nextKey)) {
      writeStorage(LEGACY_OWNER_KEY_STORAGE, "");
    }
    return;
  }
  writeStorage(OWNER_KEY_STORAGE, "");
  writeStorage(LEGACY_OWNER_KEY_STORAGE, "");
};
const initial = url.searchParams.get("page") || readStorage("start");
function pref(name: string, fallback: string): [string, (v: string) => void] {
  const [v, set] = useState(readStorage(name) || fallback);
  return [
    v,
    (n) => {
      writeStorage(name, n);
      set(n);
    },
  ];
}
function Dialog({
  name,
  close,
  children,
}: {
  name: string;
  close: () => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = ref.current!,
      opener = document.activeElement;
    dialog.showModal();
    return () => {
      dialog.close();
      if (opener instanceof HTMLElement && opener.isConnected)
        opener.focus({ preventScroll: true });
    };
  }, []);
  return (
    <dialog
      ref={ref}
      aria-label={name}
      onCancel={close}
      onClick={(e) => {
        if (e.target === ref.current) close();
      }}
    >
      <article>
        <div className="line sticky top-0">
          <h2>{name}</h2>
          <button type="button" onClick={close} aria-label="Закрыть">
            <X />
          </button>
        </div>
        {children}
      </article>
    </dialog>
  );
}
function Empty({ children = "Нет записей" }: { children?: ReactNode }) {
  return <p className="empty">{children}</p>;
}
const Context = createContext<UI>(null!);
type WriteOpts = { stayOpen?: boolean; jumpToNew?: boolean };
type UI = {
  s: State;
  pro: boolean;
  project: string;
  at: number;
  liveNow: number;
  selectedReq: string;
  setSelectedReq: (id: string) => void;
  setPage: (p: Page) => void;
  open: (id: string, opts?: { jumpToNew?: boolean }) => void;
  clock: (t: number) => string;
  clockSec: (t: number) => string;
  refreshNow: () => void;
  refreshing: boolean;
  name: (id: string) => string;
  write: (path: string, body: object, opts?: WriteOpts) => Promise<void>;
  newJump: boolean;
};
const useUI = () => useContext(Context);
createRoot(document.getElementById("root")!).render(
  <QueryClientProvider client={client}>
    <App />
  </QueryClientProvider>,
);

function App() {
  const [page, setPage] = useState<Page>(
      pages.includes(initial as Page) ? (initial as Page) : "map",
    ),
    [theme, setTheme] = pref("theme", "graphite"),
    [mode, setMode] = pref("mode", "Простой"),
    [zone, setZone] = pref("zone", "UTC"),
    [size, setSize] = pref("size", "100"),
    [start, setStart] = pref("start", "map"),
    [data, setData] = useState(url.searchParams.get("mode") || ""),
    [token, setToken] = useState(readOwnerKey),
    [rememberKey, setRememberKey] = useState(true),
    [authError, setAuthError] = useState(""),
    [authBusy, setAuthBusy] = useState(false),
    [id, setOpenId] = useState(""),
    [newJump, setNewJump] = useState(false),
    [project, filter] = useState(""),
    [selectedReq, setSelectedReq] = useState(""),
    [at, seek] = useState(
      Math.max(0, Date.parse(url.searchParams.get("at") ?? "") || 0),
    ),
    [playing, play] = useState(false),
    [from, setFrom] = useState<number | "7d">(0),
    [scorecardWindow, setScorecardWindow] = useState<ScorecardWindow>(() =>
      parseScorecardWindow(url.searchParams.get("window")),
    ),
    [tickNow, setTickNow] = useState(() => Date.now());

  const open = (nextId: string, opts?: { jumpToNew?: boolean }) => {
    setAuthError("");
    setNewJump(Boolean(opts?.jumpToNew));
    setOpenId(nextId);
  };
  const close = () => {
    setAuthError("");
    setOpenId("");
  };

  const pro = mode === "Pro",
    auth = mini ? "tma " + init : token ? "Bearer " + token : "",
    headers: Record<string, string> = auth ? { Authorization: auth } : {},
    api = (path: string, time = 0, modeOverride?: string) => {
      const m = modeOverride ?? data;
      return `${mini ? "/miniapp" : ""}/api/${path}?${[
        m ? "mode=" + encodeURIComponent(m) : "",
        time ? "at=" + new Date(time).toISOString() : "",
        path !== "state"
          ? ""
          : from === "7d"
            ? "window=7d"
            : from && from < (time || Date.now())
              ? "from=" + new Date(from).toISOString()
              : "",
      ]
        .filter(Boolean)
        .join("&")}`;
    };

  const fetchState = async (
    t: number,
    tokOverride?: string,
    modeOverride?: string,
  ) => {
    const h: Record<string, string> = {};
    const effectiveAuth = mini
      ? "tma " + init
      : (tokOverride ?? token)
        ? "Bearer " + (tokOverride ?? token)
        : "";
    if (effectiveAuth) h.Authorization = effectiveAuth;
    const r = await fetch(api("state", t, modeOverride), { headers: h });
    if (!r.ok) throw Error(`HTTP ${r.status}`);
    return (await r.json()) as State;
  };

  const fetchScorecard = async (win: ScorecardWindow, t: number) => {
    const params = [
      data ? "mode=" + encodeURIComponent(data) : "",
      t ? "at=" + new Date(t).toISOString() : "",
      "window=" + encodeURIComponent(win),
    ]
      .filter(Boolean)
      .join("&");
    const r = await fetch(`${mini ? "/miniapp" : ""}/api/scorecard?${params}`, {
      headers,
    });
    if (!r.ok) throw Error(`HTTP ${r.status}`);
    return (await r.json()) as ScorecardReport;
  };

  const live = useQuery({
      queryKey: ["state", data, from, auth],
      queryFn: () => fetchState(0),
      refetchInterval: mini || data === "live" ? 15000 : false,
    }),
    past = useQuery({
      queryKey: ["past", at, data, from, auth],
      queryFn: () => fetchState(at),
      enabled: !!at,
    }),
    scorecard = useQuery({
      queryKey: ["scorecard", scorecardWindow, data, at, auth],
      queryFn: () => fetchScorecard(scorecardWindow, at),
      enabled: page === "scorecard" && Boolean(live.data || past.data),
      refetchInterval:
        page === "scorecard" && !at && (mini || data === "live")
          ? 15000
          : false,
    }),
    s =
      (mini || data === "live") && (live.isError || (at && past.isError))
        ? undefined
        : at
          ? past.data
          : live.data,
    marks = live.data?.History ?? [],
    idx = at ? marks.findLastIndex((m) => m.At <= at) : marks.length - 1;

  useEffect(() => {
    if (mini || !token || !live.data) return;
    if (live.data.Demo && !live.data.Writable) return;
    const canonical = readStorage(OWNER_KEY_STORAGE);
    const legacy = readStorage(LEGACY_OWNER_KEY_STORAGE);
    if (!canonical && legacy === token) {
      persistOwnerKey(token);
    } else if (canonical === token && legacy) {
      writeStorage(LEGACY_OWNER_KEY_STORAGE, "");
    }
  }, [token, live.data]);

  useEffect(() => {
    if (!data && live.data) {
      setData(live.data.Demo ? "demo" : "live");
      return;
    }
    if (mini) return;
    if (data === "demo") {
      const events = new EventSource(api("events"));
      events.onmessage = () => {
        void live.refetch();
        void client.invalidateQueries({ queryKey: ["scorecard"] });
      };
      return () => events.close();
    }
    if (data !== "live" || !auth) return;
    // EventSource cannot send the owner header. Never attach it to the URL.
    const stream = new AbortController();
    void (async () => {
      while (!stream.signal.aborted) {
        try {
          const res = await fetch(api("events"), {
            headers,
            signal: stream.signal,
          });
          if (!res.ok || !res.body) return;
          const reader = res.body.getReader();
          for (;;) {
            const chunk = await reader.read();
            if (chunk.done) break;
            void live.refetch({ cancelRefetch: false });
            void client.invalidateQueries({ queryKey: ["scorecard"] });
          }
        } catch {
          if (stream.signal.aborted) return;
        }
        await new Promise((resolve) => setTimeout(resolve, 3000));
      }
    })();
    return () => stream.abort();
  }, [data, live.data?.Demo, auth, from]);

  useEffect(() => {
    if (!playing) return;
    const next = marks[idx + 1];
    if (!next) {
      play(false);
      return;
    }
    const timer = setTimeout(() => seek(next.At), 700);
    return () => clearTimeout(timer);
  }, [playing, idx, marks]);

  useEffect(() => {
    const u = new URL(location.href);
    if (at) u.searchParams.set("at", new Date(at).toISOString());
    else u.searchParams.delete("at");
    if (data) u.searchParams.set("mode", data);
    history.replaceState(null, "", u);
  }, [at, data]);

  useLayoutEffect(() => {
    document.documentElement.dataset.theme = theme;
    document.documentElement.dataset.size = size;
  }, [theme, size]);

  useEffect(() => {
    const u = new URL(location.href);
    u.searchParams.set("page", page);
    history.replaceState(null, "", u);
    scrollTo(0, 0);
  }, [page]);

  useEffect(() => {
    if (at || s?.Demo) return;
    setTickNow(Date.now());
    const id = setInterval(() => setTickNow(Date.now()), 15000);
    return () => clearInterval(id);
  }, [at, s?.Demo]);

  const liveNow = at || s?.Demo ? (s?.At ?? tickNow) : Math.max(s?.At ?? 0, tickNow);

  const clock = (t: number) =>
      new Date(t).toLocaleTimeString("ru", {
        hour: "2-digit",
        minute: "2-digit",
        timeZone: zone,
      }),
    clockSec = (t: number) =>
      new Date(t).toLocaleTimeString("ru", {
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
        timeZone: zone,
      }),
    stamp = (t: number) =>
      new Date(t).toLocaleString("ru", {
        day: "2-digit",
        month: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        timeZone: zone,
      }),
    refreshNow = () => {
      go(-1);
      setTickNow(Date.now());
      void live.refetch();
      void client.invalidateQueries({ queryKey: ["scorecard"] });
    },
    name = (pid: string) => {
      const p = s?.Projects?.[pid];
      return p ? `№${p.Rank}  ${p.Name}` : pid;
    };

  const applyOwnerKey = async (
    rawKey: string,
    persist: boolean,
    closeModal: boolean,
  ) => {
    if (mini) return;
    const cleaned = rawKey.trim();
    if (!cleaned) {
      setAuthError("Введите ключ владельца.");
      return;
    }
    setAuthBusy(true);
    setAuthError("");
    try {
      const nextState = await fetchState(0, cleaned);
      persistOwnerKey(persist ? cleaned : "");
      const nextAuth = "Bearer " + cleaned;
      const nextMode = data || (nextState.Demo ? "demo" : "live");
      client.setQueryData(["state", data, from, nextAuth], nextState);
      if (nextMode !== data) {
        client.setQueryData(["state", nextMode, from, nextAuth], nextState);
      }
      setToken(cleaned);
      if (closeModal) close();
    } catch {
      setAuthError("Ключ отклонён сервером. Проверьте DF_OWNER_KEY.");
    } finally {
      setAuthBusy(false);
    }
  };

  const logoutOwner = () => {
    if (mini) return;
    persistOwnerKey("");
    setToken("");
    setAuthError("");
    client.clear();
  };

  const write = async (
    path: string,
    body: object,
    opts?: WriteOpts,
  ) => {
    if (!s?.Writable || at || mini) throw Error();
    const prevReqIds = new Set(Object.keys(s.Requests ?? {}));
    await postOwnerAction(path, body, s.Demo, headers);
    const refetched = await live.refetch();
    const updated = refetched.data;
    if (path === "request" && updated?.Requests) {
      const added = Object.keys(updated.Requests)
        .filter((k) => !prevReqIds.has(k))
        .sort((a, b) => numericID(b) - numericID(a))[0];
      if (added) {
        setSelectedReq(added);
        if (opts?.jumpToNew) {
          filter("");
          setPage("map");
        }
      }
    }
    if (!opts?.stayOpen) close();
  };

  const go = (n: number) => {
    seek(marks[n]?.At ?? 0);
    play(false);
    close();
  };
  const changeData = (v: string) => {
    setData(v);
    setSelectedReq("");
    go(-1);
    filter("");
    setFrom(0);
  };
  const download = async () => {
    const res = await fetch(api("snapshot", at), { headers });
    if (!res.ok) return;
    const a = document.createElement("a");
    a.href = URL.createObjectURL(await res.blob());
    a.download = "darkfactory.html";
    a.click();
    URL.revokeObjectURL(a.href);
  };

  const showInlineAuth = !s && !mini && (at ? past : live).isError;
  const canCreate = Boolean(s?.Writable && !at && !mini);
  const readyQueueCount = (s?.Queue ?? []).filter(
    (q) => !q.Needs?.length && (!project || s?.Tasks?.[q.ID]?.Project === project),
  ).length;

  return (
    <>
      <header>
        <div className="brand">
          <i />
          <b>Darkfactory</b>
          <span>{data === "demo" ? "Демо" : "Книга"}</span>
        </div>
        <nav className="switch">
          {pages.map((p) => {
            const [tabName, Icon] = tabs[p];
            return (
              <button
                key={p}
                type="button"
                aria-current={p === page ? "page" : undefined}
                onClick={() => setPage(p)}
              >
                <span className="navIconWrap">
                  <Icon />
                  {p === "queue" && readyQueueCount > 0 && (
                    <span className="navBadge mobileOnly" aria-hidden="true">
                      {readyQueueCount > 99 ? "99+" : readyQueueCount}
                    </span>
                  )}
                </span>
                {tabName}
                {p === "queue" && readyQueueCount > 0 && (
                  <span className="navBadge desktopOnly" aria-hidden="true">
                    {readyQueueCount > 99 ? "99+" : readyQueueCount}
                  </span>
                )}
              </button>
            );
          })}
        </nav>
        <div className="tools">
          <Switch options={["Простой", "Pro"]} value={mode} change={setMode} />
          <button
            type="button"
            aria-label="Сменить тему"
            onClick={() => setTheme(theme === "light" ? "graphite" : "light")}
          >
            {theme === "light" ? <Moon /> : <Sun />}
          </button>
          <button
            type="button"
            aria-label="Настройки"
            onClick={() => open("settings")}
          >
            <SlidersHorizontal />
          </button>
        </div>
      </header>

      {id === "settings" && (
        <Dialog name="Настройки" close={close}>
          <div className="pad stack">
            <label>
              Стартовый экран
              <select value={start} onChange={(e) => setStart(e.target.value)}>
                {pages.map((p) => (
                  <option key={p} value={p}>
                    {tabs[p][0]}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Размер текста
              <Switch
                options={["A−", "100%", "A+"]}
                value={size === "90" ? "A−" : size === "110" ? "A+" : "100%"}
                change={(v) =>
                  setSize(v === "A−" ? "90" : v === "A+" ? "110" : "100")
                }
              />
            </label>
            <label>
              Часовой пояс
              <select value={zone} onChange={(e) => setZone(e.target.value)}>
                {[
                  "UTC",
                  "Europe/Minsk",
                  "Europe/Moscow",
                  "Asia/Tbilisi",
                  "Asia/Almaty",
                ].map((v) => (
                  <option key={v}>{v}</option>
                ))}
              </select>
            </label>
            <Switch
              value={data === "demo" ? "Демо" : "Рабочие данные"}
              options={["Демо", "Рабочие данные"]}
              change={(v) => changeData(v === "Демо" ? "demo" : "live")}
            />
            {!mini && (
              <>
                {token && (
                  <div className="ownerBar">
                    <span className="flex items-center gap-2">
                      <i className="led green" />
                      <b>Доступ владельца активен</b>
                    </span>
                    <button
                      type="button"
                      onClick={logoutOwner}
                      aria-label="Выйти"
                    >
                      <LogOut /> Выйти
                    </button>
                  </div>
                )}
                <form
                  className="stack"
                  onSubmit={(e) => {
                    e.preventDefault();
                    const form = new FormData(e.currentTarget);
                    void applyOwnerKey(
                      String(form.get("key") ?? ""),
                      rememberKey,
                      true,
                    );
                  }}
                >
                  <label>
                    Ключ владельца
                    <input
                      name="key"
                      type="password"
                      autoComplete="off"
                      placeholder={token ? "•••••••• (введите новый для замены)" : "DF_OWNER_KEY"}
                    />
                  </label>
                  <label className="checkRow">
                    <input
                      type="checkbox"
                      checked={rememberKey}
                      onChange={(e) => setRememberKey(e.target.checked)}
                    />
                    <span>Запомнить ключ в браузере</span>
                  </label>
                  <button className="key" disabled={authBusy}>
                    {authBusy ? "Проверяем…" : "Применить"}
                  </button>
                  {authError && (
                    <p role="alert" className="red">
                      {authError}
                    </p>
                  )}
                </form>
                {s && (
                  <button type="button" onClick={download}>
                    <Download /> HTML-срез
                  </button>
                )}
              </>
            )}
          </div>
        </Dialog>
      )}

      {showInlineAuth ? (
        <main className="authWrap">
          <section className="authCard">
            <div className="authHead">
              <div className="brand">
                <i />
                <b>Darkfactory</b>
                <span>Вход владельца</span>
              </div>
              <p>
                Рабочая книга защищена ключом. Введите{" "}
                <code>DF_OWNER_KEY</code>, чтобы открыть живую обсерваторию.
              </p>
            </div>
            <form
              className="stack"
              onSubmit={(e) => {
                e.preventDefault();
                const form = new FormData(e.currentTarget);
                void applyOwnerKey(
                  String(form.get("key") ?? ""),
                  rememberKey,
                  false,
                );
              }}
            >
              <label>
                Ключ владельца
                <input
                  name="key"
                  type="password"
                  autoComplete="off"
                  autoFocus
                  required
                  placeholder="Вставьте ключ владельца"
                />
              </label>
              <label className="checkRow">
                <input
                  type="checkbox"
                  checked={rememberKey}
                  onChange={(e) => setRememberKey(e.target.checked)}
                />
                <span>Запомнить ключ в этом браузере</span>
              </label>
              {authError && (
                <p role="alert" className="red">
                  {authError}
                </p>
              )}
              <div className="authActions">
                <button className="key primaryKey" disabled={authBusy}>
                  <KeyRound />
                  {authBusy ? "Проверяем…" : "Войти"}
                </button>
                <button
                  type="button"
                  onClick={() => changeData("demo")}
                >
                  Демо-данные
                </button>
              </div>
            </form>
          </section>
        </main>
      ) : !s ? (
        <Empty>
          {(at ? past : live).isError
            ? "Нет доступа к книге. Проверьте источник и ключ владельца."
            : "Загружаем книгу…"}
        </Empty>
      ) : (
        <Context.Provider
          value={{
            s,
            pro,
            project,
            at,
            liveNow,
            selectedReq,
            setSelectedReq,
            setPage,
            open,
            clock,
            clockSec,
            refreshNow,
            refreshing: live.isFetching,
            name,
            write,
            newJump,
          }}
        >
          <main>
            <div className="heading">
              <div className="headingTitle">
                <h1>{tabs[page][0]}</h1>
                {page === "queue" && (
                  <span className="queueSubtitle">
                    <Clock3 aria-hidden="true" />
                    Время в статусе
                  </span>
                )}
              </div>
              <div className="tools">
                {canCreate && (page === "map" || page === "queue") && (
                  <button
                    type="button"
                    className="key accentKey"
                    aria-label="Новая задача"
                    onClick={() => open("new", { jumpToNew: true })}
                  >
                    <Plus />
                    <span className="wide">Новая задача</span>
                  </button>
                )}
                {pro && (
                  <button
                    type="button"
                    className="key"
                    aria-label="Диагностика"
                    onClick={() => open("diag")}
                  >
                    <Activity />
                    <span className="wide">Диагностика</span>
                  </button>
                )}
                {page !== "scorecard" && (
                  <select
                    aria-label="Проект"
                    value={project}
                    onChange={(e) => filter(e.target.value)}
                  >
                    <option value="">Все проекты</option>
                    {list(s.Projects)
                      .sort((a, b) => a.Rank - b.Rank)
                      .map((p) => (
                        <option key={p.ID} value={p.ID}>
                          {name(p.ID)}
                        </option>
                      ))}
                  </select>
                )}
              </div>
            </div>
            <Transport
              {...{ marks, idx, playing, go, at }}
              toggle={() => {
                if (!playing && idx === marks.length - 1) go(0);
                play(!playing);
              }}
            />
            {!mini && <SpecReviewActions key={`${data}:${at}:${project}`} />}
            {page === "map" ? (
              <MapView />
            ) : page === "queue" ? (
              <Queue />
            ) : page === "book" ? (
              <Ledger filter={filter} />
            ) : page === "scorecard" ? (
              <ScorecardContent
                window={scorecardWindow}
                onWindowChange={setScorecardWindow}
                report={scorecard.data}
                loading={scorecard.isLoading}
                error={scorecard.isError}
                formatStamp={stamp}
              />
            ) : (
              <Timeline machines={page === "machines"} />
            )}
          </main>
          {id === "diag" ? (
            <Dialog name="Диагностика" close={close}>
              <Diagnostics {...{ from, setFrom }} />
            </Dialog>
          ) : id && id !== "settings" ? (
            <Dialog name={id === "new" ? "Новая задача" : id} close={close}>
              <Detail id={id} />
            </Dialog>
          ) : null}
        </Context.Provider>
      )}
    </>
  );
}

function Transport({
  marks,
  idx,
  playing,
  go,
  toggle,
  at,
}: {
  marks: Mark[];
  idx: number;
  playing: boolean;
  go: (n: number) => void;
  toggle: () => void;
  at: number;
}) {
  const { s, pro, clock, clockSec, refreshNow, refreshing } = useUI(),
    fail = marks.findLastIndex((m) =>
      ["rework", "fail", "timeout", "failure"].includes(m.Kind),
    );
  return (
    <section className="transport">
      <button
        type="button"
        className="play key"
        disabled={marks.length < 2}
        aria-label={playing ? "Пауза" : "Воспроизвести"}
        onClick={toggle}
      >
        {playing ? <Pause /> : <Play />}
      </button>
      <button
        type="button"
        aria-label="Назад"
        disabled={idx < 1}
        onClick={() => go(idx - 1)}
      >
        <ChevronLeft />
      </button>
      <code title={clockSec(s.At)}>{pro ? clockSec(s.At) : clock(s.At)}</code>
      <button
        type="button"
        aria-label="Вперёд"
        disabled={idx >= marks.length - 1}
        onClick={() => go(idx + 1)}
      >
        <ChevronRight />
      </button>
      <input
        aria-label="История"
        type="range"
        min="0"
        max={Math.max(0, marks.length - 1)}
        value={Math.max(0, idx)}
        onChange={(e) => go(+e.target.value)}
      />
      <button
        type="button"
        aria-label="К сбою"
        disabled={fail < 0}
        onClick={() => go(fail)}
      >
        <History />
        <span className="wide">К сбою</span>
      </button>
      <button
        type="button"
        aria-label="Сейчас"
        className={"nowBtn" + (!at ? " green" : "")}
        onClick={refreshNow}
      >
        {!at ? (
          <RefreshCw className={refreshing ? "spin" : ""} />
        ) : (
          <Radio />
        )}
        <span className="nowLabel">Сейчас</span>
      </button>
    </section>
  );
}

function MapView() {
  const { s, project, name, open, selectedReq, setSelectedReq } = useUI(),
    allTasks = list(s.Tasks),
    allRuns = list(s.Runs),
    allChecks = list(s.Checks),
    allProofs = list(s.Proofs),
    allQuestions = list(s.Questions),
    requests = sortRequests(
      list(s.Requests).filter((r) => !project || r.Project === project),
      allTasks,
      allRuns,
    ),
    r =
      requests.find((req) => req.ID === selectedReq) ??
      pickDefaultRequest(requests, allTasks, allRuns),
    tasks = allTasks
      .filter((t) => t.Request === r?.ID)
      .sort((a, b) => numericID(a.ID) - numericID(b.ID)),
    singleTask = tasks.length === 1 ? tasks[0] : null,
    singleStages = singleTask
      ? taskStages(singleTask, allRuns, allChecks, allProofs, s.At)
      : [],
    cols = layers(tasks),
    tall = singleTask ? 1 : Math.max(1, ...cols.map((c) => c.length)),
    stageColCount = singleTask ? singleStages.length : cols.length,
    ref = useRef<HTMLDivElement>(null),
    [paths, setPaths] = useState<string[]>([]);

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const draw = () => {
      const base = el.getBoundingClientRect(),
        next: string[] = [];
      const connect = (fromID: string, toID: string) => {
        const src = document.getElementById(fromID)?.getBoundingClientRect();
        const target = document.getElementById(toID)?.getBoundingClientRect();
        if (!src || !target) return;
        const x = src.right - base.left,
          y = src.top + src.height / 2 - base.top,
          a = target.left - base.left,
          b = target.top + target.height / 2 - base.top,
          m = (x + a) / 2;
        next.push(`M${x} ${y} C${m} ${y} ${m} ${b} ${a} ${b}`);
      };
      if (singleTask) {
        const stageIds = [
          singleTask.ID,
          `${singleTask.ID}-l1`,
          `${singleTask.ID}-l2`,
          `${singleTask.ID}-proof`,
        ];
        for (let i = 0; i < stageIds.length - 1; i++) {
          connect(stageIds[i], stageIds[i + 1]);
        }
      } else {
        for (const t of tasks) {
          for (const d of t.Deps ?? []) {
            connect(d, t.ID);
          }
        }
      }
      setPaths(next);
    };
    const obs = new ResizeObserver(draw);
    obs.observe(el);
    draw();
    return () => obs.disconnect();
  }, [s, r?.ID, singleTask?.ID]);

  if (!r) return <Empty />;

  const openQuestionsForReq = allQuestions.filter(
    (q) => q.Status === "open" && tasks.some((t) => t.ID === q.Task),
  );

  const card = (t: Task, small = false) => {
    const runs = allRuns.filter((a) => a.Task === t.ID),
      time = runs.reduce((v, a) => v + (a.End || s.At) - a.Start, 0),
      lastRun = [...runs].sort((a, b) => a.Start - b.Start).at(-1),
      stages = taskStages(t, allRuns, allChecks, allProofs, s.At),
      proof = allProofs.find((p) => p.Task === t.ID),
      openQ = allQuestions.find((q) => q.Task === t.ID && q.Status === "open"),
      modelTag = lastRun
        ? [lastRun.Provider || lastRun.Family, lastRun.Model]
            .filter(Boolean)
            .join("/")
        : "";
    return (
      <button
        type="button"
        id={small ? undefined : t.ID}
        key={t.ID}
        className={"node key " + tone(t.Status)}
        onClick={() => open(t.ID)}
      >
        <span className="nodeTop">
          <i className={"led " + tone(t.Status)} />
          <code>{t.ID}</code>
          {t.SHA && <code className="shaChip">{t.SHA.slice(0, 7)}</code>}
          {openQ && (
            <span className="qChip" title="Требуется решение владельца">
              {openQ.ID}
            </span>
          )}
          <span className="priority">
            <Flag />
            {t.Priority}
          </span>
        </span>
        <strong>{t.Title}</strong>
        <div className="stagePips" aria-hidden="true">
          {stages.map((st) => (
            <span key={st.key} className={"stagePip " + tone(st.status)}>
              <i className={"led " + tone(st.status)} />
              {st.short}
            </span>
          ))}
        </div>
        <span className="meta">
          {label(t.Role)}
          {modelTag ? " · " + modelTag : ""}
          {time ? " · " + dur(time) : ""}
          {proof ? ` · ${proof.ID}` : ""}
        </span>
        <Status status={t.Status} />
      </button>
    );
  };

  return (
    <section>
      <div className="line wrap reqHead">
        <div className="reqInfo">
          <small className="reqMetaLine">
            <span>{name(r.Project)}</span>
            <span>·</span>
            <code>{r.ID}</code>
            {r.Profile && (
              <span className="profileTag">{r.Profile}</span>
            )}
            <Status status={r.Status} />
          </small>
          <h2>{r.Title}</h2>
          <p>{r.Outcome}</p>
        </div>
        <select
          aria-label="Просьба"
          value={r.ID}
          onChange={(e) => setSelectedReq(e.target.value)}
        >
          {requests.map((a) => (
            <option key={a.ID} value={a.ID}>
              {a.ID} · {label(a.Status)} · {a.Title}
            </option>
          ))}
        </select>
      </div>
      {openQuestionsForReq.length > 0 && (
        <div className="alertStrip">
          <AlertTriangle />
          <span>
            Нужно решение владельца:{" "}
            {openQuestionsForReq.map((q) => (
              <button
                key={q.ID}
                type="button"
                className="key inlineDecisionBtn"
                onClick={() => open(q.Task || q.ID)}
              >
                {q.ID} ({q.Task}) · Ответить
              </button>
            ))}
          </span>
        </div>
      )}
      {tasks.length ? (
        <>
          <div className="circuit">
            <div
              className={"diagram" + (singleTask ? " singlePipeline" : "")}
              ref={ref}
              style={{
                minHeight: `calc(${tall} * var(--pitch))`,
                minWidth: `calc(${stageColCount} * var(--span))`,
              }}
            >
              <svg aria-hidden="true">
                {paths.map((p, i) => (
                  <path d={p} key={i} />
                ))}
              </svg>
              {singleTask
                ? singleStages.map((st, idx) => {
                    const nodeId =
                      idx === 0
                        ? singleTask.ID
                        : `${singleTask.ID}-${st.key}`;
                    const openQ =
                      idx === 0
                        ? allQuestions.find(
                            (q) =>
                              q.Task === singleTask.ID && q.Status === "open",
                          )
                        : undefined;
                    return (
                      <div className="column" key={st.key}>
                        <span className="colHead">
                          Этап {idx + 1} · {st.name}
                        </span>
                        <button
                          type="button"
                          id={nodeId}
                          className={"node key " + tone(st.status)}
                          onClick={() => open(singleTask.ID)}
                        >
                          <span className="nodeTop">
                            <i className={"led " + tone(st.status)} />
                            <code>
                              {idx === 0 ? singleTask.ID : st.short.toUpperCase()}
                            </code>
                            {st.sha && (
                              <code className="shaChip">
                                {st.sha.slice(0, 7)}
                              </code>
                            )}
                            {openQ && <span className="qChip">{openQ.ID}</span>}
                          </span>
                          <strong>
                            {idx === 0 ? singleTask.Title : st.name}
                          </strong>
                          <span className="meta">
                            {st.meta}
                            {st.duration ? " · " + dur(st.duration) : ""}
                          </span>
                          <Status status={st.status} />
                        </button>
                      </div>
                    );
                  })
                : cols.map((c, idx) => (
                    <div className="column" key={c[0].ID}>
                      <span className="colHead">Этап {idx + 1}</span>
                      {c.map((t) => card(t))}
                    </div>
                  ))}
            </div>
          </div>
          <div className="mobileList">
            {tasks.map((t) => card(t, true))}
          </div>
          <div className="line wrap">
            <span className="flex items-center gap-2">
              <ShieldCheck />
              Готово · {tasks.filter((t) => t.Status === "done").length} из{" "}
              {tasks.length}
            </span>
            <span className="muted">
              {singleTask
                ? `Конвейер · 4 стадии · ${singleTask.Profile || r.Profile || "feature"}`
                : `Этапы · ${cols.length}`}
            </span>
          </div>
        </>
      ) : (
        <Empty>Задачи ещё не запланированы</Empty>
      )}
    </section>
  );
}

function Queue() {
  const {
      s,
      name,
      project,
      open,
      pro,
      clock,
      clockSec,
      liveNow,
      setSelectedReq,
      setPage,
    } = useUI(),
    [help, show] = useState(false),
    explainRef = useRef<HTMLDivElement>(null),
    rows = (s.Queue ?? []).filter(
      (r) => !project || s.Tasks?.[r.ID]?.Project === project,
    ),
    dev = list(s.Queues).filter((q) => q.Chosen !== q.Expected),
    recentReqs = sortRequests(
      list(s.Requests).filter((r) => !project || r.Project === project),
      list(s.Tasks),
      list(s.Runs),
    ).slice(0, 6),
    authWarnings = s.auth_warnings ?? [],
    memGuards = s.mem_guards ?? [],
    visibleAuth = pro
      ? authWarnings
      : authWarnings.filter((w) => w.severity === "crit"),
    visibleMem = pro
      ? memGuards
      : memGuards.filter((g) => g.severity === "crit");

  useEffect(() => {
    if (!help) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") show(false);
    };
    const onPointer = (e: MouseEvent) => {
      if (
        explainRef.current &&
        e.target instanceof Node &&
        !explainRef.current.contains(e.target)
      ) {
        show(false);
      }
    };
    document.addEventListener("keydown", onKey);
    document.addEventListener("mousedown", onPointer);
    return () => {
      document.removeEventListener("keydown", onKey);
      document.removeEventListener("mousedown", onPointer);
    };
  }, [help]);

  return (
    <>
      {(visibleAuth.length > 0 || visibleMem.length > 0) && (
        <section
          className="guardBanner"
          aria-label="Охранники доступа и памяти"
        >
          {visibleAuth.map((w) => (
            <div
              key={`${w.provider}-${w.code}`}
              className={"guardBannerRow " + (w.severity === "crit" ? "red" : "amber")}
            >
              <ShieldAlert aria-hidden="true" />
              <code>{w.provider}</code>
              <span className="guardMsg">{w.message}</span>
              {pro && w.checked_at > 0 && (
                <code className="muted">{clockSec(w.checked_at)}</code>
              )}
            </div>
          ))}
          {visibleMem.map((g) => (
            <div
              key={`${g.machine}-${g.code}`}
              className={"guardBannerRow " + (g.severity === "crit" ? "red" : "amber")}
            >
              <PauseCircle aria-hidden="true" />
              <code>{g.machine}</code>
              <span className="guardMsg">{g.message}</span>
              {pro && g.at > 0 && (
                <code className="muted">{clockSec(g.at)}</code>
              )}
            </div>
          ))}
        </section>
      )}
      {pro && (
        <section className="line wrap resourceStrip">
          <span>
            <b>Мест · {s.Slots || "—"}</b>
          </span>
          <span>Свободно · {s.Free ? `${s.Free} МиБ` : "—"}</span>
          {s.Quota && Object.keys(s.Quota).length > 0 ? (
            Object.entries(s.Quota).map(([k, v]) => (
              <span
                key={k}
                className={"quotaChip" + (v < 10 ? " warnChip" : "")}
              >
                <code>{k}</code> · <b className={v < 10 ? "red" : ""}>{v}%</b>
              </span>
            ))
          ) : (
            <span className="muted">Квота обновляется</span>
          )}
        </section>
      )}
      {[false, true].map((dep) => {
        const group = rows.filter((v) => !!v.Needs?.length === dep);
        return (
          <section key={String(dep)} className="queueSection">
            <div className="line queueHead">
              <h2>
                {dep ? "Зависимости" : "Кандидаты на запуск"}{" "}
                <code className="queueCount">{group.length}</code>
              </h2>
              {!dep && (
                <div className="explainWrap" ref={explainRef}>
                  <button
                    type="button"
                    className="explainBtn"
                    aria-label="Как выбирают"
                    aria-expanded={help}
                    aria-controls="queue-explain-popover"
                    onClick={() => show((v) => !v)}
                  >
                    <HelpCircle />
                    <span>Как выбирают</span>
                  </button>
                  {help && (
                    <div
                      id="queue-explain-popover"
                      role="region"
                      aria-label="Правила выбора кандидатов"
                      className="explainPopover"
                    >
                      <div className="explainPopoverHead">
                        <b>Порядок планировщика Darkfactory</b>
                        <button
                          type="button"
                          aria-label="Закрыть подсказку"
                          onClick={() => show(false)}
                        >
                          <X />
                        </button>
                      </div>
                      <ol className="explainList">
                        <li>
                          <b>Восстановление</b> — задачи <code>recovery</code> с
                          подтверждённым Book Proof отката идут первыми.
                        </li>
                        <li>
                          <b>Эффективный приоритет</b> — <code>P1..P5</code> с
                          наследованием приоритета от зависимых задач (boost).
                        </li>
                        <li>
                          <b>Ранг проекта</b> — порядок <code>№1..№9</code> в
                          портфеле.
                        </li>
                        <li>
                          <b>FIFO и номер</b> — более раннее время создания и
                          номер задачи.
                        </li>
                        <li>
                          <b>Охранники запуска</b> — <code>mem-guard</code>{" "}
                          (ОЗУ ≥ (активные + 1) × слот), лимит слотов,
                          эксклюзивная ветка, квота провайдера ≥ 5% и
                          независимая пара L2.
                        </li>
                      </ol>
                    </div>
                  )}
                </div>
              )}
            </div>
            {group.length ? (
              group.map((v) => {
                const t = s.Tasks?.[v.ID];
                if (!t) return null;
                const since = taskStatusSince(t, s.status_since);
                const ageMs = since > 0 ? Math.max(0, liveNow - since) : 0;
                const guard = candidateGuard(v, s, pro);
                const proj = s.Projects?.[t.Project];
                return (
                  <button
                    type="button"
                    className="row queueItem"
                    key={t.ID}
                    onClick={() => open(t.ID)}
                  >
                    <code className="queueRank">
                      {dep ? <CornerDownRight /> : v.Rank}
                    </code>
                    <span className="queueBody">
                      <span className="queueTopLine">
                        <code className="queueId">{t.ID}</code>
                        {v.Priority <= 2 ? (
                          <span
                            className={
                              "queuePrio " + (v.Priority === 1 ? "red" : "amber")
                            }
                          >
                            <Flag aria-hidden="true" />
                            {v.Priority}
                          </span>
                        ) : (
                          <span className="queuePrio muted">
                            {pro ? `P${v.Priority}` : "—"}
                          </span>
                        )}
                        {v.Recovery && (
                          <span className="queueTag amber">Восстановление</span>
                        )}
                        {v.Boost && (
                          <span className="queueTag amber">
                            Поднята для {v.Boost}
                          </span>
                        )}
                        <span className="queueProj">
                          {name(t.Project)}
                          <ChevronRight aria-hidden="true" />
                        </span>
                      </span>
                      <strong className="queueTitle">{t.Title}</strong>
                      {dep && v.Needs?.length ? (
                        <span className="guardBadge warn">
                          <CornerDownRight aria-hidden="true" />
                          <span>← {v.Needs.join(", ")}</span>
                        </span>
                      ) : guard ? (
                        <span className={"guardBadge " + guard.severity}>
                          <PauseCircle aria-hidden="true" />
                          <span>{guard.text}</span>
                        </span>
                      ) : null}
                      <span className="queueFoot">
                        <span className="statusAge">
                          <Clock3 aria-hidden="true" />
                          {dur(ageMs)}
                        </span>
                        {pro && (
                          <span className="queueProMeta">
                            <code>P{v.Priority}</code>
                            {proj ? ` · ранг №${proj.Rank}` : ""}
                            {t.Profile ? ` · ${t.Profile}` : ""}
                            {since > 0 ? ` · с ${clockSec(since)}` : ""}
                          </span>
                        )}
                      </span>
                    </span>
                  </button>
                );
              })
            ) : (
              <Empty>
                {dep
                  ? "Нет задач, ожидающих зависимости"
                  : "Очередь свободна — активных кандидатов на запуск нет"}
              </Empty>
            )}
          </section>
        );
      })}
      {rows.length === 0 && recentReqs.length > 0 && (
        <section>
          <div className="line">
            <h2>Последние просьбы · {recentReqs.length}</h2>
          </div>
          {recentReqs.map((req) => (
            <button
              type="button"
              className="row"
              key={req.ID}
              onClick={() => {
                setSelectedReq(req.ID);
                setPage("map");
              }}
            >
              <code>{req.ID}</code>
              <span>
                <b>{req.Title}</b>
                <small>
                  {name(req.Project)}
                  {req.Profile ? ` · ${req.Profile}` : ""}
                </small>
              </span>
              <Status status={req.Status} />
              <ChevronRight />
            </button>
          ))}
        </section>
      )}
      {pro && (
        <section>
          <h2 className="line">Отклонения от очереди</h2>
          {dev.length ? (
            dev.map((q) => (
              <p className="pad" key={q.At}>
                {clock(q.At)} · {q.Chosen} вместо {q.Expected}
              </p>
            ))
          ) : (
            <Empty>Отклонений нет</Empty>
          )}
        </section>
      )}
    </>
  );
}
