import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, test } from "vitest";
import { LivePipeline } from "./components/LivePipeline";
import { checkForRun, neighbor, pipeline, pipelineStages, runStatus, trackUsage } from "./pipeline";
import type { OwnerTrackRun, Run, State, Task } from "./model";

const project = "darkfactory";
const portfolio = [
  project,
  "agent-catalog",
  "bsu-cabinet-skill",
  "lh-interview-coach",
  "autoresearcher",
  "music-restoration",
  "personal-intel",
  "hilbert-agent",
  "armwrestling-world-model",
  "optimization",
];
const sha = "a".repeat(40);
const byID = <T extends { ID: string }>(items: T[]) =>
  Object.fromEntries(items.map((r) => [r.ID, r]));
function snapshot(extra: Partial<State> = {}): State {
  return {
    At: 100_000,
    Demo: false,
    Writable: false,
    Diagnostics: {},
    Hosts: {},
    Slots: 3,
    Free: 9999,
    Queue: null,
    Quota: null,
    Projects: byID(portfolio.map((ID, Rank) => ({ ID, Name: ID, Rank }))),
    ...extra,
  };
}
function task(ID: string, Deps: string[] = [], extra: Partial<Task> = {}): Task {
  return {
    ID,
    Deps,
    Title: `Задача ${ID}`,
    Project: project,
    Request: "R1",
    Created: 1,
    Status: "queued",
    Rework: 0,
    Priority: 1,
    Role: "worker",
    Feedback: "",
    Release: "",
    Verified: "",
    SHA: sha,
    ...extra,
  };
}
function run(ID: string, Role: string, extra: Partial<Run> = {}): Run {
  return {
    ID,
    Role,
    Task: "A",
    Machine: "",
    Family: Role,
    Model: "model",
    Start: 100,
    End: 200,
    Status: "ok",
    Verdict: "DONE",
    SHA: sha,
    Attempt: 1,
    AttemptID: "current",
    Rework: false,
    Limit: false,
    Error: "",
    ...extra,
  };
}
function track(ID: string, extra: Partial<OwnerTrackRun> = {}): OwnerTrackRun {
  return {
    ID,
    Project: project,
    Kind: "research",
    Provider: "none",
    Family: "none",
    Model: "none",
    Start: 20,
    End: 45,
    DurationMS: 23,
    Exit: 0,
    Status: "ok",
    SummaryCode: "completed",
    TokensKnown: false,
    CacheKnown: false,
    CostKnown: false,
    ChargeKnown: false,
    TokensIn: null,
    TokensOut: null,
    CachedTokens: null,
    CostMicro: null,
    ChargeMicro: null,
    ...extra,
  };
}
function render(state: State, filter = "") {
  return renderToStaticMarkup(
    createElement(LivePipeline, { state, project: filter, select: () => {} }),
  );
}
function stages(state: State) {
  return pipelineStages(state, pipeline(state, project).graph.nodes.get("A")!);
}

describe("directed dependency graph", () => {
  test("a diamond keeps both prerequisite edges even after one leaves Queue.Needs", () => {
    const state = snapshot({
      Tasks: byID([
        task("D", ["B", "C", "C"]),
        task("C", ["A"]),
        task("B", ["A"], { Status: "done" }),
        task("A", [], { Status: "done" }),
      ]),
      Queue: [
        {
          ID: "D",
          Priority: 1,
          Rank: 0,
          Boost: "",
          Recovery: false,
          Needs: ["C"],
          Blocked: "deps",
        },
      ],
    });
    const original = structuredClone(state);
    const { graph, queue } = pipeline(state, "");
    expect(graph.levels.map((row) => row.map((n) => n.id).sort())).toEqual([
      ["A"],
      ["B", "C"],
      ["D"],
    ]);
    const d = graph.nodes.get("D")!;
    expect(d.prerequisites).toEqual(["B", "C"]);
    expect(d.blocked).toBe("Ожидает зависимости");
    expect(graph.nodes.get("A")!.dependents.sort()).toEqual(["B", "C"]);
    expect(graph.nodes.get("C")!.dependents).toEqual(["D"]);
    expect(queue).toEqual(["D", "C"]);
    expect(neighbor(graph, d, "ArrowLeft")).toBe("B");
    expect(neighbor(graph, graph.nodes.get("B")!, "ArrowRight")).toBe("D");
    expect(neighbor(graph, d, "ArrowUp")).toBe(graph.order[2].id);
    expect(neighbor(graph, d, "ArrowDown")).toBeUndefined();
    expect(neighbor(graph, d, "Home")).toBe("A");
    expect(neighbor(graph, d, "End")).toBe("D");
    expect(state).toEqual(original);
  });

  test("missing, out-of-project and cyclic branches stay visible without borrowing data", () => {
    const state = snapshot({
      Tasks: byID([
        task("A", ["absent", "foreign"], { Status: "running" }),
        task("foreign", [], { Project: portfolio[1], Title: "other-title" }),
        task("x", ["y"]),
        task("y", ["x"]),
        task("z", ["y"]),
        task("single"),
      ]),
    });
    const { graph } = pipeline(state, project);
    expect(graph.nodes.get("absent")).toMatchObject({ missing: "absent", dependents: ["A"] });
    expect(graph.nodes.get("foreign")).toMatchObject({ missing: "outside" });
    expect(graph.nodes.get("foreign")?.task).toBeUndefined();
    expect(graph.nodes.get("A")?.blocked).toContain("absent");
    expect(graph.nodes.get("A")?.conflicts).toContain("Есть незавершённые зависимости");
    for (const id of ["x", "y", "z"])
      expect(graph.nodes.get(id)?.conflicts.join()).toContain("Цикл");
    expect(graph.nodes.get("single")?.conflicts).toEqual([]);
    expect(new Set(graph.order.map((n) => n.id)).size).toBe(7);
    const html = render(state, project);
    expect(html).toContain("Вне проекта");
    expect(html).not.toContain("other-title");
  });

  test("deep reversed chain is iterative and fully navigable", () => {
    const size = 10_000;
    const chain = Array.from({ length: size }, (_, i) => task(`T${i}`, i ? [`T${i - 1}`] : []));
    const { graph } = pipeline(snapshot({ Tasks: byID(chain.reverse()) }), project);
    expect(graph.levels).toHaveLength(size);
    expect(graph.order[0].id).toBe("T0");
    expect(graph.order.at(-1)?.id).toBe(`T${size - 1}`);
    expect(neighbor(graph, graph.order[0], "ArrowDown")).toBe("T1");
  });

  test("an empty project remains selectable and never falls back to portfolio data", () => {
    const state = snapshot({ Tasks: { A: task("A") }, Runs: { r: run("r", "worker") } });
    const data = pipeline(state, portfolio[9]);
    expect(data.projects.map((p) => p.ID)).toEqual(portfolio);
    expect(data.graph.order).toEqual([]);
    expect(data.queue).toEqual([]);
    expect(data.recent).toEqual([]);
    expect(render(state, portfolio[9])).toContain("В этом срезе нет задач");
  });
});

describe("snapshot evidence", () => {
  test("an unfinished run cannot override a stopped task, stale clock or missing heartbeat", () => {
    const open = run("r", "worker", { Status: "running", End: 0, Verdict: "" });
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "running" }) },
      Runs: { r: open },
    });
    const stale: State["heartbeats"][] = [
      undefined,
      { daemon: state.At },
      { [project]: 1 },
      { [project]: state.At + 1 },
    ];
    for (const beat of stale) {
      expect(runStatus({ ...state, heartbeats: beat }, open)).toBe("unconfirmed");
    }
    state.heartbeats = { [project]: state.At - 1 };
    expect(runStatus(state, open)).toBe("running");
    expect(runStatus({ ...state, stale: true }, open)).toBe("unconfirmed");
    expect(pipeline(state, portfolio[1])).toMatchObject({
      occupied: 1,
      unconfirmed: 0,
      recent: [],
    });
    state.Tasks!.A.Status = "stopped";
    const data = pipeline(state, "");
    expect(data.occupied).toBe(0);
    expect(runStatus(state, open)).toBe("conflict");
    expect(data.graph.nodes.get("A")!.conflicts.join()).toContain("нет отметки");
    expect(render(state)).toContain("Конфликт статусов");
    expect(runStatus(state, { ...open, End: 1 })).toBe("conflict");
    expect(runStatus(state, run("r", "worker", { Exit: 1 }))).toBe("conflict");
  });

  test("six steps bind only the actual panel, proof and merge, not deployment", () => {
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "done", SpecReviewID: "SR1", Simplify: true }) },
      SpecReviews: {
        SR1: {
          ID: "SR1",
          CaseID: "case",
          PreviousID: "",
          Project: project,
          Round: 2,
          SpecPath: "spec.md",
          Status: "pass",
          OpenFindings: 0,
          At: 9,
        },
      },
      Proofs: { P1: { ID: "P1", Task: "A", SHA: sha, Merge: sha, At: 77 } },
    });
    const steps = stages(state);
    expect(steps.map((s) => s.key)).toEqual([
      "spec",
      "deps",
      "work",
      "review",
      "simplify",
      "proof",
    ]);
    expect(steps[0].facts).toContainEqual(["Панель", "—"]);
    expect(steps[3].summary).toBe("5A: — · 5B: —");
    expect(steps[4].summary).toBe("—");
    expect(steps[5].summary).toBe("P1 · Слито");
    expect(steps[5].facts).toContainEqual(["Выпуск", "—"]);
    Object.assign(state.SpecReviews!.SR1, { PanelSize: 1, PanelDegraded: true });
    expect(stages(state)[0].facts).toContainEqual(["Панель", "1 (неполная)"]);
    state.Proofs!.P1.SHA = "other";
    expect(stages(state)[5].summary).toBe("—");
    expect(pipeline(state, "").graph.nodes.get("A")!.conflicts.join()).toContain("SHA");
    const html = render(state);
    expect(html.match(/<summary>/g)).toHaveLength(6);
    expect(html).toContain("Граф зависимостей");
    expect(html).toContain("Инспектор задачи");
    expect(html).toContain('aria-pressed="true"');
    expect(html).toContain("Список");
    expect(html).not.toMatch(/<style| style=|<select|Выпуск подтверждён/);
  });

  test("parallel branches stay separate across attempts and only a targeted deadlock gets an arbiter", () => {
    const a = run("a", "spec_critic", { Verdict: "DEADLOCK" });
    const b = run("b", "critic", { Verdict: "REQUEST_CHANGES", Attempt: 3 });
    const arbiter = run("c", "arbiter", {
      Start: 201,
      End: 299,
      Verdict: "APPROVE",
      ArbiterTargetRunID: "a",
    });
    const state = snapshot({ Tasks: { A: task("A") }, Runs: byID([a, b, arbiter]) });
    const reviews = () => stages(state)[3];
    expect(reviews().summary).toBe("5A: Разногласие · арбитр: Одобрено · 5B: На доработку");
    expect(reviews().facts).toContainEqual(["Арбитр 5A", "c"]);
    for (const extra of [
      { ArbiterTargetRunID: "b" },
      { SHA: "other" },
      { Start: 110 },
      { ManifestSHA256: "other" },
      { Family: a.Family },
    ]) {
      state.Runs!.c = { ...arbiter, ...extra };
      expect(reviews().summary).not.toContain("Одобрено");
    }
    state.Runs!.c = arbiter;
    a.Verdict = "APPROVE";
    expect(reviews().summary).toBe("5A: Одобрено · 5B: На доработку");
    state.Runs!.new = run("new", "worker", { AttemptID: "next", Start: 300, End: 400 });
    expect(reviews().summary).toBe("5A: — · 5B: —");
    expect(reviews().runs).toHaveLength(3);
  });

  test("parallel open reviewers share a task slot; a prior attempt cannot supply a skipped review or a merge", () => {
    const open = { Status: "running", End: 0, Verdict: "" };
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "reviewing" }) },
      Runs: byID([run("a", "spec_critic", open), run("b", "critic", open)]),
      Proofs: {
        P1: { ID: "P1", Task: "A", SHA: sha, AttemptID: "old", Merge: sha, L2Skipped: true },
      },
    });
    const data = pipeline(state, "");
    expect(data).toMatchObject({ occupied: 1, unconfirmed: 1 });
    expect(data.graph.nodes.get("A")?.conflicts.join()).toContain("другой попытке");
    expect(stages(state)[3].summary).toContain("5A: Нет свежего сигнала");
    expect(stages(state)[5].summary).toBe("—");
    expect(stages(state)[5].facts).toContainEqual(["P1", sha]);
  });

  test("a failed L1 is not hidden by a later successful file; Simplify requires recorded evidence", () => {
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "rework", Simplification: "skipped" }) },
      Runs: byID([
        run("a", "check", { Status: "fail" }),
        run("b", "check", { Start: 250, End: 300 }),
      ]),
    });
    expect(stages(state)[2].summary).toContain("L1: Ошибка");
    expect(stages(state)[4].summary).toBe("Пропущено");
    state.Tasks!.A.Simplification = "done";
    state.Tasks!.A.SimplifiedFromSHA = "previous";
    expect(stages(state)[4].facts).toContainEqual(["Исходный SHA", "previous"]);
  });

  test("L1 check evidence resolves by Check.Run when the map key differs from the run ID", () => {
    const checkRun = run("r1", "check", { Exit: 0 });
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "done" }) },
      Runs: { r1: checkRun },
      Checks: {
        C9: {
          ID: "C9",
          Run: "r1",
          Path: "",
          Duration: 1,
          CPU: 0,
          MiB: 0,
          Passed: 0,
          Failed: 3,
          Skipped: 0,
          Failure: "",
          Exit: 1,
        },
      },
    });
    expect(runStatus(state, checkRun)).toBe("conflict");
    expect(stages(state)[2].summary).toContain("L1: Конфликт статусов");
    expect(render(state)).toContain("Проверки: прошло 0, ошибок 3, пропущено 0");
  });

  test("a colliding direct map key cannot hide the check bound to the run", () => {
    const checkRun = run("r1", "check", { Exit: 0 });
    const state = snapshot({
      Tasks: { A: task("A", [], { Status: "done" }) },
      Runs: { r1: checkRun },
      Checks: {
        r1: {
          ID: "r1",
          Run: "r2",
          Path: "",
          Duration: 1,
          CPU: 0,
          MiB: 0,
          Passed: 9,
          Failed: 0,
          Skipped: 0,
          Failure: "",
          Exit: 0,
        },
        C9: {
          ID: "C9",
          Run: "r1",
          Path: "",
          Duration: 1,
          CPU: 0,
          MiB: 0,
          Passed: 0,
          Failed: 3,
          Skipped: 0,
          Failure: "",
          Exit: 1,
        },
      },
    });
    expect(checkForRun(state, "r1")?.ID).toBe("C9");
    expect(checkForRun(state, "r1")).not.toBe(state.Checks?.r1);
    expect(runStatus(state, checkRun)).toBe("conflict");
    expect(stages(state)[2].summary).toContain("L1: Конфликт статусов");
    expect(render(state)).toContain("Проверки: прошло 0, ошибок 3, пропущено 0");
  });

  test("quota warnings use strict <10 and missing quota is not zero", () => {
    const html = render(
      snapshot({
        Quota: { a: 10, b: 0 },
        stale: true,
        quota_latest: [{ seat: "absent", at_ms: 20, status: "unknown", remaining: null }],
      }),
    );
    expect(html.match(/Осталось меньше 10%/g)).toHaveLength(1);
    expect(html.match(/<progress /g)).toHaveLength(3);
    expect(html).toContain("Телеметрия устарела");
    expect(html).toContain("все проекты");
  });
});

describe("owner-only R&D lane", () => {
  test("presence bits, zero, invalid cache and independent charge follow TrackUsage", () => {
    const r = track("one", {
      TokensIn: 0,
      TokensOut: 0,
      CachedTokens: 0,
      CostMicro: 1,
      ChargeMicro: 0,
    });
    expect(trackUsage(r)).toEqual({
      input: null,
      output: null,
      cache: null,
      cost: null,
      charge: null,
    });
    const measured = { ...r, TokensKnown: true, CacheKnown: true, CostKnown: true };
    expect(trackUsage(measured)).toEqual({ input: 0, output: 0, cache: 0, cost: 1, charge: null });
    expect(trackUsage({ ...measured, ChargeKnown: true, CostMicro: -1, CachedTokens: 1 })).toEqual({
      input: 0,
      output: 0,
      cache: null,
      cost: null,
      charge: 0,
    });
    expect(trackUsage({ ...measured, TokensOut: null })).toMatchObject({
      input: null,
      output: null,
      cache: null,
    });
  });

  test("groups by project and kind; never adds tasks, proofs, slots or code runs", () => {
    const tracks = portfolio.map((Project, i) => track(`track-${i}`, { Project }));
    tracks.push(
      track("another", { Kind: "experiment" }),
      track("unresolved", { Status: "running", End: 0, Exit: null }),
    );
    const state = snapshot({ TrackRuns: byID(tracks) });
    const all = pipeline(state, "");
    expect(all.tracks).toHaveLength(11);
    expect(all.projects.every((p) => !p.tasks && !p.proofs && p.tracks > 0)).toBe(true);
    expect(all.graph.order).toEqual([]);
    expect(all).toMatchObject({ recent: [], queue: [], occupied: 0 });
    expect(pipeline(state, project).tracks.map((group) => group.map((r) => r.ID))).toEqual([
      ["unresolved", "track-0"],
      ["another"],
    ]);
    expect(pipeline({ ...state, Demo: true }, "").tracks).toEqual([]);
    expect(pipeline(snapshot(), "").tracks).toEqual([]);
  });

  test("nullable exits, measured elapsed time and micro-USD render without private fields", () => {
    const r = {
      ...track("visible", { CostKnown: true, CostMicro: 1, ChargeKnown: true, ChargeMicro: 0 }),
      ArtifactSHA256: "hidden-artifact",
      LogSHA256: "hidden-log",
      Machine: "hidden-host",
      Raw: "hidden-raw",
    };
    const lost = track("unknown", {
      Status: "unknown",
      Exit: null,
      SummaryCode: "lost",
      ParentID: "visible",
    });
    const html = render(snapshot({ TrackRuns: byID([r, lost]) }));
    expect(html).toContain("Итог неизвестен");
    expect(html).toContain("Код выхода: <code>—</code>");
    expect(html).toContain("Код выхода: <code>0</code>");
    expect(html).toContain("23 мс");
    expect(html).toContain("0,000001");
    expect(html).toContain("0,00</dd>");
    expect(html).not.toMatch(/hidden-|5A|5B|Одобрено/);
    expect(render(snapshot({ TrackRuns: byID([r]) }), portfolio[1])).not.toContain("visible");
  });
});
