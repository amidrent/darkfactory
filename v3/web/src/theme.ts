import { useLayoutEffect, useState, useSyncExternalStore } from "react";

export const palettes = { graphite: "Графит", onyx: "Оникс", stone: "Камень", dusk: "Сумерки" };
export const modes = { system: "Система", light: "Светлая", dark: "Тёмная" };
export type Palette = keyof typeof palettes;
export type ThemeMode = keyof typeof modes;
type Theme = Exclude<ThemeMode, "system">;

function usePreference<T extends string>(key: string, options: Record<T, string>, fallback: T) {
  const [value, set] = useState<T>(() => {
    try {
      const stored = localStorage.getItem(key);
      if (stored && Object.hasOwn(options, stored)) return stored as T;
    } catch {
      // Storage may be disabled in a webview.
    }
    return fallback;
  });
  function change(next: T) {
    set(next);
    try {
      localStorage.setItem(key, next);
    } catch {
      // Keep the in-memory preference even if persistence failed.
    }
  }
  return [value, change] as const;
}

// Keep one query for both the snapshot and subscription. React rechecks the
// snapshot on subscribe, including an OS change between render and mount.
export function systemTheme() {
  const media =
    typeof matchMedia === "function" ? matchMedia("(prefers-color-scheme: dark)") : null;
  return {
    current: (): Theme => (media?.matches ? "dark" : "light"),
    subscribe(notify: () => void) {
      media?.addEventListener("change", notify);
      return () => media?.removeEventListener("change", notify);
    },
  };
}

export function applyTheme(palette: Palette, theme: Theme) {
  const root = document.documentElement;
  root.dataset.palette = palette;
  root.dataset.theme = theme;
  // The stylesheet owns the palette, including the native color-scheme.
  const canvas = getComputedStyle(root).getPropertyValue("--canvas").trim();
  if (canvas) document.querySelector('meta[name="theme-color"]')?.setAttribute("content", canvas);
}

export function useTheme() {
  const [palette, setPalette] = usePreference<Palette>("df_palette", palettes, "graphite");
  const [mode, setMode] = usePreference<ThemeMode>("df_theme", modes, "system");
  const [system] = useState(systemTheme);
  const preferred = useSyncExternalStore(system.subscribe, system.current, system.current);
  const theme = mode === "system" ? preferred : mode;
  useLayoutEffect(() => applyTheme(palette, theme), [palette, theme]);

  // Keep the two-state shell button compatible alongside explicit mode selection.
  const dark = theme === "dark";
  const toggle = () => setMode(dark ? "light" : "dark");
  return { palette, setPalette, mode, setMode, theme, dark, toggle };
}
