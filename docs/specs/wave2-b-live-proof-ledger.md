# Wave 2-B · Реестр развёртывания и приёмки (`W2B-LP-00`)

| Срез и SHA | Где развёрнут | Что проверять |
|---|---|---|
| Wave A-1 `024cb377` | `cloud-worker` и `laptop` | OpenCode Go: квоты по трём окнам и маршрутизация задач демоном `dfc`. |
| Wave A-2 `69c4c9c1` | `cloud-worker` и `laptop` | Навыки Stage 3/5, лимит в три раунда ревью спеки, Gemini Helium и модули Herdr. |
| Glass-Box [docs/ARCHITECTURE.md](../ARCHITECTURE.md) `7d6ad7cc` | `cloud-worker` | Описание архитектуры v3 Go: `dfc` + `book.db` + Herdr. |
| Wave B `ec083386` | `cloud-worker` | `slots: 4/8` (проект/флот), `local_merge: true` для `darkfactory`, автоматическое перебазирование и Worktree GC. |

**Маршрутизация OpenCode Go в Wave A-1 и A-2 — `[AWAITING_LIVE_OPENCODE_USAGE_FEED]`.** На `cloud-worker` отсутствует `opencode-usage.json` (`probe:pi = QUOTA_UNAVAILABLE`), поэтому демон не назначает задачи OpenCode Go.

**Приёмка Wave B по `D-118` — `[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`.** Развёртывание не означает приёмку. Условие запуска `D-146` не выполнено. Для приёмки нужны одновременно:

1. На `cloud-worker` — `~/.local/state/darkfactory/opencode-usage.json` не старше 5 минут со всеми тремя окнами: `rolling`, `weekly`, `monthly`.
2. В `book.db` — ID завершённых боевых запусков `worker` и ревью `5A`/`5B` на `pi/deepseek-v4.1-flash`.
3. Все остальные [проверки D-118](wave2-b-parallelism-spec.md), включая [Stage 6 для одного `Request.ID`](wave2-b-live-proof-spec.md): параллельное исполнение ветвей, локальное слияние, автоперебазирование без повторных запусков, безопасный Worktree GC и закрытие запроса только при слиянии Join.

**`D-148` — мораторий на новые функции `dfc` после Wave B.** Следующий шаг — подключить не менее двух внешних проектов к `dfc` и провести через него реальные задачи. Для каждого проекта подтвердить по `book.db` и Git слияние изменений в его собственную ветку.
