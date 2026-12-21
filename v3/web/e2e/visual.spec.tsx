import { expect, test, type Page } from "@playwright/test";
import { join } from "node:path";
import type { State } from "../src/model";

const key = process.env.DF_TEST_KEY!;
const auth = `Bearer ${key}`;
const headers = { Authorization: auth };
const failures = new WeakMap<Page, string[]>();

test.beforeAll(async ({ request }) => {
  // A replacement Playwright worker may reuse the same temporary Book.
  const { Decisions }: State = await (await request.get("/api/state?mode=demo")).json();
  const existing = new Set(Object.values(Decisions ?? {}).map((d) => d.Reason));
  for (const [Project, Ref, Reason] of [
    ["sound", "F1", "Сохранить исходную частоту записи"],
    ["atlas", "F2", "Исключить закрытые участки из маршрута"],
  ]) {
    if (existing.has(Reason)) continue;
    const result = await request.post("/api/decide?mode=demo", {
      headers,
      data: { Project, Kind: "spec_finding", CaseID: "demo-case", Ref, Outcome: "approved", Reason },
    });
    expect(result.status()).toBe(200);
  }
});

test.beforeEach(async ({ page }) => {
  const errors: string[] = [];
  failures.set(page, errors);
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("console", (message) => {
    if (message.type() === "error") errors.push(message.text());
  });
  page.on("request", (request) => {
    if (request.url().includes(key)) errors.push("Owner key in URL");
  });
  await page.addInitScript(() => {
    document.addEventListener("securitypolicyviolation", (event) =>
      console.error("CSP", event.violatedDirective),
    );
  });
});

test.afterEach(async ({ page }) => {
  expect(failures.get(page), "console, page and CSP errors").toEqual([]);
});

async function login(page: Page) {
  await page.goto("/?mode=demo");
  await page.getByRole("button", { name: "Войти по ключу" }).click();
  await page.getByLabel("DF_OWNER_KEY").fill(key);
  await page.getByRole("button", { name: "Войти", exact: true }).click();
  await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
  expect(
    await page.evaluate(
      () => !!sessionStorage.getItem("df_owner_key") && !localStorage.getItem("df_owner_key"),
    ),
  ).toBe(true);
}

async function audit(page: Page, name?: string) {
  await page.evaluate(() => document.fonts.ready);
  expect(
    await page
      .locator("style, [style]")
      .evaluateAll((els) => els.map((el) => el.outerHTML.slice(0, 200))),
  ).toEqual([]);
  const overflow = await page.evaluate(() => {
    const doc = document.documentElement;
    const open = document.querySelector("dialog[open]");
    return Math.max(doc.scrollWidth - doc.clientWidth, open ? open.scrollWidth - open.clientWidth : 0);
  });
  expect(overflow).toBe(0);
  if (name) {
    const path = process.env.DF_WEB_SHOTS
      ? join(process.env.DF_WEB_SHOTS, name + ".png")
      : test.info().outputPath(name + ".png");
    // Playwright's default caret masking writes an empty style attribute to inputs.
    await page.screenshot({ path, animations: "disabled", caret: "initial" });
  }
}

for (const [width, height] of [
  [1440, 900],
  [390, 844],
]) {
  for (const theme of ["light", "dark"] as const) {
    const mobile = width === 390;
    const prefix = `${width}-${theme}`;
    test.describe(prefix, () => {
      test.use({ viewport: { width, height }, colorScheme: theme, isMobile: mobile, hasTouch: mobile });
      test("three screens, safe confirmations and sheets", async ({ page }) => {
        await login(page);
        await expect(page.locator("html")).toHaveAttribute("data-palette", "graphite");
        for (const scheme of [theme, theme === "dark" ? "light" : "dark", theme] as const) {
          await page.emulateMedia({ colorScheme: scheme });
          await expect(page.locator("html")).toHaveAttribute("data-theme", scheme);
          await expect(page.locator('meta[name="theme-color"]')).toHaveAttribute(
            "content",
            scheme === "dark" ? "#171719" : "#f4f4f2",
          );
        }
        await expect(page.locator("nav .count")).toHaveText("1");
        const nav = page.getByRole("navigation");
        if (mobile) {
          await expect(nav).toHaveCSS("position", "fixed");
          const box = (await nav.boundingBox())!;
          expect(box.y + box.height).toBeCloseTo(height);
          expect(
            await nav
              .locator("a")
              .evaluateAll((links) => links.every((a) => a.offsetWidth >= 44 && a.offsetHeight >= 44)),
          ).toBe(true);
        }
        await audit(page, prefix + "-inbox");
        await page.getByRole("button", { name: "Остановить задачу" }).click();
        await expect(page.getByText("Точно?", { exact: true })).toBeVisible();
        await audit(page, prefix + "-confirm");
        await page.getByRole("button", { name: "Отмена" }).click();
        await page.getByRole("button", { name: "Отозвать" }).first().click();
        await expect(page.getByText("Точно отозвать?", { exact: true })).toBeVisible();
        await audit(page);
        await page.getByRole("button", { name: "Отмена" }).click();
        await page.getByRole("button", { name: "Новая задача" }).click();
        const sheet = page.getByRole("dialog");
        await expect(sheet).toContainText("Simplify");
        await audit(page, prefix + "-task");
        await sheet.getByLabel("Профиль").selectOption("quick");
        await expect(sheet).not.toContainText("Simplify");
        await page.keyboard.press("Escape");
        await expect(page.getByRole("button", { name: "Новая задача" })).toBeFocused();
        await nav.getByRole("link", { name: /[Кк]онвейер/ }).click();
        await expect(page.getByRole("heading", { name: "Слоты и квоты" })).toBeVisible();
        await expect(page.locator("progress")).toHaveCount(4);
        await audit(page, prefix + "-pipeline");
        await page.getByRole("button", { name: /Архив/ }).click();
        await expect(page.locator(".runs")).not.toContainText("Атлас");
        await nav.getByRole("link", { name: /Книга/ }).click();
        await expect(page.locator(".metrics")).toContainText("С первого раза");
        await expect(page.locator(".ledger")).toContainText("P1");
        await expect(page.locator(".ledger")).not.toContainText("P2");
        await page.getByRole("button", { name: "Сбросить фильтр проекта" }).click();
        await expect(page.locator(".ledger")).toContainText("P2");
        await audit(page, prefix + "-book");
        const search = page.getByRole("searchbox");
        await search.fill("P2");
        await expect(page.locator(".proof")).toHaveCount(1);
        await search.clear();
        for (const period of ["24h", "30d", "all", "7d"]) {
          const response = page.waitForResponse(
            (res) => res.url().includes("/api/scorecard?") && res.url().includes(`window=${period}`),
          );
          await page.getByRole("button", { name: period, exact: true }).click();
          expect((await response).ok()).toBe(true);
          await expect(page.locator(".metrics")).toBeVisible();
        }
        await page.getByRole("button", { name: "Диагностика и время" }).click();
        await expect(sheet).toContainText("Хосты");
        await audit(page, prefix + "-diagnostics");
        await sheet.getByRole("slider").press("Home");
        await expect(sheet).toContainText("Исторический срез");
        await sheet.getByRole("button", { name: "Закрыть" }).click();
        await nav.getByRole("link", { name: /Входящие|Требует тебя/ }).click();
        await expect(page.getByRole("button", { name: "Новая задача" })).toHaveCount(0);
        await page.getByRole("button", { name: "Вернуться к текущим данным" }).click();
        await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
        await page.getByRole("button", { name: theme === "light" ? "Тёмная" : "Светлая" }).click();
        await page.reload();
        await expect(page.locator("html")).toHaveAttribute(
          "data-theme",
          theme === "light" ? "dark" : "light",
        );
        await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
      });
    });
  }
}

test("installable static shell and offline retry without cached data", async ({
  page,
  request,
  context,
}) => {
  for (const file of [
    "/manifest.webmanifest",
    "/sw.js",
    "/icons/icon-192.png",
    "/icons/icon-512.png",
    "/icons/icon-maskable-512.png",
    "/icons/apple-touch-icon.png",
  ]) {
    const response = await request.get(file);
    expect(response.status()).toBe(200);
    expect(response.headers()["content-security-policy"]).toContain(
      "manifest-src 'self'; worker-src 'self'",
    );
    if (file.endsWith("png")) {
      expect(response.headers()["content-type"]).toBe("image/png");
      const size = file.includes("apple") ? 180 : file.includes("192") ? 192 : 512;
      const png = await response.body();
      expect(png.subarray(0, 8).toString("hex")).toBe("89504e470d0a1a0a");
      expect([png.readUInt32BE(16), png.readUInt32BE(20)]).toEqual([size, size]);
    }
    if (file.endsWith("webmanifest")) {
      expect(await response.json()).toMatchObject({
        start_url: "/",
        display: "standalone",
        icons: expect.arrayContaining([
          expect.objectContaining({ purpose: "maskable", sizes: "512x512" }),
        ]),
      });
    }
  }
  await login(page);
  await page.evaluate(() => navigator.serviceWorker.ready.then(() => true));
  await page.waitForFunction(() => !!navigator.serviceWorker.controller);
  await page.getByRole("button", { name: "Диагностика и время" }).click();
  const download = page.waitForEvent("download");
  await page.getByRole("link", { name: "Скачать снимок" }).click();
  expect((await download).suggestedFilename()).toBe("darkfactory.html");
  await page.keyboard.press("Escape");
  await page.evaluate(() => fetch("/healthz", { credentials: "same-origin" }));
  const paths = await page.evaluate(async () => {
    const keys = await caches.keys();
    const entries = await Promise.all(keys.map(async (name) => (await caches.open(name)).keys()));
    return entries.flat().map((r) => new URL(r.url).pathname);
  });
  expect(paths).toContain("/");
  expect(paths.some((p) => p.startsWith("/assets/"))).toBe(true);
  expect(
    paths.every((p) => p === "/" || p === "/manifest.webmanifest" || /^\/(assets|icons)\//.test(p)),
  ).toBe(true);
  await page.getByRole("button", { name: "Новая задача" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Описание задачи").fill("Черновик");
  await context.setOffline(true);
  await expect(dialog.getByRole("alert")).toContainText("Нет связи");
  await context.setOffline(false);
  await expect(dialog.getByRole("alert")).toHaveCount(0);
  await expect(dialog.getByLabel("Описание задачи")).toHaveValue("Черновик");
  await page.keyboard.press("Escape");
  await context.setOffline(true);
  await expect(page.getByRole("alert")).toContainText("Нет связи");
  await expect(page.getByRole("button", { name: "Новая задача" })).toHaveCount(0);
  await page.reload();
  await expect(page.getByRole("alert")).toContainText("Нет связи");
  await expect(page.locator(".requests")).toHaveCount(0);
  await context.setOffline(false);
  await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
});

test("narrow screens, reduced motion, real refresh and logout", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await login(page);
  for (const width of [320, 768, 1024]) {
    await page.setViewportSize({ width, height: 800 });
    await audit(page);
    await expect(page.locator("nav")).toHaveCSS("position", width < 768 ? "fixed" : "static");
  }
  const refresh = page.waitForResponse("**/api/state?mode=demo");
  await page.getByRole("button", { name: /Обновить/ }).click();
  expect((await refresh).ok()).toBe(true);
  await page.getByRole("button", { name: "Диагностика и время" }).click();
  await expect(page.getByRole("dialog")).toHaveCSS("animation-name", "none");
  await page.getByRole("button", { name: "Выйти" }).click();
  await expect(page.getByText("Только чтение")).toBeVisible();
  expect(await page.evaluate(() => sessionStorage.getItem("df_owner_key") === null)).toBe(true);
  await expect(page.getByRole("button", { name: "Новая задача" })).toHaveCount(0);
});

test("red_stop always confirms; capped review sends one strict choice", async ({ page }) => {
  // The demo has one irreversible decision and no spec reviews. Extend only the
  // read projection for these two cases. All writes still go through dfc.
  await page.route("**/api/state?mode=demo", async (route) => {
    const response = await route.fetch();
    const state = await response.json();
    state.Questions.Q1.Kind = "red_stop";
    state.Questions.Q1.Reversible = true;
    state.SpecReviews = {
      SR7: {
        ID: "SR7",
        Project: "atlas",
        CaseID: "spec-demo",
        Round: state.MaxSpecReviewRounds,
        Status: "block",
        SpecPath: "docs/spec.md",
        At: state.At,
        Findings: [
          {
            ID: "F7",
            Status: "open",
            Category: "Выбор формата",
            ResolutionMarker: "User decision needed",
            EvidenceRef: "Пункт 7",
          },
        ],
      },
    };
    await route.fulfill({ response, json: state });
  });
  await login(page);
  await page.getByText("Остановить задачу").click();
  await expect(page.getByText("Точно?", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Отмена" }).click();
  await expect(page.getByRole("button", { name: "Отклонить" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Снять лимит раундов" })).toBeVisible();
  const choose = page.getByRole("button", { name: "Выбрать вариант" });
  await choose.click();
  await expect(choose).toBeDisabled();
  await page.getByLabel("Свой вариант").fill("  Вариант Б  ");
  const decision = page.waitForResponse("**/api/decide?mode=demo");
  await choose.click();
  const res = await decision;
  expect(res.status()).toBe(200);
  expect(res.request().postDataJSON()).toEqual({
    Project: "atlas",
    Kind: "spec_finding",
    CaseID: "spec-demo",
    Ref: "F7",
    Outcome: "selected_option",
    ChoiceText: "Вариант Б",
    Reason: "Owner decision via Observatory",
  });
  await expect(choose).toHaveCount(0);
});

test("real request, SSE, revoke and irreversible answer with exact bodies", async ({
  page,
  request,
}) => {
  await login(page);
  await page.getByRole("button", { name: "Новая задача" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Проект").selectOption("sound");
  await dialog.getByLabel("Профиль").selectOption("hardened");
  await dialog.getByLabel("Описание задачи").fill("Проверить сигнал");
  await dialog.getByLabel("Ожидаемый результат").fill("Пики не срезаны");
  const create = page.waitForResponse("**/api/request?mode=demo");
  await dialog.getByRole("button", { name: "Создать задачу" }).click();
  const sent = await create;
  expect(sent.status()).toBe(204);
  expect(sent.request().postDataJSON()).toEqual({
    Project: "sound",
    Profile: "hardened",
    Text: "Проверить сигнал",
    Outcome: "Пики не срезаны",
  });
  await expect(page.locator(".requests")).toContainText("Проверить сигнал");
  const decision = await request.post("/api/decide?mode=demo", {
    headers,
    data: {
      Project: "atlas",
      Kind: "spec_finding",
      CaseID: "demo-case",
      Ref: "F3",
      Outcome: "approved",
      Reason: "Проверка обновлений",
    },
  });
  expect(decision.ok()).toBe(true);
  const row = page.getByRole("listitem").filter({ hasText: "Проверка обновлений" });
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: "Отозвать" }).click();
  const revoke = page.waitForResponse("**/api/decide/revoke?mode=demo");
  await row.getByRole("button", { name: "Подтвердить" }).click();
  expect((await revoke).ok()).toBe(true);
  await expect(row).toHaveCount(0);
  await page.getByRole("button", { name: "Комментарий" }).click();
  await page.getByLabel("Комментарий").fill("Ждём уточнения");
  await page.getByRole("button", { name: "Оставить на паузе" }).click();
  const answer = page.waitForResponse("**/api/answer?mode=demo");
  await page.getByRole("button", { name: "Подтвердить" }).click();
  const result = await answer;
  expect(result.status()).toBe(204);
  expect(result.request().postDataJSON()).toEqual({
    ID: "Q1",
    SHA: expect.any(String),
    Choice: 0,
    Reason: "Ждём уточнения",
  });
  await expect(page.locator("nav .count")).toHaveText("0");
});
