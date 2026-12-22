import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup as render } from "react-dom/server";
import { expect, test, vi } from "vitest";
import type { Measure, ScorecardReport, Telemetry } from "../api";
import type { Run, State, Task } from "../model";
import { latency, Quotas, UsageTrend } from "./Charts";
import { pipeline } from "../pipeline";
import { BookScorecard, Ledger, proofRows, Scorecard } from "./BookScorecard";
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

const DAY = 86_400_000;
const start = Date.UTC(2026, 9, 1);
const end = start + 7 * DAY + 3_600_000;
const missing: Telemetry = {
  total_runs: 1,
  known_token_runs: 0,
  known_cache_runs: 0,
  known_cost_runs: 0,
  known_charge_runs: 0,
  tokens_in: null,
  tokens_out: null,
  cached_tokens: null,
  cost_micro: null,
  charge_micro: null,
};
const zero = {
  ...missing,
  known_token_runs: 1,
  known_cache_runs: 1,
  known_cost_runs: 1,
  tokens_in: 0,
  tokens_out: 0,
  cached_tokens: 0,
  cost_micro: 0,
};
const track = {
  ...zero,
  tokens_in: 1250,
  tokens_out: 10,
  cached_tokens: 250,
  cost_micro: 2_500_000,
  known_charge_runs: 1,
  charge_micro: 0,
};
const partial = {
  ...missing,
  total_runs: 2,
  known_token_runs: 1,
  tokens_in: 42,
  tokens_out: 11,
  known_cost_runs: 1,
  cost_micro: 1,
  known_charge_runs: 1,
  charge_micro: 7,
};
const last = {
  ...missing,
  known_token_runs: 1,
  tokens_in: 7,
  tokens_out: 0,
  known_cache_runs: 1,
  cached_tokens: 1,
  known_charge_runs: 1,
  charge_micro: 0,
};
const code = {
  total_runs: 5,
  known_token_runs: 3,
  known_cache_runs: 2,
  known_cost_runs: 2,
  known_charge_runs: 2,
  tokens_in: 49,
  tokens_out: 11,
  cached_tokens: 1,
  cost_micro: 1,
  charge_micro: 7,
};
const combined = {
  total_runs: 6,
  known_token_runs: 4,
  known_cache_runs: 3,
  known_cost_runs: 3,
  known_charge_runs: 3,
  tokens_in: 1299,
  tokens_out: 21,
  cached_tokens: 251,
  cost_micro: 2_500_001,
  charge_micro: 7,
};
const summary = {
  ...code,
  accepted_in_book: 2,
  intermediate_workers_done: 0,
  published: 1,
  attributed_terminal: 4,
  unattributed: 3,
  done_first_pass: 2,
  reworked: 1,
  failed_without_rework: 0,
  stopped: 2,
  first_pass_rate: 0.5,
  rework_rate: 0.25,
  failed_without_rework_rate: 0,
  stopped_rate: 0.5,
};
const review = {
  ...missing,
  ok_runs: 1,
  approve_count: 1,
  request_changes_count: 0,
  deadlock_count: 0,
  error_runs: 0,
  approve_rate: 1,
  request_changes_rate: 0,
  deadlock_rate: 0,
  error_rate: 0,
};
const model = { provider: "p", family: "family-a", model: "model-a" };
const group = { ...model, project: "a", unresolved_runs: 0 };
const report = {
  window: "7d",
  project: "a",
  from_ms: end - 7 * DAY,
  at_ms: end,
  summary,
  summary_24h: { ...summary, ...last },
  summary_7d: summary,
  models: [
    {
      ...model,
      worker: { ...summary, ...partial },
      critic: { ...review, ...zero },
      spec_critic: review,
      arbiter: { ...review, ...last },
    },
  ],
  finops: {
    code: { ...code, unresolved_runs: 0, groups: [{ ...group, ...code }] },
    track: {
      ...track,
      unresolved_runs: 1,
      groups: [{ ...group, ...track, kind: "research", unresolved_runs: 1 }],
    },
    combined: {
      ...combined,
      unresolved_runs: 1,
      groups: [{ ...group, ...combined, unresolved_runs: 1 }],
    },
    // First bucket begins BEFORE from_ms. Day 2 has an unmetered run, day 3 has no runs.
    series: [
      { ...zero, at_ms: start },
      { ...track, at_ms: start + DAY },
      { ...missing, at_ms: start + 2 * DAY },
      { ...partial, at_ms: start + 4 * DAY },
      { ...last, at_ms: start + 6 * DAY },
    ],
  },
  as_of_ms: end,
  telemetry_as_of_ms: end,
  revision: 11,
  lost: 3,
  stale: true,
  quota_series: [
    { seat: "alpha", at_ms: end - 120_000, status: "observed", remaining: 86 },
    { seat: "alpha", at_ms: end - 90_000, status: "QUOTA_UNAVAILABLE", remaining: null },
    { seat: "beta", at_ms: end - 60_000, status: "unverified", remaining: 92 },
    { seat: "alpha", at_ms: end - 30_000, status: "observed", remaining: 0 },
    { seat: "alpha", at_ms: end, status: "observed", remaining: 75 },
  ],
} satisfies ScorecardReport;

function renderedPoints(html: string, tag: "circle" | "tr") {
  const pattern = new RegExp(`<${tag} [^>]*data-at-ms="(\\d+)" data-value="(\\d+)"`, "g");
  return [...html.matchAll(pattern)].map(([, at, value]) => [Number(at), Number(value)]);
}

test.each<Measure>(["tokens_in", "tokens_out", "cached_tokens", "cost_micro", "charge_micro"])(
  "scoped %s: SVG coordinates, table, coverage and server totals reconcile without filling gaps",
  (field) => {
    const { series, combined } = report.finops;
    const html = render(<UsageTrend series={series} field={field} window={report.window} />);
    const expected = series.flatMap((p) => (p[field] == null ? [] : [[p.at_ms, p[field]]]));
    expect(renderedPoints(html, "circle")).toEqual(expected);
    expect(renderedPoints(html, "tr")).toEqual(expected);
    expect(expected.reduce((sum, [, value]) => sum + value, 0)).toBe(combined[field]);
    expect(html).toContain(`<tr data-at-ms="${start + 2 * DAY}" aria-current="false">`);
    expect(html).not.toContain(`data-at-ms="${start + 3 * DAY}"`);
    expect(html).toContain("Нет замера 0/1");
    expect(html).toContain('role="slider"');
    expect(html).toContain('aria-valuenow="5"');
    expect(html).toContain(`aria-current="true"`);
    expect(html).toContain("UTC");
    expect(html).not.toMatch(/NaN|Infinity|<style| style=/);
    if (field !== "cached_tokens") expect(html).toContain("Частично 1/2");
    if (field === "tokens_in") {
      expect(html).toContain('d="M2,120 L18,8'); // 0 and 1250, one day of a six-day span
      expect(html.match(/ L/g)).toHaveLength(1); // no connection across an omitted day
    }
    if (field === "cost_micro") {
      expect(html).toContain("0,000001 USD");
      expect(html).toContain("2,50 USD");
      expect(html).toContain("0,00 USD");
    }
    if (field === "charge_micro") {
      expect(html).toContain("0,000007 USD");
      expect(html).not.toContain("2,50 USD");
      expect(html).toContain(`<output data-at-ms="${start + 6 * DAY}" data-value="0">`);
    }
  },
);

test("the live component selects its exact project, window and historical cut, not a cached portfolio", () => {
  const client = new QueryClient();
  const connection = { mini: false, mode: "live", headers: {} } as const;
  client.setQueryData(["scorecard", "live", "a", "7d", end], report);
  client.setQueryData(["scorecard", "live", "", "7d", end], {
    ...report,
    project: undefined,
    finops: undefined,
  });
  vi.stubGlobal("location", { search: "?mode=live&window=7d" });
  vi.stubGlobal("navigator", { onLine: true });
  try {
    function view(project: string, at: number) {
      return render(
        <QueryClientProvider client={client}>
          <BookScorecard state={state} project={project} connection={connection} at={at} />
        </QueryClientProvider>,
      );
    }
    expect(view("a", end)).toContain("2,500001 USD");
    expect(view("", end)).not.toContain("2,500001 USD");
    expect(view("b", end)).toContain("Загружаем сводку");
    expect(view("a", 0)).toContain("Загружаем сводку");
    vi.stubGlobal("location", { search: "?mode=live&window=30d" });
    expect(view("a", end)).toContain("Загружаем сводку");
  } finally {
    client.clear();
    vi.unstubAllGlobals();
  }
});

test("calendar boundaries and absent buckets never create a false connection", () => {
  for (const [window, times] of [
    ["24h", [start, start + 3_600_000, start + 10_800_000]],
    ["30d", [start, start + DAY, start + 3 * DAY]],
    ["all", [Date.UTC(2026, 11), Date.UTC(2027, 0), Date.UTC(2027, 2)]],
  ] as const) {
    const series = times.map((at_ms) => ({ ...zero, at_ms }));
    const html = render(<UsageTrend series={series} field="cost_micro" window={window} />);
    expect(renderedPoints(html, "circle")).toEqual(times.map((t) => [t, 0]));
    expect(html.match(/ L/g)).toHaveLength(1);
    expect(html).not.toMatch(/NaN|Infinity/);
  }
});

test("code-only denominators, separate proofs/shipments, role and R&D breakdowns, four windows", () => {
  const html = render(<Scorecard report={report} window="7d" change={vi.fn()} error={false} />);
  expect(html).toContain("<code>a</code>");
  expect(html).toContain("2,500001 USD");
  expect(html).toContain("Частично 4/6");
  expect(html).toContain("Исход неизвестен: 1");
  expect(html).toContain("research");
  expect(html).toContain("family-a");
  expect(html).toContain('Принято в книге</dt><dd class="num">2');
  expect(html).toContain('Подтверждено выпусков</dt><dd class="num">1');
  expect(html).toContain("С первого раза</th><td>2</td><td>50.0%");
  expect(html).toContain("С доработкой</th><td>1</td><td>25.0%");
  expect(html).toContain("Остальные</th><td>1</td><td>25.0%");
  expect(html).toContain('Остановлено: <span class="num">2');
  expect(html.match(/data-role=/g)).toHaveLength(4);
  expect(html.match(/data-measure=/g)).toHaveLength(5);
  for (const w of ["24h", "7d", "30d", "all"]) expect(html).toContain(`>${w}</button>`);
  expect(html).not.toMatch(/NaN|<style| style=|<select/);
});

test("quota samples are global but never mix seats, gaps or replenishment with spend", () => {
  const html = render(<Quotas report={report} />);
  expect(html).toContain("Глобальные квоты");
  expect(html).toContain("устарели или неполны");
  expect(html).toContain("Потеряно: 3");
  expect(html).toContain("Не подтверждено");
  expect(html).toContain("Пополнение +75 п. п.");
  expect(html).not.toContain("-75");
  expect(renderedPoints(html, "circle")).toEqual([
    [end - 120_000, 86],
    [end - 30_000, 0],
    [end, 75],
  ]);
  expect(renderedPoints(html, "tr")).toEqual(renderedPoints(html, "circle"));
  expect(html).toContain("Недоступно");
  const unknown = render(
    <Quotas report={{ ...report, quota_series: null, telemetry_as_of_ms: null }} />,
  );
  expect(unknown).toContain("Нет замеров квоты");
  expect(unknown).not.toContain('role="slider"');
  const demo = render(
    <Quotas report={{ ...report, quota_series: undefined }} state={{ ...state, Demo: true }} />,
  );
  expect(demo).toContain("Демоснимок");
  expect(demo).toContain("9%");
  expect(demo).not.toContain('role="slider"');
});

test("a missing or unverified observation breaks replenishment comparisons", () => {
  const quota_series = [0, null, 80, 1, 99, 9].map((remaining, i) => ({
    seat: "alpha",
    at_ms: end - (6 - i) * 1000,
    remaining,
    status: i === 4 ? "unverified" : remaining === null ? "QUOTA_UNAVAILABLE" : "observed",
  }));
  const html = render(<Quotas report={{ ...report, quota_series }} />);
  expect(html).toContain("Ниже 10%");
  expect(html).not.toContain("Пополнение +");
  expect(html).not.toContain("Пополнений между замерами");
});

test("latency scopes closed code by End and panel project; invalid starts are gaps, zero is real", () => {
  const view = {
    ...state,
    At: end,
    Runs: {
      R1: { ...run, Start: report.from_ms, End: report.from_ms },
      R2: { ...state.Runs!.R2, Start: start, End: end },
      R4: { ...run, ID: "R4", Start: 0, End: end },
      R5: { ...run, ID: "R5", Start: start, End: end + 1 },
      R6: { ...run, ID: "R6", Start: start, End: report.from_ms - 1 },
    },
  };
  expect(latency(view, report)).toEqual([
    { at: start, value: 0, note: "Измерено 1/1" },
    { at: start + 7 * DAY, value: null, note: "Измерено 0/1" },
  ]);
  expect(latency(view, { ...report, project: "b" })).toEqual([
    { at: start + 7 * DAY, value: end - start, note: "Измерено 1/1" },
  ]);
});

test("ledger uses inclusive proof bounds and shows optional controls without asserting shipment", () => {
  const bounds = { from_ms: 15, at_ms: 15 };
  const html = render(<Ledger state={state} project="a" bounds={bounds} />);
  expect(html).toContain("P1");
  expect(html).not.toContain("P2");
  for (const absent of ["5A", "Арбитр 5A", "Арбитр 5B", "Merge", "Hygiene", "Push", "Smoke"]) {
    expect(html).toContain(`${absent}<span class="sr-only"> нет отметки`);
  }
  expect(html).toContain('5B<span class="sr-only"> отметка: critic');
  expect(html).toContain('title="aaaa">Simplify</span>');
  const different = { ...state, Proofs: { P1: { ...state.Proofs!.P1, Push: "other-sha" } } };
  expect(render(<Ledger state={different} project="a" />)).toContain("Push: другой SHA");
  expect(proofRows(state, "a", "", { from_ms: 16, at_ms: 21 })).toHaveLength(0);
});

test("absent series, legacy unknowns, zero denominator, loading and error never synthesize history", () => {
  const legacy = {
    ...report,
    finops: undefined,
    quota_series: undefined,
    models: [],
    summary: {
      ...summary,
      ...missing,
      attributed_terminal: 0,
      done_first_pass: 0,
      reworked: 0,
      stopped: 0,
      first_pass_rate: null,
      rework_rate: null,
    },
  };
  const html = render(<Scorecard report={legacy} window="7d" change={vi.fn()} error={false} />);
  expect(html).toContain("История расхода недоступна");
  expect(html).toContain("Нет замера");
  expect(html).toContain("Остальные</th><td>0</td><td>—");
  expect(html).not.toMatch(/0,00 USD|NaN|Infinity|role="slider"/);
  expect(render(<Scorecard window="7d" change={vi.fn()} error />)).toContain('role="alert"');
  expect(render(<Scorecard window="7d" change={vi.fn()} error={false} />)).toContain(
    'role="status"',
  );
});
