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
      data: {
        Project,
        Kind: "spec_finding",
        CaseID: "demo-case",
        Ref,
        Outcome: "approved",
        Reason,
      },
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
  // Reconnect and SSE can trigger a final refresh. Finish its handler before fixture teardown.
  await page.unrouteAll({ behavior: "wait" });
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
  await page.evaluate(async () => {
    await document.fonts.ready;
    // A fractional translate during sheet entry can turn 44px into 43.99998px in DOMRect.
    const sheets = Array.from(document.querySelectorAll("dialog[open]"));
    await Promise.allSettled(
      sheets.flatMap((sheet) => sheet.getAnimations().map((animation) => animation.finished)),
    );
  });
  expect(
    await page
      .locator("style, [style]")
      .evaluateAll((els) => els.map((el) => el.outerHTML.slice(0, 200))),
  ).toEqual([]);
  const overflow = await page.evaluate(() => {
    const doc = document.documentElement;
    const open = Array.from(document.querySelectorAll("dialog[open]"));
    return Math.max(
      0,
      doc.scrollWidth - doc.clientWidth,
      ...open.map((el) => el.scrollWidth - el.clientWidth),
    );
  });
  expect(overflow).toBe(0);
  const targets = page.locator(
    ".project-picker button, .project-list button, .project-search button, .choices label, .scrubber button, .scrubber input, .toolbar button",
  );
  expect(
    await targets.evaluateAll((controls) =>
      controls
        .filter((el) => {
          const { width, height } = el.getBoundingClientRect();
          return width < 44 || height < 44;
        })
        .map((el) => el.getAttribute("aria-label") ?? el.textContent),
    ),
  ).toEqual([]);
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
      test.use({
        viewport: { width, height },
        colorScheme: theme,
        isMobile: mobile,
        hasTouch: mobile,
      });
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
              .evaluateAll((links) =>
                links.every(
                  (a) =>
                    a instanceof HTMLAnchorElement && a.offsetWidth >= 44 && a.offsetHeight >= 44,
                ),
              ),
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
        await sheet.getByRole("radio", { name: "Быстрый" }).check();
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
            (res) =>
              res.url().includes("/api/scorecard?") && res.url().includes(`window=${period}`),
          );
          await page.getByRole("button", { name: period, exact: true }).click();
          expect((await response).ok()).toBe(true);
          await expect(page.locator(".metrics")).toBeVisible();
        }
        await page.getByRole("button", { name: "Диагностика и время" }).click();
        await expect(sheet).toContainText("Хосты");
        await audit(page, prefix + "-diagnostics");
        await sheet.getByRole("slider").press("Home");
        await expect(sheet).toContainText("Выбрано:");
        await sheet.getByRole("slider").press("Enter");
        await expect(sheet).toContainText("Исторический срез");
        await sheet.getByRole("button", { name: "Закрыть" }).click();
        await nav.getByRole("link", { name: /Входящие|Требует тебя/ }).click();
        await expect(page.getByRole("button", { name: "Новая задача" })).toHaveCount(0);
        await page.getByRole("button", { name: "Вернуться к текущим данным" }).click();
        await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
        await page.getByRole("button", { name: /Оформление/ }).click();
        await sheet.getByRole("radio", { name: theme === "light" ? "Тёмная" : "Светлая" }).check();
        await page.keyboard.press("Escape");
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

for (const width of [320, 390, 1024, 1440]) {
  const touch = width < 768;
  test.describe(`${width}px controls`, () => {
    test.use({ viewport: { width, height: touch ? 844 : 900 }, isMobile: touch, hasTouch: touch });

    test("find, switch and clear a project; preview and confirm a date without writes", async ({
      page,
    }) => {
      const writes: string[] = [];
      const reads: string[] = [];
      page.on("request", (req) => {
        const url = new URL(req.url());
        if (req.method() === "POST") writes.push(url.pathname);
        if (url.pathname === "/api/state" && url.searchParams.has("at")) reads.push(url.search);
      });
      await login(page);
      await page
        .getByRole("navigation")
        .getByRole("link", { name: /[Кк]онвейер/ })
        .click();
      const trigger = page.getByRole("button", { name: /^Проект:/ });
      const dialog = page.getByRole("dialog");
      const search = dialog.getByRole("searchbox", { name: "Поиск проекта" });
      const options = dialog.getByRole("listbox").getByRole("option");
      const activate = async (control: typeof trigger) =>
        touch ? control.tap() : control.press("Enter");
      await activate(trigger);
      await expect(page.locator("select")).toHaveCount(0);
      await expect(options).toHaveCount(4);
      await expect(options.first()).toHaveAttribute("aria-selected", "true");
      if (touch) await expect(search).not.toBeFocused();
      else await expect(search).toBeFocused();
      await search.fill("нет-такого-проекта");
      await search.press("Enter");
      await expect(dialog.getByRole("status")).toContainText("Нет совпадений");
      await activate(dialog.getByRole("button", { name: "Очистить поиск" }));
      await expect(search).toBeFocused();
      await expect(options).toHaveCount(4);
      await audit(page, `${width}-picker`);
      await search.fill("  арХиВ  ");
      await expect(options).toHaveCount(1);
      if (touch) await options.first().tap();
      else await search.press("Enter");
      await expect(trigger).toContainText("Архив");
      await expect(trigger).toBeFocused();
      await expect(page).toHaveURL(/project=index/);
      await activate(trigger);
      await expect(dialog.getByRole("option", { selected: true })).toContainText("Архив");
      await search.fill("SOUND");
      await expect(options).toHaveCount(1);
      await search.press("ArrowDown");
      await expect(options.first()).toBeFocused();
      await activate(options.first());
      await expect(trigger).toContainText("Студия");
      await expect(page).toHaveURL(/project=sound/);
      await activate(trigger);
      await search.press("ArrowUp");
      await expect(options.last()).toBeFocused();
      await page.keyboard.press("ArrowDown");
      await expect(options.first()).toBeFocused();
      await page.keyboard.press("End");
      await expect(options.last()).toBeFocused();
      await page.keyboard.press("Home");
      await expect(options.first()).toHaveText("Все проекты");
      await activate(options.first());
      await expect(page).not.toHaveURL(/project=/);

      const diagnose = page.getByRole("button", { name: "Диагностика и время" });
      await activate(diagnose);
      const slider = dialog.getByRole("slider");
      if (touch) await slider.tap();
      else await slider.press("Home");
      await expect(dialog).toContainText("Выбрано:");
      const first = await slider.getAttribute("aria-valuetext");
      await activate(dialog.getByRole("button", { name: "Следующая отметка" }));
      await expect(slider).not.toHaveAttribute("aria-valuetext", first!);
      await expect(dialog).toContainText((await slider.getAttribute("aria-valuetext"))!);
      await expect(page).not.toHaveURL(/[?&]at=/);
      expect(reads).toHaveLength(0);
      const fetched = page.waitForResponse("**/api/state?mode=demo&at=*");
      await activate(dialog.getByRole("button", { name: "Показать срез" }));
      const response = await fetched;
      expect(response.ok()).toBe(true);
      const stamp = new URL(response.url()).searchParams.get("at");
      await expect(dialog.locator("time").first()).toHaveAttribute("datetime", stamp!);
      await expect(dialog).toContainText("Исторический срез, только чтение");
      await expect(dialog).toContainText("Хосты");
      await audit(page);
      await activate(dialog.getByRole("button", { name: "Вернуться к текущим данным" }));
      await expect(dialog).toContainText("Текущее состояние");
      await expect(page).not.toHaveURL(/[?&]at=/);
      await page.keyboard.press("Escape");
      await expect(diagnose).toBeFocused();
      expect(reads).toHaveLength(1);
      expect(writes).toEqual([]);
    });
  });
}

test("nested picker cancels independently, defaults are scoped and invalid drafts cannot post", async ({
  page,
}) => {
  await page.setViewportSize({ width: 320, height: 720 });
  const writes: string[] = [];
  let removed = false;
  page.on("request", (request) => {
    if (request.method() === "POST") writes.push(request.url());
  });
  await page.route("**/api/state?mode=demo", async (route) => {
    const response = await route.fetch();
    const state = await response.json();
    state.Projects.atlas.DefaultProfile = "research";
    state.Projects.sound.DefaultProfile = "hardened";
    state.Projects.sound.Name = "Студия".repeat(30);
    if (removed) delete state.Projects.sound;
    await route.fulfill({ response, json: state });
  });
  await login(page);
  const create = page.getByRole("button", { name: "Новая задача" });
  await create.press("Enter");
  const form = page.getByRole("dialog", { name: "Новая задача" });
  const trigger = form.getByRole("button", { name: /^Проект:/ });
  const picker = page.getByRole("dialog", { name: "Выбор проекта" });
  const send = form.getByRole("button", { name: "Создать задачу" });
  await expect(page.locator("select")).toHaveCount(0);
  await expect(form.getByRole("radio")).toHaveCount(3);
  await expect(form.getByRole("radio", { name: "Фича" })).toBeChecked();
  await form.getByRole("radio", { name: "Фича" }).press("ArrowLeft");
  await expect(form.getByRole("radio", { name: "Быстрый" })).toBeChecked();
  await expect(form).toContainText("без автоматического упрощения");
  await form.getByLabel("Описание задачи").fill("   ");
  await expect(send).toBeDisabled();
  await expect(send).toHaveAccessibleDescription("Опишите задачу.");
  await form.getByLabel("Описание задачи").fill("Черновик");
  await form.getByLabel("Ожидаемый результат").fill("\n ");
  await expect(send).toBeDisabled();
  await expect(send).toHaveAccessibleDescription("Укажите ожидаемый результат.");
  await form.getByLabel("Ожидаемый результат").fill("Проверка");
  await expect(send).toBeEnabled();
  await trigger.press("Enter");
  await expect(picker.getByRole("option", { name: "Все проекты" })).toHaveCount(0);
  await picker.getByRole("searchbox").fill("sound");
  await form.locator("form").evaluate((element) => (element as HTMLFormElement).requestSubmit());
  await audit(page);
  await page.keyboard.press("Escape");
  await expect(picker).toHaveCount(0);
  await expect(trigger).toBeFocused();
  await expect(form.getByRole("radio", { name: "Быстрый" })).toBeChecked();
  await trigger.press("Enter");
  await expect(picker.getByRole("searchbox")).toHaveValue("");
  // Exercise the native close request used for platform Back, not a synthetic Escape key.
  await picker.evaluate((element) => (element as HTMLDialogElement).requestClose());
  await expect(trigger).toBeFocused();
  await trigger.press("Enter");
  await picker.getByRole("option", { name: /sound/ }).press("Enter");
  await expect(form.getByRole("radio", { name: "Усиленный" })).toBeChecked();
  await expect(form).toContainText("Simplify");
  await expect(form.getByLabel("Описание задачи")).toHaveValue("Черновик");
  await audit(page);
  await send.press("Tab");
  await expect(form.getByRole("button", { name: "Закрыть" })).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(send).toBeFocused();
  removed = true;
  await page.evaluate(() => window.dispatchEvent(new Event("online")));
  await expect(send).toBeDisabled();
  await expect(send).toHaveAccessibleDescription(/Проект больше недоступен/);
  await page.keyboard.press("Escape");
  await expect(create).toBeFocused();
  expect(writes).toEqual([]);
});

test("history cancels an obsolete request, shields live diagnostics and retries a failed read", async ({
  page,
}) => {
  const path = "**/api/state?mode=demo&at=*";
  const hold = Promise.withResolvers<void>();
  await page.route(
    path,
    async (route) => {
      const response = await route.fetch();
      await hold.promise;
      await route.fulfill({ response });
    },
    { times: 1 },
  );
  await login(page);
  await page.getByRole("button", { name: "Диагностика и время" }).click();
  const sheet = page.getByRole("dialog");
  const slider = sheet.getByRole("slider");
  const first = page.waitForRequest(path);
  await slider.press("Home");
  await slider.press("Enter");
  const obsolete = await first;
  const aborted = page.waitForEvent("requestfailed", (req) => req === obsolete);
  try {
    await expect(sheet).toContainText("Загружаем срез…");
    await expect(sheet).not.toContainText("Хосты");
    await expect(sheet.getByRole("link", { name: "Скачать снимок" })).toHaveCount(0);
    await slider.press("ArrowRight");
    const second = page.waitForResponse(path);
    await slider.press("Enter");
    const current = await second;
    expect(current.url()).not.toBe(obsolete.url());
    expect(current.ok()).toBe(true);
    await expect(sheet).toContainText("Хосты");
    await expect(sheet.locator("time").first()).toHaveAttribute(
      "datetime",
      new URL(current.url()).searchParams.get("at")!,
    );
  } finally {
    hold.resolve();
  }
  await aborted;
  await page.route(path, (route) => route.fulfill({ contentType: "application/json", body: "{" }), {
    times: 1,
  });
  await slider.press("ArrowRight");
  await slider.press("Enter");
  await expect(sheet.getByRole("alert")).toContainText("Не удалось загрузить срез");
  await expect(sheet).not.toContainText("Хосты");
  await sheet.getByRole("button", { name: "Повторить" }).click();
  await expect(sheet).toContainText("Хосты");
  await expect(sheet.getByRole("alert")).toHaveCount(0);
  await slider.press("End");
  await slider.press("Enter");
  await expect(sheet).toContainText("Текущее состояние");
  await expect(page).not.toHaveURL(/[?&]at=/);
});

test("a replaced live mark or offline preview cannot fetch the wrong date", async ({
  page,
  context,
}) => {
  let replace = false;
  const reads: string[] = [];
  page.on("request", (req) => {
    const url = new URL(req.url());
    if (url.searchParams.has("at")) reads.push(url.pathname);
  });
  await page.route("**/api/state?mode=demo", async (route) => {
    const response = await route.fetch();
    const state = await response.json();
    if (replace) state.History.pop();
    await route.fulfill({ response, json: state });
  });
  await login(page);
  await page.getByRole("button", { name: "Диагностика и время" }).click();
  const sheet = page.getByRole("dialog");
  const slider = sheet.getByRole("slider");
  const confirm = sheet.getByRole("button", { name: "Показать срез" });
  await slider.press("ArrowLeft");
  await expect(confirm).toBeEnabled();
  const picked = await slider.getAttribute("aria-valuetext");
  replace = true;
  await page.evaluate(() => window.dispatchEvent(new Event("online")));
  await expect(sheet).toContainText("История обновилась");
  await expect(slider).toHaveAttribute("aria-valuetext", picked!);
  await expect(confirm).toBeDisabled();
  await slider.press("Enter");
  await context.setOffline(true);
  await slider.press("Home");
  await expect(confirm).toHaveAccessibleDescription(/Нет связи/);
  await expect(confirm).toBeDisabled();
  await slider.press("Enter");
  await page.keyboard.press("Escape");
  const refreshed = page.waitForResponse("**/api/state?mode=demo");
  await context.setOffline(false);
  expect((await refreshed).ok()).toBe(true);
  await expect(page.getByRole("button", { name: "Новая задача" })).toBeVisible();
  await expect(page).not.toHaveURL(/[?&]at=/);
  expect(reads).toEqual([]);
});

test("empty history explains the disabled scrubber; no request is possible", async ({ page }) => {
  await page.route("**/api/state?mode=demo", async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), History: [] } });
  });
  await login(page);
  await page.getByRole("button", { name: "Диагностика и время" }).click();
  const sheet = page.getByRole("dialog");
  const slider = sheet.getByRole("slider");
  await expect(slider).toBeDisabled();
  await expect(slider).toHaveAccessibleDescription("В истории пока нет отметок.");
  await expect(sheet.getByRole("button", { name: "Предыдущая отметка" })).toBeDisabled();
  await expect(sheet.getByRole("button", { name: "Следующая отметка" })).toBeDisabled();
  await expect(sheet.getByRole("button", { name: "Показать срез" })).toHaveCount(0);
});

test("palette and mode have independent keyboard choices and follow the OS again", async ({
  page,
}) => {
  await page.setViewportSize({ width: 320, height: 720 });
  await login(page);
  const trigger = page.getByRole("button", { name: /Оформление/ });
  const sheet = page.getByRole("dialog", { name: "Оформление" });
  const root = page.locator("html");
  await trigger.press("Enter");
  await expect(page.locator(".brand svg polyline")).toHaveCount(3);
  await expect(page.locator(".brand svg circle")).toHaveCount(3);
  await expect(page.locator(".brand svg path")).toHaveCount(0);
  await expect(sheet.getByRole("radio")).toHaveCount(7);
  await expect(sheet.getByRole("radio", { name: "Система" })).toBeChecked();
  await audit(page, "320-theme");
  for (const [palette, name] of Object.entries({
    graphite: "Графит",
    onyx: "Оникс",
    stone: "Камень",
    dusk: "Сумерки",
  })) {
    await sheet.getByRole("radio", { name }).check();
    await expect(root).toHaveAttribute("data-palette", palette);
    await sheet.getByRole("radio", { name: "Система" }).press("ArrowRight");
    await page.emulateMedia({ colorScheme: "dark" });
    await expect(root).toHaveAttribute("data-theme", "light");
    await sheet.getByRole("radio", { name: "Тёмная" }).check();
    await page.emulateMedia({ colorScheme: "light" });
    await expect(root).toHaveAttribute("data-theme", "dark");
    await sheet.getByRole("radio", { name: "Система" }).check();
    await expect(root).toHaveAttribute("data-theme", "light");
    await page.emulateMedia({ colorScheme: "dark" });
    await expect(root).toHaveAttribute("data-theme", "dark");
  }
  await page.keyboard.press("Escape");
  await expect(trigger).toBeFocused();
  await page.reload();
  await expect(trigger).toHaveAccessibleName("Оформление: Сумерки, Система");
  await expect(root).toHaveAttribute("data-theme", "dark");
});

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
  await expect(page.getByText("Только чтение", { exact: true })).toBeVisible();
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
  await dialog.getByRole("button", { name: /^Проект:/ }).click();
  await page.getByRole("option", { name: /Студия/ }).click();
  await dialog.getByRole("radio", { name: "Усиленный" }).check();
  await dialog.getByLabel("Описание задачи").fill("  Проверить сигнал  ");
  await dialog.getByLabel("Ожидаемый результат").fill("  Пики не срезаны  ");
  const pending = Promise.withResolvers<void>();
  const requests: string[] = [];
  await page.route("**/api/request?mode=demo", async (route) => {
    requests.push(route.request().method());
    await pending.promise;
    await route.continue();
  });
  const create = page.waitForResponse("**/api/request?mode=demo");
  await dialog.getByRole("button", { name: "Создать задачу" }).click();
  try {
    await expect(dialog.getByRole("button", { name: "Отправляем…" })).toBeDisabled();
    await dialog.locator("form").evaluate((form) => (form as HTMLFormElement).requestSubmit());
  } finally {
    pending.resolve();
  }
  const sent = await create;
  expect(requests).toEqual(["POST"]);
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
