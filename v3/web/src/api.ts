import type { ScorecardReport, ScorecardWindow, State } from "./model";

export type Mode = "live" | "demo" | "";
export type Connection = {
  mini: boolean;
  mode: Mode;
  headers: Record<string, string>;
};

export class HttpError extends Error {
  constructor(readonly status: number) {
    super(`HTTP ${status}`);
  }
}
export const denied = (error: unknown) =>
  error instanceof HttpError && [401, 403].includes(error.status);

export function apiURL(
  { mini, mode }: Pick<Connection, "mini" | "mode">,
  path: string,
  at = 0,
  window?: ScorecardWindow,
) {
  const query = new URLSearchParams();
  if (mode) query.set("mode", mode);
  if (at) query.set("at", new Date(at).toISOString());
  if (window) query.set("window", window);
  return `${mini ? "/miniapp" : ""}/api/${path}${query.size ? `?${query}` : ""}`;
}

export async function get(
  connection: Connection,
  path: string,
  signal?: AbortSignal,
  at = 0,
  window?: ScorecardWindow,
) {
  const res = await fetch(apiURL(connection, path, at, window), {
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
): Promise<ScorecardReport> {
  return (await get(connection, "scorecard", signal, at, window)).json();
}

export async function downloadSnapshot(connection: Connection, at: number) {
  const res = await get(connection, "snapshot", undefined, at);
  const link = document.createElement("a");
  link.download = "darkfactory.html";
  link.href = URL.createObjectURL(await res.blob());
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 1000);
}
