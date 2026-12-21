import { renderToStaticMarkup as render } from "react-dom/server";
import { expect, test, vi } from "vitest";
import { ActionInbox, activeDecisions, decisionGroups, inboxItems, needsConfirmation } from "./ActionInbox";
import { RequestSheet, type InboxTask } from "./RequestSheet";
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

test("compact question headings outrank the later widgets.css rules", async () => {
  // Vitest stubs CSS imports in Node.
  const { readFileSync } = await vi.importActual<{
    readFileSync(path: URL, encoding: "utf8"): string;
  }>("node:fs");
  const inboxCss = readFileSync(new URL("../inbox.css", import.meta.url), "utf8");
  const mobile = inboxCss.split("@media (max-width: 767px)")[1]?.split("\n}")[0];
  // (0,3,1) must strictly beat .inbox .question h2 (0,2,1), not tie it.
  expect(mobile).toMatch(/^\s*\.inbox \.inbox-actions \.inbox-action h2\s*\{[^}]*font-size:\s*1rem;/m);
  expect(inboxCss).toMatch(/^\.inbox \.inbox-action h2\s*\{[^}]*max-width:\s*none;/m);
});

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

function inbox(snapshot: State, submit = vi.fn()) {
  const html = render(<ActionInbox state={snapshot} items={inboxItems(snapshot)} submit={submit} />);
  expect(submit).not.toHaveBeenCalled();
  expect(html).not.toMatch(/<style| style=|autofocus/i);
  return html;
}

const ticket: InboxTask = {
  ID: "T4",
  Request: "R2",
  Project: "atlas",
  Title: "Проверить маршрут",
  SHA: question.SHA,
  Status: "waiting_owner",
  Created: 25,
  Role: "worker",
  Release: "unverified",
  Feedback: "",
  Verified: "",
  Priority: 2,
  Rework: 0,
  Deps: null,
  AllowedPaths: ["maps/route.ts"],
  SpecPath: "docs/maps.md",
  DoD: "Есть обход закрытого участка",
};

test("stop questions precede ordinary questions and show effect, task files and the exact original", () => {
  const stop = { ...question, ID: "Q3", Kind: "red_stop", At: 49, Text: "Длинное ".repeat(60) + "<конец>" };
  const snapshot = {
    ...state,
    Tasks: { T4: ticket },
    Questions: { ...state.Questions, Q3: stop, Q4: { ...question, ID: "Q4", Reversible: false } },
  };
  expect(inboxItems(snapshot)).toMatchObject({ count: 3, archiveCount: 0 });
  expect(inboxItems(snapshot).questions.map((q) => q.ID)).toEqual(["Q3", "Q1", "Q4"]);
  const html = inbox(snapshot);
  for (const heading of ["Суть", "Контекст и файлы", "Что сделает кнопка"]) {
    expect(html.split(`<h3>${heading}</h3>`)).toHaveLength(4);
  }
  expect(html).toContain("После подтверждения");
  expect(html).toContain("Сразу запишет ответ");
  expect(html).toContain("Выбор необратим");
  expect(html).toContain("Выбор обратим");
  expect(html).toContain("maps/route.ts");
  expect(html).toContain(ticket.SpecPath);
  expect(html).toContain(ticket.SHA);
  expect(html).toMatch(/<details[^>]*>[^]*&lt;конец&gt;[^]*<\/details>/);
  expect(html).not.toMatch(/<конец>|Подтвердить|Архив прошлых/);
});

test("matching reasons collapse across a page but never across calendar days or distinct reasons", () => {
  const noon = new Date(2026, 0, 2, 12).getTime();
  const base = { Actor: "owner", Reason: "Общая причина", At: noon, Project: "atlas" };
  const repeated = Array.from({ length: 6 }, (_, i) => ({ ...base, ID: `D${i}`, At: noon + i }));
  const decisions = [
    ...repeated,
    { ...base, ID: "D6", At: noon - 86400000 },
    { ...base, ID: "D7", At: noon - 10, Reason: "Общая причина!" },
    { ...base, ID: "D8", ExpiresAt: noon + 10 },
    { ...base, ID: "D9", At: noon + 11 },
    { ...base, ID: "D10", Actor: "default" },
  ];
  const snapshot: State = {
    ...state,
    Questions: {},
    At: noon + 10,
    Decisions: Object.fromEntries(decisions.map((d) => [d.ID, d])),
    Signals: { "decision_consumed:D2": { ID: "decision_consumed:D2", Kind: "decision_consumed", At: noon + 5 } },
  };
  const groups = decisionGroups(snapshot);
  expect(groups.map((g) => g.decisions.map((d) => d.ID))).toEqual([
    ["D5", "D4", "D3", "D1", "D0"], ["D7"], ["D6"],
  ]);
  const html = inbox(snapshot);
  expect(html.match(/>Общая причина</g)).toHaveLength(2);
  expect(html).toContain("Решения (5)");
  expect(html).not.toMatch(/Страницы решений|Подтвердить|Отозвать D(2|8|9|10)/);
  for (const d of activeDecisions(snapshot)) expect(html).toContain(`aria-label="Отозвать ${d.ID}"`);
  expect(inbox({ ...snapshot, Writable: false })).not.toContain("Отозвать");
});

const request = {
  ID: "R2", Project: "atlas", Title: "Построить маршрут", Created: 20, Status: "active", SHA: "",
  Outcome: "Длинный результат\n".repeat(80) + "Последняя строка",
  Raw: "SCRUBBED_REQUEST_SENTINEL",
};

test("request rows are ID-named dialog buttons, newest first and paged independently of history", () => {
  const requests = Array.from({ length: 6 }, (_, i) => ({ ...request, ID: `R${i}`, Created: i }));
  const html = inbox({ ...state, Requests: Object.fromEntries(requests.map((r) => [r.ID, r])) });
  expect(html.match(/aria-haspopup="dialog"/g)).toHaveLength(5);
  expect(html.match(/request-outcome line-clamp-2/g)).toHaveLength(5);
  expect(html.indexOf("Заявка R5:")).toBeLessThan(html.indexOf("Заявка R4:"));
  expect(html).toContain('aria-label="Заявка R2: Построить маршрут"');
  expect(html).toContain("Страницы заявок");
  expect(html.indexOf("Последние заявки")).toBeLessThan(html.indexOf("Недавние решения"));
  expect(html).not.toMatch(/Заявка R0:|<dialog|SCRUBBED_REQUEST_SENTINEL/);
});

function sheet(snapshot: State) {
  return render(<RequestSheet state={snapshot} request={request} close={vi.fn()} />);
}

test("the sheet follows request → tickets → all proof receipts, not other tasks or a release guess", () => {
  const word = { ...request, Request: request.ID, At: request.Created };
  const reply = { ...word, ID: "W1", Decision: "D1", Text: "ANSWER_SENTINEL" };
  const html = sheet({
    ...state,
    Writable: false,
    Words: {
      W1: reply,
      W2: { ...word, ID: "W2", Task: ticket.ID, Text: "TASK_NOTE_SENTINEL" },
      W3: { ...word, ID: "W3", At: 30, Text: "PRIORITY_NOTE_SENTINEL" },
      W4: { ...word, ID: "W4", Request: "R1", Text: "OTHER_SENTINEL" },
      W5: { ...word, ID: "W5", Text: "Исходный текст\n<заявки>" },
    },
    Tasks: {
      T4: ticket,
      T5: { ...ticket, ID: "T5", Request: "R1", Title: "OTHER_TICKET_SENTINEL" },
      T6: { ...ticket, ID: "T6", Status: "stopped" },
    },
    Proofs: {
      P1: { ID: "P1", Task: "T4", SHA: "first-sha", L1: "check-id", L2Spec: "spec-id", L2: "critic-id" },
      P2: { ID: "P2", Task: "T4", SHA: "next-sha", Failed: "Ошибка проверки" },
      P3: { ID: "P3", Task: "T5", SHA: "OTHER_PROOF_SENTINEL" },
    },
  });
  const labelledBy = html.match(/<dialog[^>]*aria-labelledby="([^"]+)"/)?.[1];
  expect(labelledBy).toBeTruthy();
  expect(html).toContain(`<h2 id="${labelledBy}">Заявка R2</h2>`);
  for (const text of [
    'aria-label="Закрыть"', "Заявка R2", request.Outcome,
    "Оригинал заявки", "Исходный текст\n&lt;заявки&gt;", "Критерии приёмки", ticket.DoD,
    "T4", "T6", "Остановлено", "P1", "P2", "first-sha", "next-sha", "check-id", "spec-id", "critic-id",
    "Ошибка проверки", "Нет данных о квитанциях", "не подтверждает выкладку",
  ]) expect(html).toContain(text);
  expect(html).not.toMatch(/SENTINEL|<заявки>|Подтвердить|Выпуск подтверждён|autofocus| style=/i);
});

test("when Words, DoD or Proofs are absent the sheet does not infer them or fall back to Raw", () => {
  const tasks = { T4: { ...ticket, DoD: undefined } };
  const html = sheet({ ...state, Tasks: tasks });
  expect(html).toContain("нет оригинала заявки");
  expect(html).toContain("Критерии приёмки: не указаны");
  expect(html).toContain("Нет данных о квитанциях");
  expect(html).not.toContain(request.Raw);
  expect(sheet(state)).toContain("нет тикетов");
  const word = { ...request, Request: request.ID, At: request.Created, Text: "AMBIGUOUS_SENTINEL" };
  const ambiguous = sheet({ ...state, Words: { W1: { ...word, ID: "W1" }, W2: { ...word, ID: "W2" } } });
  expect(ambiguous).toContain("нет оригинала заявки");
  expect(ambiguous).not.toContain("SENTINEL");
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
