import { list, taskStatusSince, type Run, type SpecReview, type State } from "./model";

export function pipeline(state: State, project: string) {
  const tasks = list(state.Tasks);
  const runs = list(state.Runs);
  const reviews = new Map<string, SpecReview>();
  const projects = list(state.Projects)
    .sort((a, b) => a.Rank - b.Rank)
    .map((item) => ({ ...item, tasks: 0, proofs: 0, last: 0 }));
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
  const active = tasks.filter(
    (t) =>
      visible(t.ID) &&
      !candidates.has(t.ID) &&
      !["done", "failed", "stopped", "cancelled"].includes(t.Status),
  );
  const queue = [...candidates.keys()].filter(visible).concat(active.map((t) => t.ID));
  return {
    queue,
    candidates,
    recent,
    projects,
    reviews,
    projectOf,
    occupied: runs.filter((r) => !r.End).length,
  };
}
