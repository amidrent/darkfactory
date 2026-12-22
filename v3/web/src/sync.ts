import { useCallback, useEffect, useState } from "react";
import { useQueryClient, type Query } from "@tanstack/react-query";
import { denied, get, type Connection } from "./api";

// Use the same authenticated GET for both profiles. EventSource cannot send a
// loopback Authorization header or distinguish a 403 from a broken connection.
async function events(connection: Connection, signal: AbortSignal, changed: () => Promise<void>) {
  const response = await get(connection, "events", signal);
  if (!response.headers.get("content-type")?.startsWith("text/event-stream")) return;
  const reader = response.body?.pipeThrough(new TextDecoderStream()).getReader();
  if (!reader) return;
  let pending = "";
  let revision = 0;
  while (!signal.aborted) {
    const { value, done } = await reader.read();
    if (done || signal.aborted) return;
    const frames = (pending + value).split(/\r?\n\r?\n/);
    pending = frames.pop()!;
    if (pending.length > 65536) return;
    let dirty = false;
    for (const frame of frames) {
      const name = /^event: *(.*)$/m.exec(frame)?.[1];
      const data = /^data: *(.*)$/m.exec(frame)?.[1];
      if (!data) continue;
      if (!name && /^\d+$/.test(data)) dirty = true;
      if (name === "telemetry") {
        // This is a separate clock, not a Book sequence number.
        const next = JSON.parse(data)?.revision;
        if (Number.isSafeInteger(next) && next > revision) {
          revision = next;
          dirty = true;
        }
      }
    }
    if (dirty) await changed();
  }
}

const fallbackMs = 30_000;

export function useSync(connection: Connection, ready: boolean, at: number, reject: () => void) {
  const client = useQueryClient();
  const [offline, setOffline] = useState(!navigator.onLine);
  const [hidden, setHidden] = useState(document.hidden);
  const [streaming, setStreaming] = useState(false);
  // Never move a historical cut or refetch a static comparison on a live tick.
  const current = useCallback(
    ({ queryKey: [kind, cut, , , end] }: Query) =>
      (kind === "state" && (!at || !ready)) ||
      (kind === "history" && cut === at) ||
      (kind === "scorecard" && end === at),
    [at, ready],
  );
  const refresh = useCallback(async () => {
    if (navigator.onLine && !document.hidden) {
      await client.refetchQueries({ type: "active", predicate: current });
    }
  }, [client, current]);

  useEffect(() => {
    function resume() {
      setOffline(!navigator.onLine);
      setHidden(document.hidden);
      const paused = document.hidden || !navigator.onLine;
      // Invalidate before resuming writes. A successful read, not an online
      // event, restores authority. Disabled queries refetch on re-enable.
      if (paused) void client.cancelQueries();
      void client.invalidateQueries({
        predicate: current,
        refetchType: paused ? "none" : "active",
      });
    }
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("offline", resume);
    window.addEventListener("online", resume);
    return () => {
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("offline", resume);
      window.removeEventListener("online", resume);
    };
  }, [client, current]);

  useEffect(() => {
    if (at || offline || hidden) return;
    const active = { type: "active", predicate: current } as const;
    let controller: AbortController | undefined;
    let timer: number;
    function schedule() {
      window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        if (document.hidden || !navigator.onLine) return;
        // A quiet stream also needs a fresh cut when the meter stops sending.
        void client.refetchQueries(active, { cancelRefetch: false });
        if (!controller) connect();
        else schedule();
      }, fallbackMs);
    }
    function connect() {
      schedule();
      if (!ready || connection.mini || !connection.mode) return;
      controller = new AbortController();
      const { signal } = controller;
      async function changed() {
        if (signal.aborted || document.hidden || !navigator.onLine) return;
        setStreaming(true);
        schedule();
        // A read already in flight can predate this frame. Join it, then
        // fetch a fresh cut. Serial consumption avoids starving slow reads.
        await client.refetchQueries(
          { ...active, fetchStatus: "fetching" },
          { cancelRefetch: false },
        );
        if (!signal.aborted && !document.hidden && navigator.onLine) {
          await client.refetchQueries(active, { cancelRefetch: false });
        }
      }
      function ended(error?: unknown) {
        if (signal.aborted) return;
        controller?.abort();
        controller = undefined;
        setStreaming(false);
        if (denied(error)) reject();
        else schedule();
      }
      void events(connection, signal, changed).then(ended, ended);
    }
    connect();
    return () => {
      controller?.abort();
      window.clearTimeout(timer);
      setStreaming(false);
    };
  }, [client, connection, ready, current, at, offline, hidden, reject]);
  return { offline, hidden, streaming, refresh };
}
