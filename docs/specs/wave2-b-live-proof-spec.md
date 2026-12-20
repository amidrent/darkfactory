# Wave 2-B Live Parallelism Diamond Proof & Docs Alignment (`D-118`, `D-148`)

**Status:** Stage 3 Final Round 3 (`dfc spec-review --previous-id SR86`, closing `W2B-LP-LIVE-GC`)
**Project:** `darkfactory` (`~/projects/darkfactory`)
**Purpose:** Execute a real 4-ticket **Diamond Plan** (`W2B-LP-00` Contract -> parallel disjoint `W2B-LP-01` + `W2B-LP-02` -> `W2B-LP-03` Join) natively inside the deployed Wave B `dfc` (`slots: 4`, `local_merge: true`) to close two real documentation drifts (`docs/lead-intake.md` `D-88/D-137` wording and `docs/STATUS.md` current v3 Go baseline) while exercising live concurrency, mechanical auto-rebase, `local_merge`, Worktree GC, and Join-only request closure without adding any new factory features (`D-148`).

## Accepted Decisions & Honest Status Rules
- **D-137 (Narrow `D-88`):** `openai` is excluded ONLY for live offensive red-team, prompt-injection fuzzing, or CVE-exploit harnesses; ordinary defensive code, sandboxes, auth, webhooks, and code review are allowed on OpenAI.
- **D-148 (Moratorium & External Onboarding):** No new factory self-development features after Wave B; immediately proceed to combat onboarding and real ticket runs on `>= 2` external projects through `dfc` with live merges into those external projects' own branches.
- **D-118 Honest Status Rule (`W2B-LP-LIVE-STATUS`):** Distinguish deployed components from full Wave B `D-118` acceptance. Because `~/.local/state/darkfactory/opencode-usage.json` (fresh `<= 5 min`, rolling/weekly/monthly) is currently absent on `cloud-worker` (`probe:pi = QUOTA_UNAVAILABLE`), Wave B MUST be labeled **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** (NEVER `[LIVE]` / complete, and NEVER treated as meeting the `D-146` prerequisite!) until BOTH the fresh 3-window feed AND completed live `book.db` worker + `5A`/`5B` review run IDs on `pi/deepseek-v4.1-flash` are evidenced alongside all other `D-118` checks.

## Diamond Tickets (Contract -> 2 Disjoint Branches -> Thin Join)

### 1. `W2B-LP-00` — Contract (`deps: []`, `AllowedPaths: ["docs/specs/wave2-b-live-proof-ledger.md"]`)
- Create concise `docs/specs/wave2-b-live-proof-ledger.md` defining the shared live status labels and verification table for Wave A-1 (`024cb377`), Wave A-2 (`69c4c9c1`), Glass-Box `docs/ARCHITECTURE.md` (`7d6ad7cc`), Wave B (`ec083386`, explicitly **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** until fresh 3-window `opencode-usage.json` + completed live `book.db` worker & `5A`/`5B` run IDs on `pi/deepseek-v4.1-flash` are evidenced), and the `D-148` moratorium + `>= 2` external project onboarding with live merges into their branches.
- Worker verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check --repo . --range <base>..HEAD` (`0 hits`).

### 2. `W2B-LP-01` — Branch A (`deps: ["W2B-LP-00"]`, `AllowedPaths: ["docs/lead-intake.md"]`)
- Update Stage 3 and Stage 5 descriptions in `docs/lead-intake.md` to reflect the narrowed `D-88 / D-137` rule (`openai` excluded ONLY for live offensive red-team, prompt-injection fuzzing, or CVE-exploit harnesses; ordinary defensive code, sandboxes, auth, webhooks, and code review are allowed on OpenAI), matching `AGENTS.md` and `docs/TEAM_LEAD_ROLE_CONTRACT.md`.
- Preserve all other sections, links, and the `Stage 2 · Diamond Plan («Ромб»)` subsection intact.
- Worker verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check --repo . --range <base>..HEAD` (`0 hits`).

### 3. `W2B-LP-02` — Branch B (`deps: ["W2B-LP-00"]`, `AllowedPaths: ["docs/STATUS.md"]`)
- Prepend a concise `## Текущий базлайн v3 Go (dfc + book.db + Herdr)` section at the top of `docs/STATUS.md` matching `docs/specs/wave2-b-live-proof-ledger.md`:
  - Wave A-1 (`024cb377`) & Wave A-2 (`69c4c9c1`): deployed on `cloud-worker` + `laptop`, with `OpenCode Go` daemon routing honestly `[AWAITING_LIVE_OPENCODE_USAGE_FEED]`.
  - Glass-Box `docs/ARCHITECTURE.md` (`7d6ad7cc`) & Wave B (`ec083386`): deployed on `cloud-worker` (`slots: 4/8`, `local_merge`, Worktree GC), acceptance explicitly **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** (NOT triggering `D-146` until fresh `<= 5 min` 3-window `opencode-usage.json` + completed live `book.db` worker & `5A`/`5B` run IDs on `pi/deepseek-v4.1-flash` are evidenced alongside all `D-118` checks).
  - `D-148` moratorium on `dfc` self-development: next priority is combat onboarding and real ticket runs on `>= 2` external projects through `dfc` with live merges into those external projects' own branches.
- Preserve the existing `## Бэклог Wave 2` (`D-146`) and historical v1.2.0 ledger below without breaking links.
- Worker verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check --repo . --range <base>..HEAD` (`0 hits`).

### 4. `W2B-LP-03` — Thin Join (`deps: ["W2B-LP-01", "W2B-LP-02"]`, `AllowedPaths: ["docs/ARCHITECTURE.md"]`)
- Add a concise 2-line cross-reference at the end of Section 1 of `docs/ARCHITECTURE.md` linking [wave2-b-live-proof-ledger.md](specs/wave2-b-live-proof-ledger.md) and the Diamond Plan section of [lead-intake.md](lead-intake.md) (verifying both `W2B-LP-01` and `W2B-LP-02` edits are present in the Join checkout).
- Worker verification: `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/...` and `dfc hygiene-check --repo . --range <base>..HEAD` (`0 hits`).

## Stage 6 Lead Verification Checklist (Separate from Worker DoDs — `W2B-LP-RUN-EVIDENCE`)
After the enqueued request completes in live `dfc`, the Team Lead MUST independently verify from live `book.db` and `git` for the **exact same `Request.ID`** (any missing item keeps live parallelism proof incomplete):
1. Stage 3 `dfc spec-review` passed in `<= 3` rounds.
2. `W2B-LP-00` (Contract) landed first via `local_merge`, leaving `Request.Status == "active"` (`Closed == 0`).
3. Parallel branches `W2B-LP-01` and `W2B-LP-02` had overlapping live task intervals (`t1.Start < t2.End && t2.Start < t1.End`).
4. First branch fast-forwarded local `main` `M0 -> M1` with `Request.Status` still `"active"`.
5. Second branch completed WITHOUT `BASE_MOVED` and WITHOUT repeat worker or `5A`/`5B` LLM runs, recording an immutable `book.Proof` with `ReviewedSHA != SHA`, `RebasedFrom == M0`, `RebasedReplayBase`, `Main == M1`, `Merge == SHA`, green `RebaseL1`, and matching `DiffSHA256` verified by reproducing BOTH `RebasedReplayBase..ReviewedSHA` and `Main..SHA` via `git diff --binary --no-ext-diff --no-textconv --no-renames --ignore-submodules=none` on the live repo (with safe non-destructive live worktree GC and durable `refs/df-reviewed/*` anchor present; any aggressive `git reflog expire --expire=now --all && git gc --prune=now` check runs strictly in a disposable independent clone preserving the live refs, NEVER on the live repository), while `Request.Status` remained `"active"`.
6. Thin Join `W2B-LP-03` merged onto the post-branch `main`, transitioning `Request.Status` to `"done"` and setting `Request.Closed > 0` **exactly once**.
7. `dfc hygiene-check --repo . --range <pre-diamond-sha>..HEAD` returns `0 hits`.
8. **DeepSeek `D-118` Gate:** Wave B acceptance remains honestly **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** until fresh `<= 5 min` rolling/weekly/monthly `~/.local/state/darkfactory/opencode-usage.json` AND completed live `book.db` worker + `5A`/`5B` run IDs on `pi/deepseek-v4.1-flash` are evidenced.
