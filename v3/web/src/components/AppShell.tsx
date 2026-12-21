import { useEffect, useState } from "react";
import { Activity, BookOpen, Inbox, Moon, RefreshCw, SlidersHorizontal, Sun } from "lucide-react";
import { modes, palettes, type Palette, type ThemeMode } from "../theme";
import { Segments, Sheet } from "./Shared";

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
  const status = `Обновлено ${seconds}с назад. ${streaming ? "Поток подключён" : "Нет активного потока"}`;
  return (
    <button
      className="fresh plain"
      aria-label={`${fetching ? "Обновляем данные…" : "Обновить."} ${status}`}
      aria-busy={fetching}
      disabled={fetching}
      onClick={refresh}
      title={status}
    >
      <span className={streaming ? "dot connected" : "dot"} />
      <span className="sync-copy">
        {fetching ? (
          "Обновляем данные…"
        ) : (
          <>
            Обновлено <span className="num">{seconds}с</span> назад
          </>
        )}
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
  palette,
  setPalette,
  mode,
  setMode,
  ...sync
}: {
  screen: Screen;
  count: number;
  diagnose: () => void;
  dark: boolean;
  palette: Palette;
  setPalette: (value: Palette) => void;
  mode: ThemeMode;
  setMode: (value: ThemeMode) => void;
  updated: number;
  streaming: boolean;
  refresh: () => void;
  fetching: boolean;
}) {
  const [appearance, showAppearance] = useState(false);
  const name = `Оформление: ${palettes[palette]}, ${modes[mode]}`;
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
        <svg className="dag-mark" width="34" height="34" viewBox="0 0 36 36" aria-hidden>
          <g
            fill="none"
            stroke="currentColor"
            strokeWidth="3.2"
            strokeLinecap="round"
            strokeLinejoin="round"
          >
            <polyline points="6,18 17,7 26,7" />
            <polyline points="6,18 17,29 29,18" />
            <polyline points="23,18 29,18 29,24" />
          </g>
          <circle cx="6" cy="18" r="4.6" />
          <circle cx="17" cy="29" r="4" />
          <circle cx="28" cy="7" r="4.5" />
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
        <button
          className="icon-button plain"
          aria-label={name}
          title={name}
          aria-haspopup="dialog"
          aria-expanded={appearance}
          onClick={() => showAppearance(true)}
        >
          {dark ? <Moon aria-hidden /> : <Sun aria-hidden />}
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
      {appearance && (
        <Sheet title="Оформление" close={() => showAppearance(false)}>
          <div className="stack">
            <Segments name="mode" legend="Тема" options={modes} value={mode} change={setMode} />
            <Segments
              name="palette"
              legend="Палитра"
              options={palettes}
              value={palette}
              change={setPalette}
            />
            <p role="status" className="muted">
              {mode === "system" && "Следуем настройкам устройства. "}
              Сейчас {dark ? "тёмная" : "светлая"} тема.
            </p>
          </div>
        </Sheet>
      )}
    </header>
  );
}
