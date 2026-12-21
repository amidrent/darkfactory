# Darkfactory Web v2.1 — Focus (`v3/web/`, `:7313`)

**Owner decision:** `OWNER-035-UDN-20261221-L1-GRAPHITE-FOCUS` (2026-12-21 15:31 UTC). Closes [§6 of the 0.3.5 spec](../../docs/specs/darkfactory-0.3.5-master-spec.md#6-open-user-decision-needed-udn) for M1-06: **L1 geometric DAG + Graphite + Focus inbox (Variant A), System mode**. Supersedes the v2 layout. Reference: Web 2.1 comparison `837bef9e1e493878f8dd4aefd6918f2c0f42d2a4`, not its data or access proposal.

**Target:** `v3/web/` embedded via `//go:embed all:dist` into `dfc` (`v3/internal/api/server.go`)

---

## 1. Visual direction and tokens

Put the next decision and recent requests first. The fork in the L1 mark repeats the direction of work in the pipeline. Use the palette accent for the shell mark, selection, focus and actions; the installed icon is always the white L1 on Graphite cobalt, not a different logo per mode.

| Palette | Light canvas / accent | Dark canvas / accent |
| --- | --- | --- |
| Graphite · Графит | `#f4f4f2` / `#164bc1` | `#171719` / `#a0bdff` |
| Onyx · Оникс | `#edf4f4` / `#006275` | `#080c0e` / `#63dcea` |
| Stone · Камень | `#f3eee6` / `#923b1e` | `#201c18` / `#f6ae81` |
| Dusk · Сумерки | `#eeeff8` / `#5838aa` | `#191a2b` / `#c4b0ff` |

- **Theme contract:** `useTheme()` exposes `palette` / `setPalette` and `mode` / `setMode` independently for the shell controls (M1-50). Keep the existing `df_theme` preference (`light`, `dark`, or `system`) and `df_palette` locally; no query parameters. Invalid or unavailable storage defaults to Graphite/System. System follows `prefers-color-scheme` immediately, including after a manual override. `<html data-palette data-theme>` selects the resolved tokens and `color-scheme`; `theme-color` follows the actual `--canvas` in `src/styles.css`.
- **Contrast:** at least 4.5:1 for body, secondary, placeholder and status text on canvas, reading panel, recessed well and tints; also check filled actions. Keep the 3px `:focus-visible` ring with a 3px gap, at least 3:1 against adjacent surfaces. Never rely on color alone. Respect reduced motion, zoom, safe areas, dynamic viewport and fixed navigation when scrolling to focus.
- **Geometry & Rhythm:**
  - Generous soft radii: cards `20px` (`18–24px`), primary pills/nav `9999px`, buttons & inputs `12px`, badges `9999px`.
  - 4px spacing grid, comfortable breathing room (`20–24px` card padding on desktop, `16px` on mobile), clear asymmetric 2-column widget grid on desktop (`1440px`) collapsing cleanly to single column on mobile (`390px`).
- **Typography (100% self-hosted offline — strict CSP `font-src 'self'`, zero binary files committed to git):**
  - Headings & UI copy: `@fontsource/onest` (bundled via npm/Vite into `dist/assets/*.woff2`) with `@fontsource/ibm-plex-sans` fallback.
  - IDs (`Q34`, `T135`, `SR112`, `P64`), SHAs, timestamps, counts, percentages: `@fontsource/ibm-plex-mono` with `font-variant-numeric: tabular-nums`.
  - All copy in crisp, natural Russian; technical IDs/models in English monospace.
- **Strict CSP Compliance (`style-src 'self'`, NO `'unsafe-inline'`):**
  - Zero inline `style="..."` attributes and zero `<style>` tags anywhere in rendered HTML/React!
  - Quota bars and slot meters use semantic `<progress>` or CSS/SVG classes without inline styles.

---

## 2. Information Architecture («Пульт оператора · 3 чистых экрана»)

### Navigation
- **Desktop (`>= 768px`):** top bar with Darkfactory mark on the left, centered floating pill switcher (`Требует тебя` with count badge | `Живой конвейер` | `Книга и метрики`), and compact right controls (live sync indicator + refresh button, palette and mode control, secondary `Диагностика` button).
- **Mobile (`390px`, `< 768px`):** compact top header (Darkfactory mark, live status/refresh, palette and mode control, diagnostics trigger) + **fixed thumb-zone bottom tab bar** (`Входящие` with badge, `Конвейер`, `Книга`, `safe-area-inset-bottom` aware, touch targets `>= 44px`). Bottom sheets for «Новая задача» and «Диагностика и время».

### Screen 1 — «Требует тебя» (Focus inbox, Variant A)

Decision first, recent requests alongside it in an independent desktop column. At 390px, stack the current decision, folded archive and first request above the fixed tabs. The structured inbox (M1-47) keeps the archive count and history accessible, groups revocations by day and opens two-line request summaries in a detail sheet. Folding never changes a fact.

1. **Открытые вопросы владельца (`Q`):** clear card with task/project context, concise question text, 1-tap option buttons (`POST /api/answer`), expandable comment field. For irreversible / `red_stop` questions, clicking triggers a compact **inline confirmation («Точно?» + «Подтвердить» / «Отмена»)** rather than a blocking modal alert.
2. **Достигнут лимит раундов SpecReview (`ROUND_CAP`):** 1-tap «Снять лимит раундов» + optional comment (`POST /api/decide`, `Ref: "ROUND_CAP"`, `Outcome: "approved"`).
3. **Открытые решения по спеке (`User decision needed`):** finding summary + expandable evidence, 1-tap «Одобрить», «Выбрать вариант» (inline choice input), and «Отклонить» (hidden when `review.Round >= maxRounds` to prevent self-deadlock, per `D-152`). Superseded capped cases excluded via `actionableSpecReviews`.
4. **Недавние активные решения (`state.Decisions`):** paginated compact widget with 1-click «Отозвать» protected by **inline confirmation («Точно отозвать?»)** (`POST /api/decide/revoke`).
5. **«+ Новая задача» (Bottom sheet on mobile / modal on desktop):** select from enrolled projects, profile (`quick` / `feature` / `hardened`), task text, expected outcome (`POST /api/request` with strict backend fields `{ Project, Text, Outcome, Profile }`), plus honest info pill noting automatic 1-shot `Simplify` (`D-153`) on `feature`/`hardened`.

### Screen 2 — «Живой конвейер» (Live Pipeline)
1. **Слоты и квоты семейств:** occupied slots (`Slots`), live remaining percentage per enrolled model (`state.Quota`), subtle amber/crimson warning below 10%.
2. **Сейчас в работе и последние запуски (`state.Runs`):** project, task/review ID, role (including `D-153` `simplify_finder`, `simplify_apply`, `simplify_check`, and 2-family `spec_review`), model, family, branch/SHA, duration, status/verdict.
3. **Живая очередь (`state.Queue` + active tasks):** filterable by project, showing priority, status, dependencies.
4. **Подключённые проекты (`state.Projects`):** task count, proof count, latest activity. **Clicking any project card filters both «Живой конвейер» and «Книга и метрики»** by that project, with a clear active filter chip to reset.

### Screen 3 — «Книга и метрики» (Book & Scorecard)
1. **Сводка Scorecard (`/api/scorecard`):** window switcher (`24h` | `7d` | `30d` | `all`), key KPIs (accepted proofs, first-pass rate, rework rate, total runs), and model breakdown table (worker / critic / spec_critic / arbiter).
2. **Книга квитанций (`state.Proofs`):** searchable by ID/SHA/model, filterable by project, paginated, displaying L1 / L2 / Hygiene check marks, `Simplify` badge when `SimplifiedFrom` is present, and timestamp.

### Secondary Sheet — «Диагностика и время»
- Accessible via secondary header button; never clutters the 3 primary screens.
- Contains host health (`state.Hosts`), provider probes (`state.Probes`), diagnostics (`state.Diagnostics`), auth warnings (`state.auth_warnings`), snapshot export link (`/api/snapshot`), and read-only time-travel scrubber over `state.History` (with clear read-only history banner and instant return to live).

---

## 3. Production Auth, Live Sync & Mobile PWA Contract

- **Same-origin Auth & Proxy Compatibility:**
  - ALL `fetch` requests MUST pass `credentials: "same-origin"` so Tailscale (`api_tailscale`) and `bb connect` auth proxies work natively without manual `DF_OWNER_KEY`.
  - When server returns `401`/`403` (e.g. local `127.0.0.1:7313` without Tailscale identity), show a clean inline owner-key sign-in card (sent via the `Authorization` header, stored only in `sessionStorage`, never in URL query!).
  - Preserve `/miniapp/` base path support and `live` / `demo` mode support (`?mode=live|demo`).
- **Live Updates:**
  - Connect `EventSource` to `/api/events?mode=...` (pausing when `document.hidden` is true, falling back gracefully to 30s polling if SSE drops, showing concise freshness readout «Обновлено Nс назад» + manual refresh button).
  - Immediately refresh queries after any successful owner POST action.
- **Full Mobile PWA (`manifest.webmanifest` + PNG icons + `sw.js`):**
  - `v3/web/public/manifest.webmanifest` (`display: "standalone"`, `start_url: "/"`, `192x192`, `512x512`, `maskable 512x512`).
  - `public/icons/icon.svg` is the source for the shell and `scripts/gen-pwa-icons.mjs`. `npm run build` generates `dist/icons/{icon-192.png,icon-512.png,icon-maskable-512.png,apple-touch-icon.png}` (Apple: 180px). Keep the maskable mark inside the central 80% diameter circle. Never commit rasters.
  - `v3/web/public/sw.js` — lightweight Service Worker caching ONLY static app shell (`/`, `/manifest.webmanifest`, `/icons/*`, `/assets/*`); **strictly network-only (ZERO caching)** for `/api/*`, `/miniapp/api/*`, `/healthz`, and all non-GET requests.
  - Offline banner shown gracefully when `navigator.onLine === false` or network unreachable, with 1-tap retry.
  - `v3/internal/api/server.go` minimal update: add `manifest-src 'self'; worker-src 'self';` to CSP (preserving `script-src 'self'; style-src 'self'`), and allow static GET/HEAD for `/manifest.webmanifest` (`application/manifest+json`), `/sw.js` (`application/javascript; charset=utf-8`), and `/icons/` (under the exact same host/origin/same-origin checks).

## 4. Release evidence (D-118, pending installation)

Bind the decision ID above and exact build SHA to **both** private phone and desktop receipts. Verify installed and updated icons, Focus layout, keyboard/touch focus above tabs and dialogs, all four palettes in Light/Dark/System, OS changes both ways and measured contrast. Include the M1-54 receipt before M1-58 retires the comparison. Browser emulation is not installed-device evidence. Roll back the resolver, styles and matching icon/manifest build together.
