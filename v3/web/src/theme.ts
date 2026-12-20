import { useLayoutEffect, useState } from "react";

type Theme = "dark" | "light";
const name = "df_theme";

function saved(): Theme | undefined {
  try {
    const value = localStorage.getItem(name);
    if (value === "dark" || value === "light") return value;
  } catch {
    /* Storage may be disabled in a webview. */
  }
}

export function useTheme() {
  const [manual, setManual] = useState(saved);
  const [system, setSystem] = useState(() => matchMedia("(prefers-color-scheme: dark)").matches);
  const theme = manual ?? (system ? "dark" : "light");
  useLayoutEffect(() => {
    const media = matchMedia("(prefers-color-scheme: dark)");
    const update = () => setSystem(media.matches);
    media.addEventListener("change", update);
    return () => media.removeEventListener("change", update);
  }, []);
  useLayoutEffect(() => {
    document.documentElement.dataset.theme = theme;
    document
      .querySelector('meta[name="theme-color"]')
      ?.setAttribute("content", theme === "dark" ? "#101318" : "#EDEFF2");
  }, [theme]);
  function toggle() {
    const next = theme === "dark" ? "light" : "dark";
    setManual(next);
    try {
      localStorage.setItem(name, next);
    } catch {
      /* Use in-memory theme. */
    }
  }
  return { dark: theme === "dark", toggle };
}
