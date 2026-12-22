import {
  label,
  list,
  taskStatusSince,
  type Candidate,
  type Check,
  type OwnerTrackRun,
  type PipelineDAG,
  type PipelineNode,
  type PipelineStage,
  type Run,
  type SpecReview,
  type State,
  type Task,
} from "./model";

const terminal = new Set(["done", "failed", "stopped", "cancelled"]);
const working = new Set(["running", "checking", "reviewing", "arbitrating", "releasing"]);

// Checks are keyed by check ID, while evidence binds to a run through Check.Run.
export function checkForRun(state: State, runID: string): Check | undefined {
  const checks = state.Checks ?? {};
  const direct = Object.hasOwn(checks, runID) ? checks[runID] : undefined;
  if (direct && (!direct.Run || direct.Run === runID)) return direct;
  return Object.values(checks).find((check) => check.Run === runID);
}

// A project heartbeat is evidence of freshness, not a process exit. A daemon
// heartbeat or a fresh quota observation says nothing about this project.
export function runStatus(state: State, run: Run, project = state.Tasks?.[run.Task]?.Project) {
  if (!run.End) {
    const task = state.Tasks?.[run.Task];
    if (run.Status !== "running" || (task && terminal.has(task.Status))) return "conflict";
    const beat = project && state.heartbeats?.[project];
    return !state.stale &&
      beat &&
      beat >= run.Start &&
      beat <= state.At &&
      state.At - beat <= 30_000
      ? "running"
      : "unconfirmed";
  }
  const check = run.Role === "check" ? checkForRun(state, run.ID) : undefined;
  if (
    run.End < run.Start ||
    run.End > state.At ||
    run.Status === "running" ||
    (run.Status === "ok" && (run.Exit || (check && (check.Exit || check.Failed || check.Failure))))
  )
    return "conflict";
  return run.Status === "ok" && run.Verdict && run.Verdict !== "DONE" ? run.Verdict : run.Status;
}

// Mirror scorecard.TrackUsage presence rules. In particular a price is not a charge.
export function trackUsage(r: OwnerTrackRun) {
  const measured = (value: number | null): value is number =>
    value !== null && Number.isSafeInteger(value) && value >= 0;
  const input = r.TokensIn;
  const tokens = r.TokensKnown && measured(input) && measured(r.TokensOut);
  return {
    input: tokens ? input : null,
    output: tokens ? r.TokensOut : null,
    cache:
      tokens && r.CacheKnown && measured(r.CachedTokens) && r.CachedTokens <= input
        ? r.CachedTokens
        : null,
    cost: r.CostKnown && measured(r.CostMicro) ? r.CostMicro : null,
    charge: r.ChargeKnown && measured(r.ChargeMicro) ? r.ChargeMicro : null,
  };
}

// Keep disconnected chains together. Iterative Kahn traversal avoids a stack
// limit on deep plans. A corrupt cycle must not hide the other plans.
function levelsOf(nodes: Map<string, PipelineNode>) {
  const levels: PipelineNode[][] = [];
  const visited = new Set<string>();
  const pending = new Map<string, number>();
  for (const root of nodes.values()) {
    if (visited.has(root.id)) continue;
    const component = [root];
    visited.add(root.id);
    for (const n of component) {
      pending.set(n.id, n.prerequisites.length);
      for (const id of [...n.prerequisites, ...n.dependents]) {
        if (visited.has(id)) continue;
        visited.add(id);
        component.push(nodes.get(id)!);
      }
    }
    let level = component.filter((n) => !n.prerequisites.length);
    while (level.length) {
      levels.push(level);
      const next: PipelineNode[] = [];
      for (const n of level) {
        for (const id of n.dependents) {
          const left = pending.get(id)! - 1;
          pending.set(id, left);
          if (!left) next.push(nodes.get(id)!);
        }
      }
      level = next;
    }
    for (const n of component) {
      if (!pending.get(n.id)) continue;
      n.conflicts.push("Цикл в цепочке зависимостей");
      levels.push([n]);
    }
  }
  return levels;
}

function buildGraph(state: State, tasks: Task[], candidates: Map<string, Candidate>): PipelineDAG {
  const runs = Map.groupBy(list(state.Runs), (run) => run.Task);
  const proofs = Map.groupBy(list(state.Proofs), (proof) => proof.Task);
  const nodes = new Map<string, PipelineNode>();
  const priority = (task: Task) =>
    working.has(task.Status) ? 0 : terminal.has(task.Status) ? 2 : 1;
  tasks.sort(
    (a, b) => priority(a) - priority(b) || b.Created - a.Created || a.ID.localeCompare(b.ID),
  );
  for (const task of tasks) {
    const id = task.ID;
    const candidate = candidates.get(id);
    const attempts = (runs.get(id) ?? []).sort(
      (a, b) => b.Start - a.Start || b.Attempt - a.Attempt,
    );
    const receipts = (proofs.get(id) ?? []).sort((a, b) => (b.At ?? 0) - (a.At ?? 0));
    const conflicts: string[] = [];
    for (const run of attempts) {
      if (runStatus(state, run) === "conflict")
        conflicts.push(
          `${run.ID}: ${run.End ? "статус не соответствует завершению" : "нет отметки о завершении"}`,
        );
    }
    if (candidate && terminal.has(task.Status)) conflicts.push("Закрытая задача в очереди");
    if (receipts.length && task.SHA && !receipts.some((p) => p.SHA === task.SHA))
      conflicts.push("SHA задачи и квитанции не совпадают");
    if (receipts.some((p) => p.Merge && p.Merge !== p.SHA))
      conflicts.push("SHA слияния не совпадает с квитанцией");
    const attempt = attempts[0]?.AttemptID;
    const matching = receipts.filter((p) => p.SHA && p.SHA === task.SHA);
    if (attempt && matching.length && matching.every((p) => p.AttemptID !== attempt))
      conflicts.push("Квитанция относится к другой попытке");
    nodes.set(id, {
      id,
      task,
      runs: attempts,
      proofs: receipts,
      conflicts,
      dependents: [],
      // Queue.Needs contains only unsatisfied dependencies, not all edges.
      prerequisites: [...new Set([...(task.Deps ?? []), ...(candidate?.Needs ?? [])])],
      blocked: candidate?.Blocked ? label(candidate.Blocked) : "",
    });
  }
  for (const node of nodes.values()) {
    const waiting: string[] = [];
    for (const id of node.prerequisites) {
      if (!nodes.has(id)) {
        nodes.set(id, {
          id,
          missing: state.Tasks?.[id] ? "outside" : "absent",
          prerequisites: [],
          dependents: [],
          blocked: "",
          conflicts: [],
          runs: [],
          proofs: [],
        });
      }
      nodes.get(id)!.dependents.push(node.id);
      if (state.Tasks?.[id]?.Status !== "done") waiting.push(id);
    }
    if (waiting.length) {
      node.blocked ||=
        waiting.length <= 2 ? `Ожидает: ${waiting.join(", ")}` : `Не готовы: ${waiting.length}`;
      if (node.task && (working.has(node.task.Status) || node.task.Status === "done"))
        node.conflicts.push("Есть незавершённые зависимости");
    }
  }
  const levels = levelsOf(nodes);
  return { nodes, levels, order: levels.flat(), initial: tasks[0]?.ID };
}

export function neighbor(graph: PipelineDAG, node: PipelineNode, key: string) {
  switch (key) {
    case "ArrowLeft":
      return node.prerequisites[0];
    case "ArrowRight":
      return node.dependents[0];
    case "ArrowUp":
      return graph.order[graph.order.indexOf(node) - 1]?.id;
    case "ArrowDown":
      return graph.order[graph.order.indexOf(node) + 1]?.id;
    case "Home":
      return graph.order[0]?.id;
    case "End":
      return graph.order.at(-1)?.id;
  }
}

export function pipelineStages(state: State, node: PipelineNode): PipelineStage[] {
  const { task, runs, proofs, prerequisites, dependents } = node;
  const review = task?.SpecReviewID ? state.SpecReviews?.[task.SpecReviewID] : undefined;
  const panel = review?.Project === task?.Project ? review : undefined;
  // Attempt is a per-role counter. Never pair a previous 5A with a new 5B.
  const worker = runs.find((r) => r.Role === "worker");
  const attempt = runs[0]?.AttemptID;
  const proof = proofs.find(
    (p) => p.SHA && p.SHA === task?.SHA && (!attempt || p.AttemptID === attempt),
  );
  const current = runs.filter((r) =>
    attempt ? r.AttemptID === attempt : !r.AttemptID && r.Start >= (worker?.Start ?? 0),
  );
  const latest = (role: string) => current.find((r) => r.Role === role);
  const result = (r?: Run) => (r ? label(runStatus(state, r)) : "—");
  const work = latest("worker") ?? latest("teamlead");
  function branch(role: string) {
    const critic = latest(role);
    if (!critic || runStatus(state, critic) !== "DEADLOCK")
      return { critic, summary: result(critic) };
    const arbiter = current.find(
      (r) =>
        r.Role === "arbiter" &&
        r.ArbiterTargetRunID === critic.ID &&
        r.Start >= critic.End &&
        r.SHA &&
        r.SHA === critic.SHA &&
        r.ManifestSHA256 === critic.ManifestSHA256 &&
        r.Family !== critic.Family &&
        r.Family !== work?.Family,
    );
    return { critic, arbiter, summary: `${result(critic)} · арбитр: ${result(arbiter)}` };
  }
  const spec = branch("spec_critic");
  const code = branch("critic");
  const checks = current.filter((r) => r.Role === "check");
  const check = checks.find((r) => runStatus(state, r) !== "ok") ?? checks[0];
  const simplify = current.find((r) => r.Role.startsWith("simplify_"));
  return [
    {
      key: "spec",
      name: "Спека и панель",
      summary: panel
        ? `${panel.ID} · ${{ pass: "Принято", revise: "Доработка", block: "Блокировка" }[panel.Status]}`
        : task?.SpecReviewID
          ? "Нет данных о ревью"
          : task?.FastTrack
            ? "Fast-track"
            : "—",
      facts: [
        ["Спека", panel?.SpecPath || task?.SpecPath || "—"],
        ["Ревью", task?.SpecReviewID || "—"],
        ["Раунд", String(panel?.Round || "—")],
        [
          "Панель",
          panel?.PanelSize ? `${panel.PanelSize}${panel.PanelDegraded ? " (неполная)" : ""}` : "—",
        ],
        ...(panel?.Members ?? []).map((m): [string, string] => [
          m.RunID,
          [m.Family, m.Model, m.Status].filter(Boolean).join(" · ") || "—",
        ]),
      ],
    },
    {
      key: "deps",
      name: "Зависимости",
      summary: node.blocked || (prerequisites.length ? `Всего: ${prerequisites.length}` : "—"),
      facts: [
        ["Зависит от", prerequisites.join(", ") || "—"],
        ["Открывает", dependents.join(", ") || "—"],
      ],
    },
    {
      key: "work",
      name: "Исполнитель и L1",
      summary: `${result(work)} · L1: ${result(check)}`,
      facts: [
        ["Исполнитель", proof?.Worker || work?.ID || "—"],
        ["L1", proof?.L1 || check?.ID || "—"],
        ["Гигиена", proof?.Hygiene || "—"],
      ],
      runs: runs.filter((r) => ["worker", "teamlead", "check"].includes(r.Role)),
    },
    {
      key: "review",
      name: "Параллельная приёмка",
      summary: proof?.L2Skipped ? "L2 пропущен" : `5A: ${spec.summary} · 5B: ${code.summary}`,
      facts: [
        ["5A · спека", proof?.L2Spec || spec.critic?.ID || "—"],
        ["5B · код", proof?.L2 || code.critic?.ID || "—"],
        ["Арбитр 5A", spec.arbiter?.ID || proof?.SpecArbiter || "—"],
        ["Арбитр 5B", code.arbiter?.ID || proof?.Arbiter || "—"],
        [
          "Общее семейство",
          proof?.SharedCriticFamily === undefined ? "—" : proof.SharedCriticFamily ? "Да" : "Нет",
        ],
      ],
      runs: runs.filter((r) => ["spec_critic", "critic", "arbiter"].includes(r.Role)),
    },
    {
      key: "simplify",
      name: "Simplify",
      summary: task?.Simplification
        ? label(task.Simplification)
        : proof?.SimplifiedFrom
          ? "Есть запись"
          : result(simplify),
      facts: [
        ["Исходный SHA", proof?.SimplifiedFrom || task?.SimplifiedFromSHA || "—"],
        ["Повтор L1", proof?.SimplifyL1 || "—"],
        ["Причина", task?.SimplifyReason || "—"],
      ],
      runs: runs.filter((r) => r.Role.startsWith("simplify_")),
    },
    {
      key: "proof",
      name: "Квитанция и слияние",
      summary: proof
        ? `${proof.ID} · ${proof.Failed ? "Сбой выпуска" : proof.Merge === proof.SHA ? "Слито" : "Слияние: —"}`
        : "—",
      facts: [
        ["Слияние", proof?.Merge || "—"],
        ["Проверенный SHA", proof?.ReviewedSHA || "—"],
        ["L1 после переноса", proof?.RebaseL1 || "—"],
        ["Выпуск", task?.Release ? label(task.Release) : "—"],
        ...proofs.map((p): [string, string] => [
          p.ID,
          [p.SHA, p.Failed].filter(Boolean).join(" · ") || "—",
        ]),
      ],
    },
  ];
}

export function pipeline(state: State, project: string) {
  const tasks = list(state.Tasks);
  const runs = list(state.Runs);
  const reviews = new Map<string, SpecReview>();
  const projects = list(state.Projects)
    .sort((a, b) => a.Rank - b.Rank)
    .map((item) => ({ ...item, tasks: 0, proofs: 0, tracks: 0, last: 0 }));
  const byID = new Map(projects.map((p) => [p.ID, p]));
  function activity(id: string, at?: number) {
    const entry = byID.get(id);
    if (entry) entry.last = Math.max(entry.last, at ?? 0);
    return entry;
  }
  for (const t of tasks) {
    const entry = activity(t.Project, taskStatusSince(t, state.status_since));
    if (entry) entry.tasks++;
  }
  for (const p of list(state.Proofs)) {
    const entry = activity(state.Tasks?.[p.Task]?.Project ?? "", p.At);
    if (entry) entry.proofs++;
  }
  for (const request of list(state.Requests))
    activity(request.Project, request.Closed || request.Created);
  for (const review of list(state.SpecReviews)) {
    activity(review.Project, review.At);
    if (review.RunID) reviews.set(review.RunID, review);
    for (const member of review.Members ?? []) reviews.set(member.RunID, review);
  }
  const projectOf = (run: Run) =>
    reviews.get(run.ID)?.Project ?? state.Tasks?.[run.Task]?.Project ?? "";
  for (const run of runs) activity(projectOf(run), run.End || run.Start);
  const recent = runs
    .filter((run) => !project || projectOf(run) === project)
    .sort((a, b) => Number(!!a.End) - Number(!!b.End) || (b.End || b.Start) - (a.End || a.Start));
  const candidates = new Map((state.Queue ?? []).map((c) => [c.ID, c]));
  const visible = (id: string) => !project || state.Tasks?.[id]?.Project === project;
  const scoped = tasks.filter((t) => visible(t.ID));
  const active = scoped.filter((t) => !candidates.has(t.ID) && !terminal.has(t.Status));
  const queue = [...candidates.keys()].filter(visible).concat(active.map((t) => t.ID));
  // A parallel 5A/5B pair shares one task lease. The owner projection omits
  // leases, so this is explicitly an estimate based on open code runs.
  const slots = new Map<string, string>();
  for (const run of runs) {
    if (run.End) continue;
    const status = runStatus(state, run, projectOf(run));
    const key = run.Task || run.ID;
    if (status !== "conflict" && slots.get(key) !== "unconfirmed") slots.set(key, status);
  }
  const tracks = state.Demo ? [] : list(state.TrackRuns);
  for (const track of tracks) {
    const entry = activity(track.Project, track.End || track.Start);
    if (entry) entry.tracks++;
  }
  const groups = Map.groupBy(
    tracks
      .filter((r) => !project || r.Project === project)
      .sort((a, b) => Number(!!a.End) - Number(!!b.End) || (b.End || b.Start) - (a.End || a.Start)),
    (r) => `${r.Project}:${r.Kind}`,
  );
  return {
    queue,
    candidates,
    recent,
    projects,
    reviews,
    projectOf,
    graph: buildGraph(state, scoped, candidates),
    tracks: [...groups.values()],
    occupied: slots.size,
    unconfirmed: [...slots.values()].filter((status) => status === "unconfirmed").length,
  };
}
