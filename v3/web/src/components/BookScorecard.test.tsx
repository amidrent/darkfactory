import { renderToStaticMarkup as render } from "react-dom/server";
import { expect, test, vi } from "vitest";
import type { Run, ScorecardReport, State, Task } from "../model";
import { pipeline } from "../pipeline";
import { Ledger, proofRows, Scorecard } from "./BookScorecard";
import { LivePipeline } from "./LivePipeline";

const task: Task = {
  ID: "T7",
  Project: "a",
  Title: "Проверка",
  Branch: "feature",
  SHA: "abc123",
  Deps: null,
  Role: "worker",
  Status: "running",
  Priority: 1,
  Rework: 0,
  Release: "",
  Verified: "",
  Feedback: "",
  Created: 1,
};
const run: Run = {
  ID: "R1",
  Task: task.ID,
  Role: "simplify_finder",
  Machine: "host",
  Model: "model-a",
  Family: "family-a",
  Status: "running",
  Start: 3,
  End: 0,
  Attempt: 1,
  Rework: false,
  Limit: false,
  Error: "",
  Verdict: "",
  SHA: task.SHA,
};
const state: State = {
  At: 1000,
  Slots: 3,
  Free: 8000,
  Quota: { alpha: 9, beta: 10 },
  Hosts: {},
  Diagnostics: {},
  Writable: true,
  Demo: false,
  Projects: { a: { ID: "a", Name: "Первый", Rank: 1 }, b: { ID: "b", Name: "Второй", Rank: 2 } },
  Tasks: { T7: task, T8: { ...task, ID: "T8", Project: "b" } },
  Runs: {
    R1: run,
    R2: { ...run, ID: "R2", Task: "", Role: "spec_review", Model: "model-b", End: 8 },
    R3: { ...run, ID: "R3", Task: "", Role: "spec_review", Family: "family-c", End: 7 },
  },
  Queue: [{ ID: "T7", Priority: 1, Rank: 1, Blocked: "", Boost: "", Needs: null, Recovery: false }],
  SpecReviews: {
    SR1: {
      ID: "SR1",
      Project: "b",
      CaseID: "case",
      PreviousID: "",
      SpecPath: "spec.md",
      Round: 1,
      PanelSize: 2,
      Members: [{ RunID: "R2" }, { RunID: "R3" }],
      OpenFindings: 0,
      Status: "pass",
      At: 9,
    },
  },
  Proofs: {
    P1: {
      ID: "P1",
      Task: "T7",
      SHA: task.SHA,
      At: 15,
      Worker: "R1",
      L1: "check",
      L2: "critic",
      SimplifiedFrom: "aaaa",
    },
    P2: { ID: "P2", Task: "T8", SHA: "fed987", At: 21, L2Skipped: true },
  },
};

test("pipeline resolves panel members and merges candidates and active tasks without duplication", () => {
  const data = pipeline(state, "b");
  expect(data.recent.map((r) => r.ID)).toEqual(["R2", "R3"]);
  expect(data.projects[1]).toMatchObject({ tasks: 1, proofs: 1, last: 21 });
  expect(data.occupied).toBe(1); // free memory is not the number of slots
  expect(pipeline(state, "").queue).toEqual(["T7", "T8"]);
  expect(data.queue).toEqual(["T8"]);
  const html = render(<LivePipeline state={state} project="" select={vi.fn()} />);
  expect(html).toContain("Панель: 2/2");
  expect(html).toContain("Поиск упрощений");
  expect(html.match(/<progress /g)).toHaveLength(3);
  expect(html.match(/meter low/g)).toHaveLength(1);
  expect(html).not.toMatch(/<style| style=/);
});

test("ledger searches model, SHA and ID within the selected project and never invents a passing gate", () => {
  for (const term of ["MODEL-A", "AbC12", "p1", " T7 ", "aaaa"]) {
    expect(proofRows(state, "a", term).map((row) => row.proof.ID)).toEqual(["P1"]);
    expect(proofRows(state, "b", term)).toHaveLength(0);
  }
  const html = render(<Ledger state={state} project="" />);
  expect(html).toContain("Simplify");
  expect(html).toContain("L2 пропущен");
  expect(html).toContain("нет отметки");
  expect(html.indexOf("P2")).toBeLessThan(html.indexOf("P1"));
});

test("scorecard preserves real rates, empty telemetry, four roles and four time windows", () => {
  const report = {
    summary: {
      accepted_in_book: 3,
      first_pass_rate: 0.5,
      rework_rate: null,
      total_runs: 5,
      known_cost_runs: 0,
      cost_micro: null,
      known_token_runs: 0,
      tokens_in: null,
      tokens_out: null,
    },
    models: [
      {
        provider: "p",
        model: "m",
        family: "f",
        worker: { total_runs: 2 },
        critic: { total_runs: 1 },
        spec_critic: { total_runs: 1 },
        arbiter: { total_runs: 1 },
      },
    ],
  } as ScorecardReport;
  const html = render(<Scorecard report={report} window="24h" change={vi.fn()} error={false} scoped />);
  expect(html).toContain("50.0%");
  expect(html).toContain("—");
  expect(html).toContain("unmetered subscription");
  expect(html).not.toContain("$0.00");
  expect(html.match(/data-role=/g)).toHaveLength(4);
  expect(html.match(/aria-pressed=/g)).toHaveLength(4);
  expect(html).toContain("по всем проектам");
  expect(render(<Scorecard window="7d" change={vi.fn()} error scoped={false} />)).toContain(
    'role="alert"',
  );
});
