export type Row = {
  ID: string;
  Project: string;
  Task?: string;
  Request?: string;
  Title?: string;
  Text?: string;
  Reason?: string;
  Status: string;
  SHA: string;
  At?: number;
  Created?: number;
  Closed?: number;
  Outcome?: string;
  Profile?: string;
  Kind?: string;
  Priority?: number;
  Options?: { Text: string; Recommended: boolean }[];
  Reversible?: boolean;
  Auto?: number;
  Question?: string;
};
export type Task = Row & {
  Title: string;
  Deps: string[] | null;
  Role: string;
  Priority: number;
  Rework: number;
  Max?: number;
  Effort?: string;
  Branch?: string;
  Parent?: string;
  Preferred?: string;
  SpecReviewID?: string;
  SpecPath?: string;
  FastTrack?: boolean;
  Simplify?: boolean;
  Simplification?: string;
  SimplifyReason?: string;
  SimplifiedFromSHA?: string;
  Release: string;
  Verified: string;
  Feedback: string;
  Created: number;
};
export type Run = {
  ID: string;
  Task: string;
  Role: string;
  Provider?: string;
  Machine: string;
  Model: string;
  Family: string;
  Status: string;
  Start: number;
  End: number;
  Attempt: number;
  AttemptID?: string;
  ArbiterTargetRunID?: string;
  ManifestSHA256?: string;
  Exit?: number;
  Rework: boolean;
  Limit: boolean;
  Verdict: string;
  Error: string;
  SHA: string;
};
// Detached api.OwnerTrackRun projection, never the raw Book fact or a code Run.
export type OwnerTrackRun = {
  ID: string;
  Project: string;
  Kind: "research" | "colab" | "benchmark" | "experiment";
  Provider: string;
  Family: string;
  Model: string;
  ParentID?: string;
  Start: number;
  End: number;
  DurationMS: number;
  Status: "running" | "ok" | "failed" | "cancelled" | "infra_failed" | "unknown";
  Exit: number | null;
  SummaryCode?:
    | "completed"
    | "nonzero"
    | "signal"
    | "abandoned"
    | "launch_failed"
    | "turn_unconfirmed"
    | "lost";
  TokensKnown: boolean;
  CacheKnown: boolean;
  CostKnown: boolean;
  ChargeKnown: boolean;
  TokensIn: number | null;
  TokensOut: number | null;
  CachedTokens: number | null;
  CostMicro: number | null;
  ChargeMicro: number | null;
};
export type Check = {
  ID: string;
  Run: string;
  Path: string;
  Duration: number;
  CPU: number;
  MiB: number;
  Passed: number;
  Failed: number;
  Skipped: number;
  Failure: string;
  Exit: number;
};
export type Proof = {
  ID: string;
  Task: string;
  SHA: string;
  Main?: string;
  Base?: string;
  Branch?: string;
  Worker?: string;
  L1?: string;
  L2?: string;
  L2Spec?: string;
  AttemptID?: string;
  SharedCriticFamily?: boolean;
  ReviewedSHA?: string;
  RebaseL1?: string;
  SimplifyL1?: string;
  SimplifiedFrom?: string;
  SimplifyFinder?: string;
  SimplifyApply?: string;
  SimplifyCheck?: string;
  Arbiter?: string;
  SpecArbiter?: string;
  Hygiene?: string;
  Merge?: string;
  Push?: string;
  CI?: string;
  Deploy?: string;
  Smoke?: string;
  Rollback?: string;
  Failed?: string;
  L2Skipped?: boolean;
  Files?: number;
  At?: number;
};
export type Candidate = {
  ID: string;
  Rank: number;
  Priority: number;
  Boost: string;
  Recovery: boolean;
  Needs: string[] | null;
  Blocked: string;
};
export type Host = {
  Machine?: string;
  At?: number;
  Heartbeat?: number;
  Online?: boolean;
  Total?: number;
  CPU: number;
  Free: number;
  Load?: number;
  Disk: number;
  Other: number;
  Role: string;
  Runs: Record<string, { CPU: number; MiB: number }>;
};
export type Project = {
  Name: string;
  ID: string;
  Rank: number;
  DefaultProfile?: string;
  Slots?: number;
  Push?: boolean;
  Base?: string;
};
export type AuthWarning = {
  provider: string;
  severity: "warn" | "crit" | string;
  code: string;
  expires_at?: number;
  remaining_s?: number;
  has_refresh?: boolean;
  checked_at: number;
  message: string;
};
export type MemGuard = {
  machine: string;
  severity: "warn" | "crit" | string;
  code: string;
  free_mib: number;
  total_mib?: number;
  slot_mib?: number;
  need_mib?: number;
  at: number;
  message: string;
};
export type SpecFinding = {
  ID: string;
  Category?: string;
  ResolutionMarker?: string;
  Status: "open" | "still_open" | "fixed" | "dismissed";
  EvidenceRef?: string;
  FoundBy?: string[];
  RunIDs?: string[];
};
export type SpecReviewMember = {
  RunID: string;
  Provider?: string;
  Family?: string;
  Model?: string;
  Status?: string;
  OpenFindings?: number;
  Summary?: string;
};
export type SpecReview = {
  ID: string;
  RunID?: string;
  PanelSize?: number;
  PanelDegraded?: boolean;
  Members?: SpecReviewMember[];
  CaseID: string;
  PreviousID: string;
  Project: string;
  Round: number;
  SpecPath: string;
  Status: "pass" | "revise" | "block";
  OpenFindings: number;
  Findings?: SpecFinding[];
  Summary?: string;
  At: number;
};
export type Decision = Partial<Row> & {
  ID: string;
  Actor: string;
  Kind?: string;
  Project?: string;
  CaseID?: string;
  Ref?: string;
  Outcome?: string;
  ChoiceText?: string;
  Reason: string;
  AuthSource?: string;
  ExpiresAt?: number;
  At: number;
};
export type Mark = { At: number; Kind: string; ID: string };
export type State = {
  At: number;
  Queue: Candidate[] | null;
  History?: Mark[];
  Projects?: Record<string, Project>;
  Tasks?: Record<string, Task>;
  Requests?: Record<string, Row>;
  Questions?: Record<string, Row>;
  Words?: Record<string, Row>;
  MaxSpecReviewRounds?: number;
  SpecReviews?: Record<string, SpecReview>;
  Decisions?: Record<string, Decision>;
  Signals?: Record<string, Mark>;
  Runs?: Record<string, Run>;
  TrackRuns?: Record<string, OwnerTrackRun>;
  Checks?: Record<string, Check>;
  Proofs?: Record<string, Proof>;
  Queues?: Record<string, { At: number; Expected: string; Chosen: string }>;
  Hosts: Record<string, Host | null>;
  Quota: Record<string, number> | null;
  quota_latest?: {
    seat: string;
    at_ms: number;
    remaining: number | null;
    status: string;
  }[] | null;
  heartbeats?: Record<string, number> | null;
  stale?: boolean;
  Probes?: Record<string, string>;
  auth_warnings?: AuthWarning[];
  mem_guards?: MemGuard[];
  status_since?: Record<string, number>;
  Slots: number;
  Free: number;
  Diagnostics: Record<string, number>;
  Writable: boolean;
  Demo: boolean;
};
export const list = <T>(items?: Record<string, T> | null) =>
  Object.values(items ?? {});
// Evaluate expiry at snapshot time, including when replaying the Book.
export function actionableSpecReviews(state: State) {
  const maxRounds = state.MaxSpecReviewRounds ?? 5;
  const reviews = list(state.SpecReviews);
  const latest = new Map<string, SpecReview>();
  for (const review of reviews) {
    if (review.Round > (latest.get(review.CaseID)?.Round ?? 0))
      latest.set(review.CaseID, review);
  }
  const active = list(state.Decisions).filter(
    (d) =>
      d.Actor === "owner" &&
      d.Kind === "spec_finding" &&
      d.At <= state.At &&
      (!d.ExpiresAt || d.ExpiresAt > state.At) &&
      !state.Signals?.[`decision_revoked:${d.ID}`],
  );
  return [...latest.values()].flatMap((review) => {
    if (review.Status === "pass") return [];
    const atCap = review.Round >= maxRounds;
    // Exclude capped cases already superseded by a successor Round 1 on the same spec.
    if (
      atCap &&
      reviews.some(
        (other) =>
          other.CaseID !== review.CaseID &&
          other.Project === review.Project &&
          other.SpecPath === review.SpecPath &&
          other.Round === 1 &&
          other.At >= review.At,
      )
    ) {
      return [];
    }
    const decisions = active.filter(
      (d) => d.Project === review.Project && d.CaseID === review.CaseID,
    );
    const needsRoundCapReset =
      atCap &&
      !decisions.some(
        (d) =>
          d.Ref === "ROUND_CAP" &&
          d.Outcome === "approved" &&
          !state.Signals?.[`decision_consumed:${d.ID}`],
      );
    // At round cap, book.approvedHistoricalReset only clears findings on approved or selected_option.
    const pendingDecisions = (review.Findings ?? []).filter(
      (f) =>
        (f.Status === "open" || f.Status === "still_open") &&
        f.ResolutionMarker === "User decision needed" &&
        !decisions.some(
          (d) =>
            d.Ref === f.ID &&
            (!atCap ||
              d.Outcome === "approved" ||
              d.Outcome === "selected_option"),
        ),
    );
    return needsRoundCapReset || pendingDecisions.length
      ? [{ review, maxRounds, needsRoundCapReset, pendingDecisions }]
      : [];
  });
}

export const labels: Record<string, string> = {
  running: "В работе",
  unconfirmed: "Нет свежего сигнала",
  conflict: "Конфликт статусов",
  unknown: "Итог неизвестен",
  infra_failed: "Сбой инфраструктуры",
  pending: "В ожидании",
  done: "Готово",
  ok: "Готово",
  queued: "В очереди",
  checking: "Проверка",
  reviewing: "Приёмка",
  arbitrating: "Арбитраж",
  waiting_owner: "Нужен владелец",
  waiting_deps: "Ожидание",
  failed: "Ошибка",
  fail: "Ошибка",
  rework: "Повтор",
  stopped: "Остановлено",
  timeout: "Таймаут",
  rate_limited: "Лимит",
  active: "Активна",
  open: "Открыт",
  answered: "Отвечено",
  auto_accepted: "Автовыбор",
  intake: "На входе",
  planning: "Планируется",
  blocked: "Заблокировано",
  cancelled: "Отменено",
  skipped: "Пропущено",
  teamlead: "Тимлид",
  check: "Проверка",
  worker: "Исполнитель",
  spec_review: "Ревью спеки",
  simplify_finder: "Поиск упрощений",
  simplify_apply: "Применение упрощений",
  simplify_check: "Проверка упрощений",
  approved: "Одобрено",
  selected_option: "Выбран вариант",
  rejected: "Отклонено",
  critic: "Приёмка",
  spec_critic: "Приёмка спеки",
  arbiter: "Арбитраж",
  release: "Выпуск",
  releasing: "Выпуск",
  recovery: "Восстановление",
  decision: "Решение",
  auth: "Доступ",
  red_stop: "Стоп",
  release_confirm: "Подтверждение выпуска",
  APPROVE: "Одобрено",
  REQUEST_CHANGES: "На доработку",
  DEADLOCK: "Разногласие",
  slots: "Нет мест",
  ram: "Мало памяти",
  quota: "Квота исчерпана",
  deps: "Ожидает зависимости",
  stop: "Пауза",
  writer: "Ветка занята",
  proof: "Нет доказательств",
  shadow: "Только просмотр",
  unverified: "Выпуск не подтверждён",
  verified_in_book: "Выпуск подтверждён в книге",
  not_required: "Без выпуска",
  recorded: "Выпуск записан",
  merge_only: "Только слияние",
  quick: "Быстрый",
  feature: "Фича",
  hardened: "Усиленный",
  research: "Исследование",
  observed: "Наблюдается",
  QUOTA_UNAVAILABLE: "Квота недоступна",
};
export const profiles = [
  { id: "quick", label: "Быстрый (quick)", hint: "Без плана, до 1 возврата" },
  {
    id: "feature",
    label: "Фича (feature)",
    hint: "План, исполнение, L1 и слепое ревью L2",
  },
  {
    id: "hardened",
    label: "Усиленный (hardened)",
    hint: "Строгий scope, подтверждение выпуска",
  },
  {
    id: "research",
    label: "Исследование (research)",
    hint: "Длинный горизонт и артефакты",
  },
] as const;
export const label = (s: string) => labels[s] ?? s;
export const dur = (ms: number) =>
  ms < 1000
    ? `${ms} мс`
    : ms < 60000
      ? `${Math.floor(ms / 1000)} с`
      : ms < 3600000
        ? `${Math.floor(ms / 60000)} мин`
        : `${Math.floor(ms / 3600000)} ч ${Math.floor(ms / 60000) % 60} мин`;
export const title = (r: Row | Decision) => r.Title || r.Text || r.Reason || r.ID;
export const tone = (s: string) =>
  ["done", "ok", "answered", "auto_accepted", "APPROVE"].includes(s)
    ? "green"
    : [
          "failed",
          "infra_failed",
          "conflict",
          "fail",
          "timeout",
          "rework",
          "rate_limited",
          "REQUEST_CHANGES",
          "DEADLOCK",
        ].includes(s)
      ? "red"
      : [
            "running",
            "unconfirmed",
            "unknown",
            "checking",
            "reviewing",
            "waiting_owner",
            "arbitrating",
            "open",
            "releasing",
          ].includes(s)
        ? "amber"
        : "muted";
export const numericID = (id: string) => {
  const m = /(\d+)$/.exec(id);
  return m ? Number(m[1]) : 0;
};

const ACTIVE_TASK_STATUSES = new Set([
  "running",
  "checking",
  "reviewing",
  "arbitrating",
  "releasing",
]);
const OPEN_TASK_STATUSES = new Set([
  "waiting_owner",
  "rework",
  "queued",
  "waiting_deps",
]);

export function requestTier(r: Row, tasks: Task[], runs: Run[]): number {
  const rt = tasks.filter((t) => t.Request === r.ID);
  const taskIDs = new Set(rt.map((t) => t.ID));
  const hasLiveRun = runs.some((run) => taskIDs.has(run.Task) && !run.End);
  if (hasLiveRun || rt.some((t) => ACTIVE_TASK_STATUSES.has(t.Status))) {
    return 3;
  }
  if (
    r.Status === "intake" ||
    r.Status === "planning" ||
    rt.some((t) => OPEN_TASK_STATUSES.has(t.Status))
  ) {
    return 2;
  }
  if (r.Status === "done" || rt.some((t) => t.Status === "done")) {
    return 1;
  }
  return 0;
}

export function sortRequests(
  requests: Row[],
  tasks: Task[],
  runs: Run[],
): Row[] {
  return [...requests].sort((a, b) => {
    const td = requestTier(b, tasks, runs) - requestTier(a, tasks, runs);
    if (td !== 0) return td;
    const cd = (b.Created ?? 0) - (a.Created ?? 0);
    if (cd !== 0) return cd;
    return numericID(b.ID) - numericID(a.ID);
  });
}

export function pickDefaultRequest(
  requests: Row[],
  tasks: Task[],
  runs: Run[],
): Row | undefined {
  return sortRequests(requests, tasks, runs)[0];
}

// The six views of a ticket are distinct from the legacy four-run readout below.
export type PipelineStage = {
  key: "spec" | "deps" | "work" | "review" | "simplify" | "proof";
  name: string;
  summary: string;
  facts: [string, string][];
  runs?: Run[];
};
export type PipelineNode = {
  id: string;
  task?: Task;
  missing?: "absent" | "outside";
  prerequisites: string[];
  dependents: string[];
  blocked: string;
  conflicts: string[];
  runs: Run[];
  proofs: Proof[];
};
export type PipelineDAG = {
  nodes: Map<string, PipelineNode>;
  levels: PipelineNode[][];
  order: PipelineNode[];
  initial?: string;
};

export type StageInfo = {
  key: "worker" | "l1" | "l2" | "proof";
  name: string;
  short: string;
  status: string;
  meta: string;
  duration: number;
  sha?: string;
};

export function taskStages(
  t: Task,
  runs: Run[],
  checks: Check[],
  proofs: Proof[],
  at: number,
): StageInfo[] {
  const tr = runs
    .filter((r) => r.Task === t.ID)
    .sort((a, b) => a.Start - b.Start);
  const workerRuns = tr.filter(
    (r) => r.Role === "worker" || r.Role === "teamlead",
  );
  const checkRuns = tr.filter((r) => r.Role === "check");
  const reviewRuns = tr.filter(
    (r) => r.Role === "critic" || r.Role === "arbiter",
  );
  const proof = proofs
    .filter((p) => p.Task === t.ID)
    .sort((a, b) => (b.At ?? 0) - (a.At ?? 0))[0];

  const lastW = workerRuns.at(-1);
  const wDur = workerRuns.reduce((acc, r) => acc + (r.End || at) - r.Start, 0);
  const wStatus = lastW
    ? !lastW.End
      ? "running"
      : lastW.Status === "ok"
        ? "done"
        : lastW.Status
    : t.Status === "running"
      ? "running"
      : t.Status === "done"
        ? "done"
        : t.Status === "waiting_owner"
          ? "waiting_owner"
          : t.Status === "stopped"
            ? "stopped"
            : "waiting_deps";
  const wModel = lastW
    ? [lastW.Provider, lastW.Model].filter(Boolean).join("/") || lastW.Family
    : t.Preferred || "agy";

  const lastC = checkRuns.at(-1);
  const cDur = checkRuns.reduce((acc, r) => acc + (r.End || at) - r.Start, 0);
  const taskChecks = checks.filter((c) =>
    checkRuns.some((r) => r.ID === c.Run),
  );
  const passedCount = taskChecks.reduce((a, c) => a + c.Passed, 0);
  const failedCount = taskChecks.reduce((a, c) => a + c.Failed, 0);
  const cStatus = lastC
    ? !lastC.End
      ? "checking"
      : lastC.Status === "ok"
        ? "done"
        : t.Status === "rework"
          ? "rework"
          : lastC.Status
    : proof?.L1
      ? "done"
      : t.Status === "checking"
        ? "checking"
        : "waiting_deps";
  const cMeta = taskChecks.length
    ? `Прошли: ${passedCount}${failedCount ? `, с ошибкой: ${failedCount}` : ""}`
    : lastC
      ? lastC.Model || "Docker L1"
      : proof?.Files
        ? `${proof.Files} провер.`
        : "Docker L1";

  const lastR = reviewRuns.at(-1);
  const rDur = reviewRuns.reduce((acc, r) => acc + (r.End || at) - r.Start, 0);
  const rStatus = proof?.L2Skipped
    ? "skipped"
    : lastR
      ? !lastR.End
        ? lastR.Role === "arbiter"
          ? "arbitrating"
          : "reviewing"
        : lastR.Verdict === "APPROVE"
          ? "done"
          : lastR.Verdict === "REQUEST_CHANGES"
            ? "rework"
            : lastR.Verdict === "DEADLOCK"
              ? "fail"
              : lastR.Status
      : t.Status === "reviewing"
        ? "reviewing"
        : t.Status === "arbitrating"
          ? "arbitrating"
          : "waiting_deps";
  const rMeta = proof?.L2Skipped
    ? "Пропущена (quick)"
    : lastR
      ? [
          [lastR.Provider, lastR.Model].filter(Boolean).join("/"),
          lastR.Verdict && lastR.Verdict !== "DONE" ? label(lastR.Verdict) : "",
        ]
          .filter(Boolean)
          .join(", ")
      : "Codex L2";

  const pStatus =
    t.Release === "verified_in_book" || (proof && !proof.Failed)
      ? "done"
      : proof?.Failed
        ? "fail"
        : t.Status === "releasing"
          ? "releasing"
          : t.Status === "done"
            ? "done"
            : "waiting_deps";
  const pMeta =
    t.Release === "verified_in_book"
      ? `${proof?.ID ? proof.ID + ": " : ""}Выпуск подтверждён`
      : proof && !proof.Failed
        ? `${proof.ID}: принято в книге`
        : proof?.Failed
          ? `${proof.ID}: сбой ${proof.Failed}`
          : t.Status === "done"
            ? label(t.Release || "done")
            : "Book Proof";

  return [
    {
      key: "worker",
      name: "Исполнитель",
      short: "Исп",
      status: wStatus,
      meta: wModel,
      duration: wDur,
      sha: lastW?.SHA || t.SHA,
    },
    {
      key: "l1",
      name: "Проверка L1",
      short: "L1",
      status: cStatus,
      meta: cMeta,
      duration: cDur,
      sha: lastC?.SHA,
    },
    {
      key: "l2",
      name: "Приёмка L2",
      short: "L2",
      status: rStatus,
      meta: rMeta,
      duration: rDur,
      sha: lastR?.SHA,
    },
    {
      key: "proof",
      name: "Доказательство",
      short: "Proof",
      status: pStatus,
      meta: pMeta,
      duration: 0,
      sha: proof?.SHA || t.Verified || t.SHA,
    },
  ];
}

export function taskStatusSince(
  t: Task,
  statusSince?: Record<string, number>,
): number {
  const fromMap = statusSince?.[t.ID];
  if (fromMap && fromMap > 0) return fromMap;
  if (t.Status === "rework" && (t as { Returned?: number }).Returned) {
    return (t as { Returned?: number }).Returned!;
  }
  return t.Created || 0;
}

export type CandidateGuard = {
  severity: "crit" | "warn" | "info";
  kind: "mem" | "quota" | "blocked" | "recovery" | "boost";
  text: string;
};

export function candidateGuard(
  c: Candidate,
  s: State,
  pro: boolean,
): CandidateGuard | null {
  const topMem = s.mem_guards?.[0];
  const lowQuota = Object.entries(s.Quota ?? {})
    .filter(([, pct]) => pct < 10)
    .sort(([, a], [, b]) => a - b)[0];

  if (c.Blocked === "ram") {
    return {
      severity: "crit",
      kind: "mem",
      text: topMem
        ? topMem.message
        : `mem-guard crit: свободно ${s.Free} МиБ`,
    };
  }
  if (c.Blocked === "quota") {
    return {
      severity: "crit",
      kind: "quota",
      text: lowQuota
        ? `quota-guard crit: ${lowQuota[0]} ${lowQuota[1]}%`
        : "quota-guard crit: нет доступной квоты",
    };
  }
  if (c.Blocked && c.Blocked !== "deps") {
    return {
      severity: c.Blocked === "stop" ? "crit" : "warn",
      kind: "blocked",
      text: label(c.Blocked),
    };
  }
  if (!c.Needs?.length && topMem && (topMem.severity === "crit" || pro)) {
    return {
      severity: topMem.severity === "crit" ? "crit" : "warn",
      kind: "mem",
      text: topMem.message,
    };
  }
  if (!c.Needs?.length && lowQuota && pro) {
    return {
      severity: lowQuota[1] < 5 ? "crit" : "warn",
      kind: "quota",
      text: `quota-guard ${lowQuota[1] < 5 ? "crit" : "warn"}: ${lowQuota[0]} ${lowQuota[1]}%`,
    };
  }
  return null;
}

export function layers(tasks: Task[]) {
  const pending = new Set(tasks.map((t) => t.ID)),
    cols: Task[][] = [];
  while (pending.size) {
    const next = tasks.filter(
      (t) => pending.has(t.ID) && !t.Deps?.some((d) => pending.has(d)),
    );
    if (!next.length) {
      cols.push(tasks.filter((t) => pending.has(t.ID)));
      break;
    }
    cols.push(next);
    next.forEach((t) => pending.delete(t.ID));
  }
  return cols;
}
export function lanes(
  runs: Run[],
  end: number,
  hit?: (r: Run) => { left: number; right: number },
) {
  const lines: Run[][] = [];
  for (const run of runs.toSorted((a, b) => a.Start - b.Start)) {
    const l = lines.find((a) =>
      hit
        ? hit(a.at(-1)!).right <= hit(run).left
        : (a.at(-1)!.End || end) <= run.Start,
    );
    if (l) l.push(run);
    else lines.push([run]);
  }
  return lines;
}

export const SCORECARD_WINDOWS = ["24h", "7d", "30d", "all"] as const;
export type ScorecardWindow = (typeof SCORECARD_WINDOWS)[number];

export type ScorecardWindowSummary = {
  accepted_in_book: number;
  intermediate_workers_done: number;
  published: number;
  attributed_terminal: number;
  unattributed: number;
  done_first_pass: number;
  reworked: number;
  failed_without_rework: number;
  stopped: number;
  first_pass_rate: number | null;
  rework_rate: number | null;
  failed_without_rework_rate: number | null;
  stopped_rate: number | null;
  total_runs: number;
  known_token_runs: number;
  known_cost_runs: number;
  tokens_in: number | null;
  tokens_out: number | null;
  cost_micro: number | null;
};

export type ScorecardWorkerBucket = {
  attributed_terminal: number;
  done_first_pass: number;
  reworked: number;
  failed_without_rework: number;
  stopped: number;
  first_pass_rate: number | null;
  rework_rate: number | null;
  failed_without_rework_rate: number | null;
  stopped_rate: number | null;
  total_runs: number;
  known_token_runs: number;
  known_cost_runs: number;
  tokens_in: number | null;
  tokens_out: number | null;
  cost_micro: number | null;
};

export type ScorecardReviewBucket = {
  total_runs: number;
  ok_runs: number;
  approve_count: number;
  request_changes_count: number;
  deadlock_count: number;
  error_runs: number;
  approve_rate: number | null;
  request_changes_rate: number | null;
  deadlock_rate: number | null;
  error_rate: number | null;
  known_token_runs: number;
  known_cost_runs: number;
  tokens_in: number | null;
  tokens_out: number | null;
  cost_micro: number | null;
};

export type ScorecardModelRow = {
  provider: string;
  family: string;
  model: string;
  worker: ScorecardWorkerBucket;
  critic: ScorecardReviewBucket;
  spec_critic: ScorecardReviewBucket;
  arbiter: ScorecardReviewBucket;
};

export type ScorecardReport = {
  window: ScorecardWindow;
  at_ms: number;
  from_ms: number;
  summary: ScorecardWindowSummary;
  summary_24h: ScorecardWindowSummary;
  summary_7d: ScorecardWindowSummary;
  models: ScorecardModelRow[];
};

export type ScorecardTelemetryView = {
  status: "unmetered" | "partial" | "measured";
  text: string;
  coverage: string | null;
};

export type ScorecardModelTelemetry = {
  total_runs: number;
  known_token_runs: number;
  known_cost_runs: number;
  tokens_in: number | null;
  tokens_out: number | null;
  cost_micro: number | null;
};

const SCORECARD_WINDOW_LABELS: Record<ScorecardWindow, string> = {
  "24h": "24 часа",
  "7d": "7 дней",
  "30d": "30 дней",
  all: "Всё время",
};

export function scorecardWindowLabel(w: ScorecardWindow): string {
  return SCORECARD_WINDOW_LABELS[w];
}

export function parseScorecardWindow(
  raw: string | null | undefined,
): ScorecardWindow {
  if (raw && (SCORECARD_WINDOWS as readonly string[]).includes(raw)) {
    return raw as ScorecardWindow;
  }
  return "7d";
}

export function formatScorecardRate(rate: number | null): string {
  if (rate === null || !Number.isFinite(rate)) return "—";
  return `${(rate * 100).toFixed(1)}%`;
}

export function formatCompactCount(n: number): string {
  const abs = Math.abs(n);
  if (abs >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (abs >= 1_000) return `${(n / 1_000).toFixed(1)}k`;
  return String(n);
}

export function formatScorecardCost(
  costMicro: number | null,
  knownCostRuns: number,
  totalRuns: number,
): ScorecardTelemetryView {
  if (knownCostRuns <= 0 || costMicro === null) {
    return {
      status: "unmetered",
      text: "unmetered subscription",
      coverage: null,
    };
  }
  const usd = costMicro / 1_000_000;
  const amount =
    costMicro === 0
      ? "$0.00"
      : Math.abs(costMicro) < 10_000
        ? `$${usd.toFixed(4)}`
        : `$${usd.toFixed(2)}`;
  if (knownCostRuns < totalRuns) {
    const coverage = `${knownCostRuns}/${totalRuns}`;
    return {
      status: "partial",
      text: `${amount} (partial ${coverage})`,
      coverage,
    };
  }
  return {
    status: "measured",
    text: amount,
    coverage: null,
  };
}

export function formatScorecardTokens(
  tokensIn: number | null,
  tokensOut: number | null,
  knownTokenRuns: number,
  totalRuns: number,
): ScorecardTelemetryView {
  if (knownTokenRuns <= 0 || tokensIn === null || tokensOut === null) {
    return {
      status: "unmetered",
      text: "unmetered",
      coverage: null,
    };
  }
  const base = `${formatCompactCount(tokensIn)} in / ${formatCompactCount(tokensOut)} out`;
  if (knownTokenRuns < totalRuns) {
    const coverage = `${knownTokenRuns}/${totalRuns}`;
    return {
      status: "partial",
      text: `${base} (partial ${coverage})`,
      coverage,
    };
  }
  return {
    status: "measured",
    text: base,
    coverage: null,
  };
}

export function aggregateModelTelemetry(
  row: ScorecardModelRow,
): ScorecardModelTelemetry {
  const buckets = [row.worker, row.critic, row.spec_critic, row.arbiter];
  let total_runs = 0;
  let known_token_runs = 0;
  let known_cost_runs = 0;
  let sumIn = 0;
  let sumOut = 0;
  let sumCost = 0;
  for (const b of buckets) {
    total_runs += b.total_runs;
    known_token_runs += b.known_token_runs;
    known_cost_runs += b.known_cost_runs;
    if (b.known_token_runs > 0 && b.tokens_in !== null && b.tokens_out !== null) {
      sumIn += b.tokens_in;
      sumOut += b.tokens_out;
    }
    if (b.known_cost_runs > 0 && b.cost_micro !== null) {
      sumCost += b.cost_micro;
    }
  }
  return {
    total_runs,
    known_token_runs,
    known_cost_runs,
    tokens_in: known_token_runs > 0 ? sumIn : null,
    tokens_out: known_token_runs > 0 ? sumOut : null,
    cost_micro: known_cost_runs > 0 ? sumCost : null,
  };
}
