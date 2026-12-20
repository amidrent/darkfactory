import { useEffect, useState } from "react";
import { Activity, BookOpen, Inbox, Moon, RefreshCw, SlidersHorizontal, Sun } from "lucide-react";

export const screens = {
  inbox: "Требует тебя",
  pipeline: "Живой конвейер",
  book: "Книга и метрики",
};
export type Screen = keyof typeof screens;
const links = [
  ["inbox", "Входящие", Inbox],
  ["pipeline", "Конвейер", Activity],
  ["book", "Книга", BookOpen],
] as const;
function currentScreen(): Screen {
  const key = location.hash.slice(1);
  return key === "book" || key === "pipeline" ? key : "inbox";
}
export function useScreen() {
  const [screen, set] = useState(currentScreen);
  useEffect(() => {
    function change() {
      set(currentScreen());
      document.getElementById("desk")?.focus({ preventScroll: true });
      window.scrollTo(0, 0);
    }
    window.addEventListener("hashchange", change);
    return () => window.removeEventListener("hashchange", change);
  }, []);
  return screen;
}

function Freshness({
  updated,
  streaming,
  refresh,
  fetching,
}: {
  updated: number;
  streaming: boolean;
  refresh: () => void;
  fetching: boolean;
}) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, []);
  const seconds = Math.max(0, Math.floor((now - updated) / 1000));
  const status = `Обновлено ${seconds}с назад`;
  return (
    <button
      className="fresh plain"
      aria-label={`Обновить. ${status}`}
      disabled={fetching}
      onClick={refresh}
      title={status}
    >
      <span className={streaming ? "dot connected" : "dot"} />
      <span className="sync-copy">
        Обновлено <span className="num">{seconds}с</span> назад
      </span>
      <RefreshCw aria-hidden />
    </button>
  );
}

export function AppShell({
  screen,
  count,
  diagnose,
  dark,
  toggle,
  ...sync
}: {
  screen: Screen;
  count: number;
  diagnose: () => void;
  dark: boolean;
  toggle: () => void;
  updated: number;
  streaming: boolean;
  refresh: () => void;
  fetching: boolean;
}) {
  const name = dark ? "Светлая" : "Тёмная";
  return (
    <header className="mast">
      <a
        className="skip"
        href="#desk"
        onClick={(e) => {
          e.preventDefault();
          document.getElementById("desk")?.focus();
        }}
      >
        К содержанию
      </a>
      <div className="brand flex items-center gap-2" translate="no">
        <svg width="30" height="26" viewBox="0 0 32 28" fill="currentColor" aria-hidden>
          <path d="M7 2h13a12 12 0 0 1 10.4 6H5zM4 11h27.6a12 12 0 0 1 0 6H2zM1 20h29.4A12 12 0 0 1 20 26H0z" />
        </svg>
        Darkfactory
      </div>
      <nav aria-label="Разделы">
        {links.map(([id, short, Icon]) => (
          <a key={id} href={`#${id}`} aria-current={screen === id ? "page" : undefined}>
            <span className="nav-icon">
              <Icon aria-hidden />
            </span>
            <span className="long">{screens[id]}</span>
            <span className="short">{short}</span>
            {id === "inbox" && <span className="count num">{count}</span>}
          </a>
        ))}
      </nav>
      <div className="toolbar flex items-center">
        <Freshness {...sync} />
        <button className="icon-button plain" aria-label={name} title={name} onClick={toggle}>
          {dark ? <Sun aria-hidden /> : <Moon aria-hidden />}
        </button>
        <button
          className="plain diag"
          aria-haspopup="dialog"
          aria-label="Диагностика и время"
          title="Диагностика и время"
          onClick={diagnose}
        >
          <SlidersHorizontal aria-hidden />
          <span>Диагностика</span>
        </button>
      </div>
    </header>
  );
}
