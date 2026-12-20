# Wave 2-B Live Parallelism Proof & Docs Alignment (`D-118`, `D-148`)

**Status:** Stage 3 Ready (`dfc spec-review`)
**Project:** `darkfactory` (`~/projects/darkfactory`)
**Purpose:** Close two real documentation drifts (`docs/lead-intake.md` `D-88/D-137` wording and `docs/STATUS.md` live v3 baseline + `D-148` moratorium) via a 2-ticket parallel disjoint plan executed natively in the newly deployed Wave B `dfc` (`slots: 4`, `local_merge: true`), proving live concurrent execution, mechanical auto-rebase without `BASE_MOVED` or repeat LLM review, `local_merge` fast-forward integration, and automatic request closure (`D-118`) without adding any new factory features (`D-148`).

## Accepted Decisions
- **D-137 (Narrow `D-88`):** `openai` is excluded ONLY for live offensive red-team, prompt-injection fuzzing, or CVE-exploit harnesses; ordinary defensive code, sandboxes, auth, webhooks, and code review are allowed on OpenAI.
- **D-148 (Moratorium & Glass-Box Baseline):** No new factory self-development features after Wave B; update living docs to match the real v3 Go baseline and proceed immediately to external project onboarding.

## Tickets (2 Parallel Disjoint Docs Tickets)

### 1. `W2B-LP-01` (`docs/lead-intake.md`)
- Update Stage 3 and Stage 5 rows in `docs/lead-intake.md` (currently lines 11 and 13) so they accurately reflect the narrowed `D-88 / D-137` rule (`openai` excluded ONLY on tasks with live offensive red-team / prompt-injection fuzzing / CVE-exploit harnesses, matching `AGENTS.md` and `docs/TEAM_LEAD_ROLE_CONTRACT.md`, NOT blanket exclusion on every `hardened` task).
- Preserve all existing sections, links, and the new `Stage 2 · Diamond Plan («Ромб»)` subsection intact.
- Verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check` (`0 hits`).

### 2. `W2B-LP-02` (`docs/STATUS.md`)
- Add a concise `## Текущий живой базлайн v3 Go (dfc + book.db + Herdr)` section at the top of `docs/STATUS.md` (above the historical v1.2.0 section, preserving the existing `## Бэклог Wave 2` / `D-146` entry and historical ledger below) recording:
  - Wave A-1 (`024cb377`) & Wave A-2 (`69c4c9c1`): `[LIVE]` on `cloud-worker` + `laptop` (`MaxSpecReviewRounds = 3`, mounted Stage 3/5 catalog skills in `bwrap-ro`/`bwrap-rw`, `agy/gemini-helium` `D-145`, `ops/herdr 0.1.21` self-contained mods, `OpenCode Go` Lego wiring honestly `[AWAITING_LIVE_OPENCODE_USAGE_FEED]` until `cloud-hub` feed push).
  - Glass-Box `docs/ARCHITECTURE.md` (`7d6ad7cc`) & Wave B (`ec083386`): `[LIVE]` (`Disjoint-AllowedPaths` Merge Queue, mechanical auto-rebase + `DiffSHA256` + post-rebase L1, `local_merge`, ownership-proven Worktree GC, `slots: 4/8`).
  - `D-148` moratorium on `dfc` self-development: next step is combat onboarding and live runs of `>= 2` external projects through `dfc`.
- Verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check` (`0 hits`).
