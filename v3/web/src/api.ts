import type {
  ScorecardModelRow,
  ScorecardModelTelemetry,
  ScorecardReport as BaseReport,
  ScorecardWindow,
  State,
} from "./model";

// Old reports omit cache and charge. Neither can be inferred from input or cost.
type ExtraUsage = {
  known_cache_runs: number;
  known_charge_runs: number;
  cached_tokens: number | null;
  charge_micro: number | null;
};
export type Telemetry = ScorecardModelTelemetry & Partial<ExtraUsage>;
export type UsageGroup = Telemetry & {
  project: string;
  provider: string;
  family: string;
  model: string;
  kind?: string;
  unresolved_runs: number;
};
export type FinOpsBucket = Telemetry & { unresolved_runs: number; groups: UsageGroup[] };
export type FinOps = {
  code: FinOpsBucket;
  track: FinOpsBucket;
  combined: FinOpsBucket;
  series: (Telemetry & { at_ms: number })[];
};
export type QuotaPoint = {
  seat: string;
  at_ms: number;
  remaining: number | null;
  status: string;
};
export type Freshness = {
  as_of_ms: number;
  telemetry_as_of_ms: number | null;
  revision: number;
  stale: boolean;
  lost: number;
};

type ModelRow = ScorecardModelRow & {
  [K in "worker" | "critic" | "spec_critic" | "arbiter"]: Partial<ExtraUsage>;
};
type Summary = BaseReport["summary"] & Partial<ExtraUsage>;
// Demo has no quota feed. Live freshness refers to that global feed only.
export type ScorecardReport = Omit<
  BaseReport,
  "models" | "summary" | "summary_24h" | "summary_7d"
> &
  Partial<Freshness> & {
    project?: string;
    finops?: FinOps;
    quota_series?: QuotaPoint[] | null;
    models: ModelRow[];
    summary: Summary;
    summary_24h: Summary;
    summary_7d: Summary;
  };

const coverage = {
  tokens_in: "known_token_runs",
  tokens_out: "known_token_runs",
  cached_tokens: "known_cache_runs",
  cost_micro: "known_cost_runs",
  charge_micro: "known_charge_runs",
} as const;
export type Measure = keyof typeof coverage;

export function measurement(row: Telemetry, field: Measure) {
  const known = row[coverage[field]];
  const value = row[field];
  const total = row.total_runs;
  const valid =
    known != null &&
    Number.isSafeInteger(known) &&
    Number.isSafeInteger(total) &&
    known > 0 &&
    known <= total &&
    value != null &&
    Number.isSafeInteger(value) &&
    value >= 0;
  return { value: valid ? value : null, known, total };
}

export type Mode = "live" | "demo" | "";
export type Connection = {
  mini: boolean;
  mode: Mode;
  headers: Record<string, string>;
};

export class HttpError extends Error {
  readonly status: number;
  constructor(status: number) {
    super(`HTTP ${status}`);
    this.status = status;
  }
}
export const denied = (error: unknown) =>
  error instanceof HttpError && [401, 403].includes(error.status);

export function apiURL(
  { mini, mode }: Pick<Connection, "mini" | "mode">,
  path: string,
  at = 0,
  window?: ScorecardWindow,
  project?: string,
) {
  const query = new URLSearchParams();
  if (mode) query.set("mode", mode);
  if (at) query.set("at", new Date(at).toISOString());
  if (window) query.set("window", window);
  if (path === "scorecard" && project) query.set("project", project);
  return `${mini ? "/miniapp" : ""}/api/${path}${query.size ? `?${query}` : ""}`;
}

export async function get(
  connection: Connection,
  path: string,
  signal?: AbortSignal,
  at = 0,
  window?: ScorecardWindow,
  project?: string,
) {
  const res = await fetch(apiURL(connection, path, at, window, project), {
    credentials: "same-origin",
    redirect: "error",
    headers: connection.headers,
    signal,
  });
  if (!res.ok) throw new HttpError(res.status);
  return res;
}

export async function readState(
  connection: Connection,
  at: number,
  signal: AbortSignal,
): Promise<State> {
  return (await get(connection, "state", signal, at)).json();
}

export async function readScorecard(
  connection: Connection,
  at: number,
  window: ScorecardWindow,
  signal: AbortSignal,
  project = "",
): Promise<ScorecardReport> {
  const res = await get(connection, "scorecard", signal, at, window, project);
  const report: ScorecardReport = await res.json();
  // A pre-scope server must never silently substitute portfolio denominators.
  if (
    (report.project ?? "") !== project ||
    (report.window && report.window !== window) ||
    (at && report.at_ms != null && report.at_ms !== at)
  ) {
    throw new Error("Срез сводки не соответствует фильтру");
  }
  return report;
}

export async function downloadSnapshot(connection: Connection, at: number) {
  const res = await get(connection, "snapshot", undefined, at);
  const link = document.createElement("a");
  link.download = "darkfactory.html";
  link.href = URL.createObjectURL(await res.blob());
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 1000);
}
