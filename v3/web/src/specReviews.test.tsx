import { renderToStaticMarkup as render } from "react-dom/server";
import { afterEach, expect, test, vi } from "vitest";
import {
  actionableSpecReviews,
  type Decision,
  type SpecFinding,
  type SpecReview,
  type State,
} from "./model";
import { postOwnerAction, specDecisionPayload } from "./owner";
import { ActionInbox, inboxItems } from "./components/ActionInbox";
import { SpecReviewActions } from "./components/SpecReviewActions";

const finding: SpecFinding = {
  ID: "F1",
  Category: "Requirements conflict",
  EvidenceRef: "Section 3 <choice>",
  Status: "still_open",
  ResolutionMarker: "User decision needed",
};
const review: SpecReview = {
  ID: "SR5",
  CaseID: "case-a",
  PreviousID: "SR4",
  Project: "demo",
  Round: 5,
  SpecPath: "spec.md",
  Status: "block",
  OpenFindings: 1,
  Findings: [finding],
  At: 50,
};
const state: State = {
  At: 100,
  SpecReviews: { SR5: review },
  Queue: [],
  Hosts: {},
  Quota: null,
  Slots: 1,
  Free: 0,
  Diagnostics: {},
  Writable: true,
  Demo: false,
};
const reset: Decision = {
  ID: "D1",
  Actor: "owner",
  Project: review.Project,
  CaseID: review.CaseID,
  Kind: "spec_finding",
  Ref: "ROUND_CAP",
  Outcome: "approved",
  AuthSource: "api_tailscale",
  Reason: "start again",
  At: 60,
};
const choice = { ...reset, ID: "D2", Ref: "F1", Outcome: "selected_option", ChoiceText: "option B" };
const decided = { ...state, Decisions: { D1: reset, D2: choice } };
const actions = (s: State) => render(
  <SpecReviewActions reviews={actionableSpecReviews(s)} submit={s.Writable ? vi.fn() : undefined} />,
);
afterEach(() => {
  vi.unstubAllGlobals();
});

test("only latest non-pass rounds, live cap or fallback, and open owner findings", () => {
  const latest: SpecReview = {
    ...review,
    ID: "SR6",
    Round: 6,
    Findings: [
      { ...finding, Status: "open" },
      { ...finding, ID: "F2", Status: "fixed" },
      { ...finding, ID: "F3", ResolutionMarker: "Author fix" },
    ],
  };
  const s = {
    ...state,
    MaxSpecReviewRounds: 7,
    SpecReviews: { SR6: latest, SR5: review },
  };
  expect(actionableSpecReviews(s)).toEqual([
    {
      review: latest,
      maxRounds: 7,
      needsRoundCapReset: false,
      pendingDecisions: [latest.Findings![0]],
    },
  ]);
  expect(
    actionableSpecReviews({
      ...s,
      SpecReviews: { SR6: { ...latest, Status: "pass" }, SR5: review },
    }),
  ).toEqual([]);
  expect(actionableSpecReviews(state)[0]).toMatchObject({
    maxRounds: 5,
    needsRoundCapReset: true,
    pendingDecisions: [finding],
  });
  expect(actionableSpecReviews({ ...state, SpecReviews: undefined })).toEqual(
    [],
  );
});

test("only active matching owner decisions suppress their own actions", () => {
  expect(actionableSpecReviews(decided)).toEqual([]);
  for (const mismatch of [
    { Project: "other" },
    { CaseID: "other" },
    { Actor: "worker" },
    { Kind: "urgent_fast_track" },
    { Ref: "another" },
    { Outcome: "rejected" },
    { ExpiresAt: state.At },
    { At: state.At + 1 },
  ]) {
    expect(
      actionableSpecReviews({
        ...state,
        Decisions: { D1: { ...reset, ...mismatch }, D2: choice },
      })[0],
    ).toMatchObject({ needsRoundCapReset: true, pendingDecisions: [] });
  }
  for (const id of [
    "decision_revoked:D1",
    "decision_consumed:D1",
    "decision_revoked:D2",
  ]) {
    const actions = actionableSpecReviews({
      ...decided,
      Signals: { [id]: { ID: id, Kind: id.split(":")[0], At: 90 } },
    });
    expect(actions[0].needsRoundCapReset).toBe(id.endsWith("D1"));
    expect(actions[0].pendingDecisions).toEqual(
      id.endsWith("D2") ? [finding] : [],
    );
  }
  // At round cap, Outcome: "rejected" does not clear a User decision needed finding
  // (book.approvedHistoricalReset requires approved or selected_option).
  expect(
    actionableSpecReviews({
      ...state,
      Decisions: { D1: reset, D2: { ...choice, Outcome: "rejected" } },
    }),
  ).toMatchObject([{ needsRoundCapReset: false, pendingDecisions: [finding] }]);

  // Below round cap, Outcome: "rejected" is valid and clears the finding for the next round.
  const midRound: SpecReview = { ...review, ID: "SR2", Round: 2 };
  expect(
    actionableSpecReviews({
      ...state,
      SpecReviews: { SR2: midRound },
      Decisions: { D2: { ...choice, Outcome: "rejected" } },
    }),
  ).toEqual([]);

  // Superseded capped Case A stays excluded even after ROUND_CAP expires or is revoked.
  const successor: SpecReview = {
    ...review,
    ID: "SR6",
    CaseID: "case-b",
    PreviousID: "",
    Round: 1,
    Status: "pass",
    OpenFindings: 0,
    Findings: [],
    At: 70,
  };
  expect(
    actionableSpecReviews({
      ...state,
      SpecReviews: { SR5: review, SR6: successor },
      Decisions: { D1: { ...reset, ExpiresAt: 80 } },
      Signals: { "decision_revoked:D1": { ID: "decision_revoked:D1", Kind: "decision_revoked", At: 85 } },
    }),
  ).toEqual([]);
});

const panel: SpecReview = {
  ...review,
  ID: "SR8",
  CaseID: "case-b",
  SpecPath: "docs/next.md",
  Round: 1,
  PreviousID: "",
  PanelSize: 1,
  PanelDegraded: true,
  Members: [{ RunID: "run-a" }],
  At: 1,
};

test("classification follows pre-panel Book format, not age, review ID, round or degraded status", () => {
  const legacy = { ...review, At: state.At };
  const snapshot = { ...state, SpecReviews: { SR5: legacy, SR8: panel } };
  for (const At of [state.At, state.At + 1000 * 86400000]) {
    const items = inboxItems({ ...snapshot, At });
    expect(items).toMatchObject({ count: 1, archiveCount: 2 });
    expect(items.reviews.map((r) => r.review)).toEqual([panel]);
    expect(items.archive.map((r) => r.review)).toEqual([legacy]);
    expect([...items.archive, ...items.reviews]).toEqual(actionableSpecReviews(snapshot));
  }
  const reversed = {
    SR5: { ...panel, ID: "SR5", PanelSize: 2, PanelDegraded: false, Members: [{ RunID: "a" }, { RunID: "b" }] },
    SR8: { ...legacy, ID: "SR8", PanelSize: 0 },
  };
  expect(inboxItems({ ...state, SpecReviews: reversed }).archive[0].review.ID).toBe("SR8");
  expect(inboxItems({ ...snapshot, MaxSpecReviewRounds: 1 })).toMatchObject({ count: 2, archiveCount: 2 });
  expect(inboxItems({ ...snapshot, MaxSpecReviewRounds: 6 })).toMatchObject({ count: 1, archiveCount: 1 });
});

test("partial panel projections cannot silently bury a current owner action", () => {
  for (const metadata of [
    { PanelSize: 1 },
    { PanelDegraded: true },
    { Members: [{ RunID: "run-a" }] },
    { OpenFindings: 0 },
  ]) {
    const snapshot = { ...state, SpecReviews: { SR5: { ...review, ...metadata } } };
    expect(inboxItems(snapshot)).toMatchObject({ count: 2, archiveCount: 0 });
  }
});

test("neither fold nor refresh resurrects answered, passed, older or superseded actions", () => {
  expect(inboxItems(decided)).toMatchObject({ count: 0, archiveCount: 0, archive: [], reviews: [] });
  for (const kind of ["decision_revoked", "decision_consumed"]) {
    const ID = `${kind}:D1`;
    const items = inboxItems({ ...decided, Signals: { [ID]: { ID, Kind: kind, At: 99 } } });
    expect(items).toMatchObject({ count: 0, archiveCount: 1 });
    expect(items.archive[0]).toMatchObject({ needsRoundCapReset: true, pendingDecisions: [] });
  }
  expect(inboxItems({ ...decided, Decisions: { D1: reset, D2: { ...choice, ExpiresAt: state.At } } }))
    .toMatchObject({ count: 0, archiveCount: 1, archive: [{ pendingDecisions: [finding] }] });
  const successor: SpecReview = { ...panel, SpecPath: review.SpecPath, At: 80 };
  for (const next of [successor, { ...successor, CaseID: review.CaseID, Round: 6 }]) {
    const snapshot = { ...state, MaxSpecReviewRounds: 6, SpecReviews: { SR5: review, SR8: next } };
    if (next.Round === 1) snapshot.MaxSpecReviewRounds = 5;
    expect(inboxItems(snapshot).archive).toEqual([]);
    expect(inboxItems(snapshot).reviews.map((r) => r.review.ID)).toEqual([next.ID]);
    const passed = { ...next, Status: "pass" as const, Findings: [], OpenFindings: 0 };
    expect(inboxItems({ ...snapshot, SpecReviews: { SR5: review, SR8: passed } }))
      .toMatchObject({ count: 0, archiveCount: 0 });
  }
});

test("folded archive keeps an accessible answer and history path, not another current decision", () => {
  const earlier: SpecReview = { ...review, ID: "SR4", Round: 4, Summary: "Прошлый раунд", At: 25 };
  const current: SpecReview = {
    ...review,
    Summary: "Исходная сводка\nс переносом",
    Findings: [{ ...finding, FoundBy: ["reviewer-a"], RunIDs: ["run-a", "run-b"] }],
  };
  const snapshot: State = {
    ...decided,
    SpecReviews: { SR4: earlier, SR5: current },
    Signals: { "decision_revoked:D2": { ID: "decision_revoked:D2", Kind: "decision_revoked", At: 91 } },
  };
  const items = inboxItems(snapshot);
  const submit = vi.fn();
  const html = render(<ActionInbox state={snapshot} items={items} submit={submit} />);
  expect(items).toMatchObject({ count: 0, archiveCount: 1 });
  const archiveID = html.match(/aria-controls="([^"]+)" aria-expanded="false"/)?.[1];
  expect(archiveID).toBeTruthy();
  expect(html).toContain(`<div hidden="" id="${archiveID}">`);
  for (const text of [
    "Архив прошлых (1)", "Суть", "Контекст и файлы", "Что сделает кнопка", "Материалы и история",
    "Прошлый раунд", current.Summary, "Section 3 &lt;choice&gt;", "reviewer-a", "run-a", "run-b",
    "Отозвано", "option B", "Одобрить", "Выбрать вариант", "не разрешение на выпуск", "можно отозвать",
  ]) expect(html).toContain(text);
  expect(html.indexOf("Что сделает кнопка")).toBeLessThan(html.indexOf("Одобрить"));
  expect(html).not.toMatch(/Всё разобрано|Отклонить|Снять лимит раундов|<choice>|autofocus/);
  for (const readOnly of [
    render(<ActionInbox state={snapshot} items={items} />),
    render(<ActionInbox state={{ ...snapshot, Writable: false }} items={items} submit={submit} />),
  ]) {
    expect(readOnly).toContain("Архив прошлых (1)");
    expect(readOnly).toContain("Материалы и история");
    expect(readOnly).not.toMatch(/Одобрить|Выбрать вариант|Отозвать|Комментарий/);
  }
  expect(submit).not.toHaveBeenCalled();
});

test("each current action has separate consequences; the API cap hides rejection even on a degraded panel", () => {
  const capped = { ...state, MaxSpecReviewRounds: 1, SpecReviews: { SR8: panel } };
  const html = render(<ActionInbox state={capped} items={inboxItems(capped)} submit={vi.fn()} />);
  expect(html).not.toMatch(/Архив прошлых|Отклонить/);
  for (const heading of ["Суть", "Контекст и файлы", "Что сделает кнопка"]) {
    expect(html.split(`<h3>${heading}</h3>`)).toHaveLength(3);
  }
  for (const text of ["Неполная панель", "1/1", "новый цикл ревью", "Снять лимит раундов", "Выбрать вариант"])
    expect(html).toContain(text);
  const below = actions({ ...capped, MaxSpecReviewRounds: 2 });
  expect(below).toContain("Отклонить");
  expect(below).not.toContain("Снять лимит раундов");
});

test("owner actions render without a key; read-only snapshots cannot submit", () => {
  const html = actions(state);
  for (const text of [
    review.Project,
    review.CaseID,
    "SR5",
    "Раунд",
    "5/5",
    "Снять лимит раундов",
    "ROUND_CAP",
    "F1",
    "Requirements conflict",
    "Section 3 &lt;choice&gt;",
    "Комментарий",
    "Одобрить",
    "Выбрать вариант",
  ])
    expect(html).toContain(text);
  // At round cap, Отклонить is omitted so owners cannot deadlock round-cap reset.
  expect(html).not.toContain("Отклонить");
  // The choice is an expander; the text field and validation appear on demand.
  expect(html).toContain('aria-expanded="false">Выбрать вариант');
  expect(html).not.toContain('name="option"');
  // Below round cap, Отклонить IS rendered.
  expect(actions({ ...state, SpecReviews: { SR2: { ...review, ID: "SR2", Round: 2 } } })).toContain("Отклонить");
  expect(actions({ ...state, Writable: false })).not.toContain("<button");
  expect(actions(decided)).toBe("");
});

test.each([
  [
    "ROUND_CAP",
    "approved",
    "   ",
    "Owner approved round-cap reset via Observatory",
  ],
  ["F1", "approved", "  ok  ", "ok"],
  ["F1", "selected_option", "", "Owner decision via Observatory"],
  ["F1", "rejected", "no", "no"],
] as const)(
  "one-click %s %s posts only the strict live decision fields",
  async (Ref, Outcome, comment, Reason) => {
    const send = vi.fn().mockResolvedValue({ ok: true });
    vi.stubGlobal("fetch", send);
    const payload = specDecisionPayload(
      review,
      Ref,
      Outcome,
      comment,
      " option B ",
    );
    await postOwnerAction("decide", payload, false, {});
    expect(send).toHaveBeenCalledExactlyOnceWith("/api/decide?mode=live", {
      method: "POST",
      credentials: "same-origin",
      redirect: "error",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        Project: "demo",
        Kind: "spec_finding",
        CaseID: "case-a",
        Ref,
        Outcome,
        Reason,
        ...(Outcome === "selected_option" ? { ChoiceText: "option B" } : {}),
      }),
    });
  },
);

test("blank choices and rejected writes are not successes", async () => {
  expect(() =>
    specDecisionPayload(review, "F1", "selected_option", "ok", " "),
  ).toThrow();
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ ok: false, status: 403 }));
  await expect(
    postOwnerAction(
      "decide",
      specDecisionPayload(review, "F1", "approved", "", ""),
      false,
      {},
    ),
  ).rejects.toThrow("HTTP 403");
});
