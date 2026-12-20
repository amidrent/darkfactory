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
