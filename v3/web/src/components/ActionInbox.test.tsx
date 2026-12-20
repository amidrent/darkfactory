import { renderToStaticMarkup as render } from "react-dom/server";
import { expect, test, vi } from "vitest";
import { ActionInbox, activeDecisions, inboxItems, needsConfirmation } from "./ActionInbox";
import { NewTaskSheet } from "./NewTaskSheet";
import { AuthCard } from "./AuthCard";
import type { Row, State } from "../model";

const question: Row = {
  ID: "Q1",
  Task: "T4",
  Project: "atlas",
  Status: "open",
  SHA: "1234",
  Text: "Продолжать?",
  Options: [{ Text: "Принять", Recommended: true }],
  Reversible: true,
};
const state: State = {
  At: 50,
  Queue: null,
  Quota: null,
  Diagnostics: {},
  Hosts: {},
  Slots: 1,
  Free: 128,
  Writable: true,
  Demo: false,
  Questions: { Q1: question, Q2: { ...question, ID: "Q2", Status: "answered" } },
  Decisions: { D1: { ID: "D1", Actor: "owner", Reason: "Выбор", At: 20 } },
};

test("only a reversible non-stop question is a single tap", () => {
  expect(needsConfirmation(question)).toBe(false);
  expect(needsConfirmation({ ...question, Kind: "red_stop" })).toBe(true);
  expect(needsConfirmation({ ...question, Reversible: false })).toBe(true);
  expect(needsConfirmation({ ...question, Reversible: undefined })).toBe(true);
  expect(inboxItems(state)).toMatchObject({ count: 1, questions: [question] });
});

test("only current owner decisions can be revoked", () => {
  const d = state.Decisions!.D1;
  expect(activeDecisions(state)).toEqual([d]);
  for (const override of [{ ExpiresAt: 50 }, { Actor: "recovery" }, { At: 51 }]) {
    expect(activeDecisions({ ...state, Decisions: { D1: { ...d, ...override } } })).toEqual([]);
  }
  for (const kind of ["decision_consumed", "decision_revoked"]) {
    const ID = kind + ":D1";
    expect(activeDecisions({ ...state, Signals: { [ID]: { ID, Kind: kind, At: 21 } } })).toEqual([]);
  }
});

test("no answer or revoke controls in replay or disconnected state", () => {
  const items = inboxItems(state);
  const live = render(<ActionInbox state={state} items={items} submit={vi.fn()} />);
  expect(live).toContain("Принять");
  expect(live).toContain("Отозвать");
  for (const html of [
    render(<ActionInbox state={{ ...state, Writable: false }} items={items} submit={vi.fn()} />),
    render(<ActionInbox state={state} items={items} />),
  ]) {
    expect(html).toContain(question.Text);
    expect(html).not.toMatch(/Принять|Отозвать/);
  }
});

test("intake respects profile defaults, exposes three options and explains Simplify conditionally", () => {
  for (const profile of ["feature", "hardened", "quick"]) {
    const snapshot = {
      ...state,
      Projects: { atlas: { ID: "atlas", Name: "Атлас", Rank: 1, DefaultProfile: profile } },
    };
    const html = render(<NewTaskSheet state={snapshot} submit={vi.fn()} close={vi.fn()} />);
    expect(html).toContain(`value="${profile}" selected=""`);
    expect(html.match(/<option /g)).toHaveLength(4);
    expect(html.includes("Simplify")).toBe(profile !== "quick");
  }
});

test("Mini App never renders a key prompt", () => {
  expect(render(<AuthCard mini invalid login={vi.fn()} />)).not.toContain("DF_OWNER_KEY");
  expect(render(<AuthCard mini={false} invalid login={vi.fn()} />)).toContain('type="password"');
});
