# M2 Wave 1 — Go Guard Oracles & Deterministic `dfc mutate-check` (`M2-03`, `M2-04`)

## 1. Purpose & Parent Contract

This execution specification implements tickets **`M2-03`** and **`M2-04`** from the owner-approved Darkfactory 0.3.5 master contract (`docs/specs/darkfactory-0.3.5-master-spec.md` §3.8.1 and `docs/specs/darkfactory-0.3.5-tickets.md`), strictly scoped inside the `darkfactory` repository.

- **`M2-03`**: Bind and verify the exact five named Go guard oracle tests (`TestRejectProjectionHeadDrift`, `TestRejectStaleAttemptToken`, `TestRejectSupersededPass`, `TestRejectSameFamilyArbiter`, `TestNoRecoveryGrandchild`) with stable assertion markers and positive + negative controls.
- **`M2-04`**: Implement deterministic `dfc mutate-check --repo DIR --json` in `v3/internal/mutation/` and `v3/cmd/df3/mutate.go` (wired in `v3/cmd/df3/main.go`), applying exactly five Go AST single-site mutations via isolated `-overlay` files in private temp directories without ever mutating the checkout.

## 2. Exact Verified Guard Sites & Oracle Matrix (Pinned to `HEAD`)

Every site below has been verified directly against the current codebase. Each site maps 1-to-1 to a single logical AST replacement, a named Go test, and a stable assertion marker emitted in test output on failure (`MUTATION_ORACLE:<site_id>`):

| # | Site ID | Source File & Function | Guard Expression Replaced (AST) | Named Test & Package | Stable Failure Marker |
|---|---|---|---|---|---|
| 1 | `projection_head_drift` | `v3/internal/book/projection.go` (`verifyProjectionTail`) | Bypass the head/tail integrity check `seq != h.seq-n \|\| ... \|\| hash != want \|\| digest(seq, m, typ, prev, p) != hash \|\| ...` (replace `IfStmt.Cond` with `false` while keeping `tail = m` intact so `readProjection` does not mask the mutant) | `TestRejectProjectionHeadDrift` (`./internal/book`, `v3/internal/book/current_test.go`) | `MUTATION_ORACLE:projection_head_drift` |
| 2 | `stale_attempt_token` | `v3/internal/engine/engine.go` (`(*attempt).change`) | Bypass owned-token admission `a.l.ID != a.t.ID \|\| a.l.Token != x.Leases[a.t.ID].Token` (replace `IfStmt.Cond` with `false`) | `TestRejectStaleAttemptToken` (`./internal/engine`, `v3/internal/engine/lease_test.go`) | `MUTATION_ORACLE:stale_attempt_token` |
| 3 | `superseded_pass` | `v3/internal/engine/engine.go` (`CanExecuteCodeTask`) | Bypass superseding-round rejection `other.CaseID == sr.CaseID && other.Round > sr.Round` inside the `for _, other := range s.SpecReviews` loop (replace `IfStmt.Cond` with `false`) | `TestRejectSupersededPass` (`./internal/engine`, `v3/internal/engine/enqueue_test.go`) | `MUTATION_ORACLE:superseded_pass` |
| 4 | `same_family_arbiter` | `v3/internal/release/release.go` (`(*proofValidator).approval`) | Bypass `a.Family == critic.Family` inside the `if !ok \|\| ... \|\| a.Family == critic.Family` check (replace `a.Family == critic.Family` with `false`) | `TestRejectSameFamilyArbiter` (`./internal/release`, `v3/internal/release/mutation_test.go`) | `MUTATION_ORACLE:same_family_arbiter` |
| 5 | `no_recovery_grandchild` | `v3/internal/release/release.go` (`Record`) | Bypass recovery-parent stop predicate `if t.Role == "recovery"` (replace `IfStmt.Cond` with `false`) | `TestNoRecoveryGrandchild` (`./internal/release`, `v3/internal/release/release_test.go`) | `MUTATION_ORACLE:no_recovery_grandchild` |

## 3. Ticket Specifications

### 3.1 `M2-03` — Bind the Five Go Guard Oracles

- **AllowedPaths:**
  - `v3/internal/book/current_test.go`
  - `v3/internal/engine/lease_test.go`
  - `v3/internal/engine/enqueue_test.go`
  - `v3/internal/release/release_test.go`
  - `v3/internal/release/mutation_test.go` (new)
- **Requirements:**
  1. Preserve all existing test assertions in `current_test.go`, `lease_test.go`, `enqueue_test.go`, and `release_test.go`; do not weaken or delete any test.
  2. Keep `TestRejectProjectionHeadDrift` in `v3/internal/book/current_test.go`, `TestRejectStaleAttemptToken` in `v3/internal/engine/lease_test.go`, and `TestNoRecoveryGrandchild` in `v3/internal/release/release_test.go` (do not duplicate symbols across files). Add the exact stable marker strings `MUTATION_ORACLE:projection_head_drift`, `MUTATION_ORACLE:stale_attempt_token`, and `MUTATION_ORACLE:no_recovery_grandchild` to their failure messages on guard bypass, and ensure each includes both a passing positive baseline assertion and the targeted negative rejection assertion.
  3. Add `TestRejectSupersededPass` in `v3/internal/engine/enqueue_test.go`: construct a valid `book.State` with a passing round-1 `SpecReview` (`SR1`, `CaseID: "c1"`, `Round: 1`, `Status: "pass"`, `OpenFindings: 0`) and a code task referencing `SR1`. First assert positive baseline (`CanExecuteCodeTask` returns `true` when `SR1` is the latest round). Then add a superseding round-2 `SpecReview` (`SR2`, `CaseID: "c1"`, `Round: 2`, `Status: "revise"` or `"pass"`), and assert `CanExecuteCodeTask` returns `false`; on failure emit `MUTATION_ORACLE:superseded_pass`.
  4. Add `TestRejectSameFamilyArbiter` in `v3/internal/release/mutation_test.go`: construct a valid `DEADLOCK` critic run (`Family: "deepseek"`) after a worker run (`Family: "openai"`) and test `Green(s, p)` with (a) an independent arbiter (`Family: "google"`) asserting `Green == true` (positive baseline), and (b) a same-family arbiter (`Family: "deepseek" == critic.Family`, `!= worker.Family`) asserting `Green == false`, failing with `MUTATION_ORACLE:same_family_arbiter`.
  5. Verify no secondary guard accidentally masks any of the five single-site mutations.
- **L1:** `cd v3 && go vet ./... && go test -race -count=1 ./internal/book ./internal/engine ./internal/release`

### 3.2 `M2-04` — Deterministic `dfc mutate-check`

- **AllowedPaths:**
  - `v3/cmd/df3/main.go`
  - `v3/cmd/df3/mutate.go` (new)
  - `v3/internal/mutation/runner.go` (new)
  - `v3/internal/mutation/sites.go` (new)
  - `v3/internal/mutation/runner_test.go` (new)
- **Requirements:**
  1. **CLI (`v3/cmd/df3/main.go`, `v3/cmd/df3/mutate.go`):**
     - Add `mutate-check` subcommand to `main.go` dispatch and `--help` output: `dfc mutate-check --repo DIR [--json] [--timeout DURATION]`.
     - Require `--repo DIR` pointing to a clean Git checkout of Darkfactory (verify clean `git status --porcelain` and resolve exact `HEAD` SHA via `git rev-parse HEAD`; reject dirty repo with nonzero exit and clear fault code).
     - Never write to the repository checkout or installed runtime; write all mutated files and Go `-overlay` JSON files only into a private `0700` temp dir cleaned up via `defer os.RemoveAll`.
  2. **AST Site Locator & Fingerprint (`v3/internal/mutation/sites.go`):**
     - Define the exact 5 site specs matching §2 (`projection_head_drift`, `stale_attempt_token`, `superseded_pass`, `same_family_arbiter`, `no_recovery_grandchild`), each with `ID`, `RelPath`, `FuncName`, `Package`, `TestName`, `Marker`, and an AST matcher/mutator using `go/parser`, `go/ast`, `go/printer`, `go/token`.
     - Fail closed if any site matches `0` or `>1` AST nodes (anchor drift or duplicate site), if the rendered Go source fails to re-parse cleanly, or if any duplicate site ID/test name is registered.
     - Compute a deterministic SHA-256 fingerprint of the matched original AST node and mutated file bytes for each site.
  3. **Execution & Classification (`v3/internal/mutation/runner.go`):**
     - **Baseline pass first:** before running any mutant, run each unique target package / named test cleanly without overlay (`go test -count=1 -json -run '^TestName$' PACKAGE` from `<repo>/v3` with `GOPROXY=off`, `GOSUMDB=off`, `GOWORK=off`, bounded per-test timeout). Fail closed if any baseline test fails, skips, or runs 0 tests.
     - **Mutant execution:** for each of the 5 sites, write the mutated source to the private temp dir, emit a valid Go `-overlay` JSON mapping `<abs_repo_path> -> <tmp_mutated_path>`, and execute `go test -count=1 -json -overlay=<overlay.json> -run '^<TestName>$' <Package>` from `<repo>/v3` with network-off env (`GOPROXY=off`, `GOSUMDB=off`, `GOWORK=off`) and bounded context timeout.
     - **Strict JSON event parsing (`go test -json`):** require ALL of:
       1. Nonzero process exit code (not timeout/context canceled);
       2. A `run` event for the exact `TestName`;
       3. An `output` event for `TestName` (or its subtest `TestName/...`) containing the exact required `Marker` (`MUTATION_ORACLE:<site_id>`);
       4. A `fail` event for `TestName`;
       5. Absence of `skip`, `panic:` output, build failure (`FailedBuild` / `Action == "build-fail"`), or `"testing: warning: no tests to run"`.
     - Classify each site verdict explicitly (`killed`, `survived`, `build_error`, `panic`, `skipped`, `wrong_failure`, `timeout`, `no_tests`, `anchor_drift`).
     - Overall result is `ok: true` ONLY when `killed == 5 && total == 5` and repository cleanliness after run equals pre-run `HEAD` with empty `git status --porcelain`.
     - JSON report schema includes: `ok`, `base_sha`, `killed`, `total`, `duration_ms`, and `results[]` (`id`, `file`, `function`, `package`, `test`, `marker`, `site_sha256`, `verdict`, `duration_ms`, `detail`).
  4. **Unit & Integration Tests (`v3/internal/mutation/runner_test.go`):**
     - Test AST site matching against the real repo (`v3/`), verifying all 5 sites match uniquely and re-parse cleanly.
     - Test negative runner classifications: dirty checkout rejection, anchor drift (0 matches / >1 matches), survived mutant, build error, panic, skip, wrong failure (missing assertion marker), no tests, and timeout.
     - Test end-to-end `Run()` on a temporary clean git clone/copy (or real clean repo when clean) confirming `killed == 5, total == 5`, unchanged checkout, and nonzero failure when an oracle's marker is altered in an isolated temp copy.
- **L1:** `cd v3 && go vet ./... && go test -race -count=1 ./internal/mutation ./cmd/df3 && go test -race -count=1 ./...`

## 4. Non-Goals & Safety Invariants

- Do NOT modify `v3/internal/book/projection.go`, `v3/internal/engine/engine.go`, or `v3/internal/release/release.go` (production code guards stay untouched — only tests and the new `v3/internal/mutation` / `v3/cmd/df3/mutate.go` tooling are added).
- Do NOT modify `specs/tla/*`, `v3/Makefile`, or any external repository.
- Zero secrets, zero hostnames, zero absolute user paths, zero external network calls during `dfc mutate-check`.
