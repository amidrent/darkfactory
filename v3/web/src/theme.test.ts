import { act, createElement, useLayoutEffect } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, expect, test, vi } from "vitest";
import { applyTheme, modes, palettes, systemTheme, useTheme, type ThemeMode } from "./theme";

// Vitest stubs CSS imports in its Node environment.
const { readFileSync } = await vi.importActual<{
  readFileSync(path: URL, encoding: "utf8"): string;
}>("node:fs");
const styles = readFileSync(new URL("./styles.css", import.meta.url), "utf8");

let mounted: Root | undefined;
function unmount() {
  const root = mounted;
  if (root) act(() => root.unmount());
  mounted = undefined;
}
afterEach(() => {
  unmount();
  vi.unstubAllGlobals();
});

// The probe renders no host children. A fragment and event targets suffice for
// React DOM to run real layout effects, subscriptions and state updates in Node.
function mount() {
  unmount();
  const html = { dataset: { palette: "", theme: "" } };
  const meta = new Map<string, string>();
  const doc = Object.assign(new EventTarget(), {
    documentElement: html,
    querySelector: (selector: string) =>
      selector === 'meta[name="theme-color"]' ? { setAttribute: meta.set.bind(meta) } : null,
  });
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("document", doc);
  vi.stubGlobal("window", { document: doc, HTMLIFrameElement: class {} });
  vi.stubGlobal("getComputedStyle", (element: typeof html) => {
    const css = tokens(element.dataset.palette, element.dataset.theme);
    return { getPropertyValue: (name: string) => ` ${css[name]} ` };
  });
  const fragment = Object.assign(new EventTarget(), { nodeType: 11, ownerDocument: document });
  const root = createRoot(fragment as DocumentFragment);
  mounted = root;
  const onLayout = vi.fn();
  let current!: ReturnType<typeof useTheme>;
  function Probe() {
    const theme = useTheme();
    // Sample before passive effects, after the hook's own layout effect.
    useLayoutEffect(() => {
      current = theme;
      onLayout({ ...html.dataset }, meta.get("content"));
    });
    return null;
  }
  act(() => root.render(createElement(Probe)));
  return {
    get current() {
      return current;
    },
    onLayout,
  };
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
  expect(mount().current).toMatchObject({ palette: "graphite", mode: "system", dark: true });
  expect(values.size).toBe(0);
  values.set("df_theme", "light");
  values.set("df_palette", "__proto__");
  expect(mount().current).toMatchObject({ palette: "graphite", mode: "light", dark: false });
  values.set("df_palette", "stone");
  values.set("df_theme", "constructor");
  const stone = mount();
  expect(stone.current).toMatchObject({ palette: "stone", mode: "system", dark: true });
  act(stone.current.toggle);
  const light = mount();
  expect(light.current).toMatchObject({ palette: "stone", mode: "light", dark: false });
  act(light.current.toggle);
  expect(mount().current).toMatchObject({ palette: "stone", mode: "dark", dark: true });
});

test("blocked storage retains in-memory changes even without matchMedia", () => {
  const denied = vi.fn(() => {
    throw new Error("unavailable");
  });
  vi.stubGlobal("localStorage", { getItem: denied, setItem: denied });
  vi.stubGlobal("matchMedia", undefined);
  const view = mount();
  expect(view.current).toMatchObject({ palette: "graphite", mode: "system", theme: "light" });
  act(() => view.current.setMode("dark"));
  expect(denied).toHaveBeenCalledWith("df_theme", "dark");
  expect(view.current).toMatchObject({ mode: "dark", theme: "dark" });
  expect(view.onLayout).toHaveBeenLastCalledWith({ palette: "graphite", theme: "dark" }, "#171719");
  act(() => view.current.setPalette("dusk"));
  expect(denied).toHaveBeenCalledWith("df_palette", "dusk");
  expect(view.current).toMatchObject({ palette: "dusk", mode: "dark", theme: "dark" });
  expect(view.onLayout).toHaveBeenLastCalledWith({ palette: "dusk", theme: "dark" }, "#191a2b");
});

test("a change before subscribe is visible in the snapshot; remounts do not leak listeners", () => {
  const change = system(false);
  const store = systemTheme();
  expect(matchMedia).toHaveBeenCalledExactlyOnceWith("(prefers-color-scheme: dark)");
  expect(store.current()).toBe("light");
  change(true);
  const notify = vi.fn(store.current);
  const unsubscribe = store.subscribe(notify);
  expect(store.current()).toBe("dark");
  change(false);
  expect(notify).toHaveLastReturnedWith("light");
  unsubscribe();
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

// DESIGN.md §1: palette, canvas and accent in each scheme.
const variants = [
  ["graphite", { light: "#f4f4f2", dark: "#171719" }, { light: "#164bc1", dark: "#a0bdff" }],
  ["onyx", { light: "#edf4f4", dark: "#080c0e" }, { light: "#006275", dark: "#63dcea" }],
  ["stone", { light: "#f3eee6", dark: "#201c18" }, { light: "#923b1e", dark: "#f6ae81" }],
  ["dusk", { light: "#eeeff8", dark: "#191a2b" }, { light: "#5838aa", dark: "#c4b0ff" }],
] as const;

test.each(variants)("%s: manual override and live System changes", (palette, canvas) => {
  const values = preferences();
  const change = system(false);
  const view = mount();
  expect(view.onLayout).toHaveBeenCalledExactlyOnceWith(
    { palette: "graphite", theme: "light" },
    "#f4f4f2",
  );
  function check(mode: ThemeMode, theme: "light" | "dark") {
    expect(view.current).toMatchObject({ palette, mode, theme, dark: theme === "dark" });
    expect(view.onLayout).toHaveBeenLastCalledWith({ palette, theme }, canvas[theme]);
  }
  act(() => view.current.setPalette(palette));
  expect(values.get("df_palette")).toBe(palette);
  check("system", "light");
  for (const mode of ["light", "dark", "system"] as const) {
    act(() => view.current.setMode(mode));
    expect(values.get("df_theme")).toBe(mode);
    check(mode, mode === "dark" ? "dark" : "light");
    for (const scheme of ["dark", "light"] as const) {
      act(() => change(scheme === "dark"));
      check(mode, mode === "system" ? scheme : mode);
    }
  }
  expect(matchMedia).toHaveBeenCalledExactlyOnceWith("(prefers-color-scheme: dark)");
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

test.each(variants)("%s: approved colors and WCAG contrast", (palette, canvas, accent) => {
  for (const theme of ["light", "dark"] as const) {
    const css = tokens(palette, theme);
    expect(css["color-scheme"]).toBe(theme);
    expect(css["--canvas"]).toBe(canvas[theme]);
    expect(css["--accent"]).toBe(accent[theme]);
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
  const unpadded = svg
    .replace('viewBox="-6 -6 48 48"', 'viewBox="0 0 36 36"')
    .replace(/<rect [^>]+\/>/, "")
    .replace(/>\s+</g, "><")
    .trim();
  const inline = styles.match(/--dag-mask: url\("data:image\/svg\+xml,([^"]+)"\)/);
  expect(decodeURIComponent(inline?.[1] ?? "").replaceAll("'", '"')).toBe(unpadded);
  expect(styles).not.toMatch(/url\(["']?\/icons\//);
  expect(styles).toMatch(/^\s*-webkit-mask-image: var\(--dag-mask\);/m);
  expect(styles).toMatch(/^\s*mask-image: var\(--dag-mask\);/m);
});
