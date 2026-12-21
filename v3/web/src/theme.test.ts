import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, expect, test, vi } from "vitest";
import { applyTheme, modes, palettes, systemTheme, useTheme } from "./theme";

// Vitest stubs CSS imports in its Node environment.
const { readFileSync } = await vi.importActual<{
  readFileSync(path: URL, encoding: "utf8"): string;
}>("node:fs");
const styles = readFileSync(new URL("./styles.css", import.meta.url), "utf8");

afterEach(() => vi.unstubAllGlobals());

// Render a fresh dashboard hook for each reload, without requiring a browser
// or substituting a mock implementation of React state.
function load() {
  let result!: ReturnType<typeof useTheme>;
  function Probe() {
    result = useTheme();
    return null;
  }
  renderToStaticMarkup(createElement(Probe));
  return result;
}

function preferences() {
  const values = new Map<string, string>();
  vi.stubGlobal("localStorage", {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
  });
  return values;
}

function system(matches: boolean) {
  const media = Object.assign(new EventTarget(), { matches });
  vi.stubGlobal(
    "matchMedia",
    vi.fn(() => media),
  );
  return (dark: boolean) => {
    media.matches = dark;
    media.dispatchEvent(new Event("change"));
  };
}

test("first visit, corrupt values and legacy manual choices resolve independently", () => {
  const values = preferences();
  system(true);
  expect(load()).toMatchObject({ palette: "graphite", mode: "system", dark: true });
  expect(values.size).toBe(0);
  values.set("df_theme", "light");
  values.set("df_palette", "__proto__");
  expect(load()).toMatchObject({ palette: "graphite", mode: "light", dark: false });
  values.set("df_palette", "stone");
  values.set("df_theme", "constructor");
  expect(load()).toMatchObject({ palette: "stone", mode: "system", dark: true });
  load().toggle();
  expect(load()).toMatchObject({ palette: "stone", mode: "light", dark: false });
  load().toggle();
  expect(load()).toMatchObject({ palette: "stone", mode: "dark", dark: true });
});

test("a blocked storage API and absent media query are nonfatal", () => {
  const denied = () => {
    throw new Error("unavailable");
  };
  vi.stubGlobal("localStorage", { getItem: denied, setItem: denied });
  vi.stubGlobal("matchMedia", undefined);
  const theme = load();
  expect(theme).toMatchObject({ palette: "graphite", mode: "system", theme: "light" });
  expect(() => theme.setMode("dark")).not.toThrow();
  expect(() => theme.setPalette("dusk")).not.toThrow();
  systemTheme().subscribe(vi.fn())();
});

test("a change before subscribe is visible in the snapshot; remounts do not leak listeners", () => {
  const change = system(false);
  const store = systemTheme();
  expect(matchMedia).toHaveBeenCalledExactlyOnceWith("(prefers-color-scheme: dark)");
  expect(store.current()).toBe("light");
  change(true);
  const notify = vi.fn(store.current);
  const unmount = store.subscribe(notify);
  expect(store.current()).toBe("dark");
  change(false);
  expect(notify).toHaveLastReturnedWith("light");
  unmount();
  change(true);
  expect(notify).toHaveBeenCalledTimes(1);
  const cleanup = store.subscribe(notify);
  change(false);
  change(true);
  cleanup();
  expect(notify).toHaveBeenCalledTimes(3);
  expect(notify).toHaveLastReturnedWith("dark");
});

test("missing metadata or a stylesheet not yet loaded does not break theme selection", () => {
  const root = { dataset: {} };
  const setAttribute = vi.fn();
  const querySelector = vi.fn().mockReturnValue({ setAttribute });
  vi.stubGlobal("document", { documentElement: root, querySelector });
  vi.stubGlobal("getComputedStyle", () => ({ getPropertyValue: () => " " }));
  applyTheme("onyx", "dark");
  expect(setAttribute).not.toHaveBeenCalled();
  querySelector.mockReturnValue(null);
  vi.stubGlobal("getComputedStyle", () => ({ getPropertyValue: () => "#f3eee6" }));
  applyTheme("stone", "light");
  expect(root.dataset).toEqual({ palette: "stone", theme: "light" });
});

const variants = [
  ["graphite", "#f4f4f2", "#171719"],
  ["onyx", "#edf4f4", "#080c0e"],
  ["stone", "#f3eee6", "#201c18"],
  ["dusk", "#eeeff8", "#191a2b"],
] as const;

test.each(variants)("%s: manual override and return to System", (palette, light, dark) => {
  preferences();
  const change = system(false);
  load().setPalette(palette);
  const root = { dataset: { palette: "", theme: "" } };
  const setAttribute = vi.fn();
  const querySelector = vi.fn(() => ({ setAttribute }));
  vi.stubGlobal("document", { documentElement: root, querySelector });
  vi.stubGlobal("getComputedStyle", (element: typeof root) => {
    const css = tokens(element.dataset.palette, element.dataset.theme);
    return { getPropertyValue: (name: string) => ` ${css[name]} ` };
  });
  for (const mode of ["light", "dark", "system"] as const) {
    load().setMode(mode);
    for (const osDark of [true, false, true]) {
      change(osDark);
      const current = load();
      const expected = mode === "system" ? (osDark ? "dark" : "light") : mode;
      expect(current).toMatchObject({ palette, mode, theme: expected, dark: expected === "dark" });
      const canvas = expected === "dark" ? dark : light;
      applyTheme(current.palette, current.theme);
      expect(root.dataset).toEqual({ palette, theme: expected });
      expect(querySelector).toHaveBeenLastCalledWith('meta[name="theme-color"]');
      expect(setAttribute).toHaveBeenLastCalledWith("content", canvas);
    }
  }
});

// Read the actual production CSS, not a parallel table of foreground colors.
function tokens(palette: string, theme: string) {
  const selectors = [":root", `:root[data-palette="${palette}"][data-theme="${theme}"]`];
  if (theme === "dark") selectors.push(':root[data-theme="dark"]');
  const values: Record<string, string> = {};
  for (const [, selector, block] of styles.matchAll(/(:root(?:\[[^\]]+\])*)\s*\{([^}]+)\}/g)) {
    if (!selectors.includes(selector)) continue;
    for (const [, key, value] of block.matchAll(/(--[\w-]+|color-scheme):\s*([^;]+);/g))
      values[key] = value;
  }
  return values;
}

function luminance(rgb: number[]) {
  const [r, g, b] = rgb.map((channel) => {
    const c = channel / 255;
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

test.each(variants)("%s: WCAG contrast in both schemes", (palette, light, dark) => {
  for (const theme of ["light", "dark"]) {
    const css = tokens(palette, theme);
    expect(css["color-scheme"]).toBe(theme);
    expect(css["--canvas"]).toBe(theme === "dark" ? dark : light);
    const rgb = (key: string): number[] => {
      const value = css[key];
      const alias = value.match(/^var\((--[\w-]+)\)$/);
      if (alias) return rgb(alias[1]);
      const mix = value.match(
        /^color-mix\(in srgb, var\((--[\w-]+)\) (\d+)%, var\((--[\w-]+)\)\)$/,
      );
      if (mix) {
        const bg = rgb(mix[3]);
        const weight = Number(mix[2]) / 100;
        return rgb(mix[1]).map((c, i) => Math.round(c * weight + bg[i] * (1 - weight)));
      }
      expect(value).toMatch(/^#[\da-f]{6}$/i);
      return value.match(/[\da-f]{2}/gi)!.map((c) => parseInt(c, 16));
    };
    function check(foreground: string, background: string, minimum = 4.5) {
      const a = luminance(rgb(foreground));
      const b = luminance(rgb(background));
      const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
      expect(ratio, `${theme}: ${foreground} on ${background}`).toBeGreaterThanOrEqual(minimum);
    }
    for (const bg of ["--canvas", "--surface", "--well", "--tint", "--warm"]) {
      for (const fg of ["--ink", "--muted", "--accent", "--positive", "--warning", "--danger"])
        check(fg, bg);
      check("--edge", bg, 3);
    }
    check("--on-fill", "--fill");
    check("--on-fill", "--danger");
  }
});

test("the shell exposes exactly the approved choices and a visible keyboard focus indicator", () => {
  expect(Object.keys(palettes)).toEqual(variants.map(([id]) => id));
  expect(Object.keys(modes)).toEqual(["system", "light", "dark"]);
  expect(styles).toMatch(
    /:focus-visible\s*\{[^}]*outline: 3px solid var\(--accent\);[^}]*outline-offset: 3px;/,
  );
});

test("the shell and launcher share the approved L1 fork, arrow and three nodes", () => {
  const svg = readFileSync(new URL("../public/icons/icon.svg", import.meta.url), "utf8");
  const graphite = tokens("graphite", "light");
  expect(svg).toContain(`fill="${graphite["--accent"]}"`);
  expect(svg).toContain(`stroke="${graphite["--on-accent"]}"`);
  expect([...svg.matchAll(/<polyline points="([^"]+)"/g)].map((match) => match[1])).toEqual([
    "6,18 17,7 26,7",
    "6,18 17,29 29,18",
    "23,18 29,18 29,24",
  ]);
  expect(svg.match(/<circle /g)).toHaveLength(3);
  expect(svg).toMatch(/<mask id="mark"[^>]*>\s*<use href="#dag"/);
  expect(styles).toContain("/icons/icon.svg#mark");
});
