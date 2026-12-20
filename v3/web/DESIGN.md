# Darkfactory Web v2 — Quiet Modular Widgets (`v3/web/`, `:7313`)

**Status:** Locked Production Design Contract (Owner Approved — Stage A Variant B + Mobile PWA)
**Target:** `v3/web/` embedded via `//go:embed all:dist` into `dfc` (`v3/internal/api/server.go`)

---

## 1. Visual Direction & Tokens (Variant B · Quiet Modular Widgets)

- **Thesis:** Put the next owner decision first, not aggregate telemetry. Calm, airy, high-signal operator desk that feels native both on a `390px` phone installed to Home Screen and on a `1440px` desktop monitor.
- **Surface System (WCAG AA >= 4.5:1 text contrast, zero neon, zero gradients, zero punctuation clutter `·`/`→`):**
  - **Light theme (daylight stone):** canvas `#EDEFF2`, card surface `#FFFFFF`, recessed surface `#F4F6F9`, subtle border `#DCE1E8`, primary ink `#111827`, secondary ink `#4B5563`, primary accent cobalt `#2558D4` (tinted surface `#EBF1FD`), positive sage `#1F7A52`, warning amber `#B45309`, danger crimson `#B91C1C`.
  - **Dark theme (midnight slate):** canvas `#101318`, card surface `#181D25`, recessed surface `#13171E`, subtle border `#262E3B`, primary ink `#F3F5F8`, secondary ink `#9CA6B8`, primary accent soft cobalt `#9DBBFF` (button fill `#A9C4FF` with dark ink `#0D1526` or `#2F63E0` with white ink >= 4.5:1), positive sage `#56C28F`, warning amber `#F0B45A`, danger crimson `#F27C7C`.
  - **Default theme:** follows system `prefers-color-scheme` with manual toggle (`Тёмная` / `Светлая`) persisted in `localStorage` and dynamic `<meta name="theme-color">` sync.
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
- **Desktop (`>= 768px`):** top bar with Darkfactory mark on the left, centered floating pill switcher (`Требует тебя` with count badge | `Живой конвейер` | `Книга и метрики`), and compact right controls (live sync indicator + refresh button, theme toggle, secondary `Диагностика` button).
- **Mobile (`390px`, `< 768px`):** compact top header (Darkfactory mark, live status/refresh, theme toggle, diagnostics trigger) + **fixed thumb-zone bottom tab bar** (`Входящие` with badge, `Конвейер`, `Книга`, `safe-area-inset-bottom` aware, touch targets `>= 44px`). Bottom sheets for «Новая задача» and «Диагностика и время».

### Screen 1 — «Требует тебя» (Action Inbox)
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
  - `v3/web/public/icons/icon.svg` (text SVG source in git) + build-time deterministic Node script `v3/web/scripts/gen-pwa-icons.mjs` emitting `dist/icons/{icon-192.png,icon-512.png,icon-maskable-512.png,apple-touch-icon.png}` during `npm run build` (zero binary files in git so `dfc hygiene-check` stays at 0 hits, while real PNGs are embedded via `//go:embed all:dist`!).
  - `v3/web/public/sw.js` — lightweight Service Worker caching ONLY static app shell (`/`, `/manifest.webmanifest`, `/icons/*`, `/assets/*`); **strictly network-only (ZERO caching)** for `/api/*`, `/miniapp/api/*`, `/healthz`, and all non-GET requests.
  - Offline banner shown gracefully when `navigator.onLine === false` or network unreachable, with 1-tap retry.
  - `v3/internal/api/server.go` minimal update: add `manifest-src 'self'; worker-src 'self';` to CSP (preserving `script-src 'self'; style-src 'self'`), and allow static GET/HEAD for `/manifest.webmanifest` (`application/manifest+json`), `/sw.js` (`application/javascript; charset=utf-8`), and `/icons/` (under the exact same host/origin/same-origin checks).
