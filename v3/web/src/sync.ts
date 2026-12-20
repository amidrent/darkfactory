import { useCallback, useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { apiURL, get, type Connection } from "./api";

// EventSource has no custom headers. Read keyed SSE via fetch instead of
// putting credentials in the URL.
async function keyedEvents(connection: Connection, signal: AbortSignal, changed: () => void) {
  const response = await get(connection, "events", signal);
  const reader = response.body?.pipeThrough(new TextDecoderStream()).getReader();
  if (!reader) return;
  let pending = "";
  while (!signal.aborted) {
    const { value, done } = await reader.read();
    if (done) return;
    const frames = (pending + value).split(/\r?\n\r?\n/);
    pending = frames.pop()!;
    if (frames.some((frame) => /^data:/m.test(frame))) changed();
  }
}

export function useSync(connection: Connection, enabled: boolean) {
  const client = useQueryClient();
  const refresh = useCallback(() => client.invalidateQueries(), [client]);
  const [offline, setOffline] = useState(!navigator.onLine);
  const [streaming, setStreaming] = useState(false);
  useEffect(() => {
    let source: EventSource | undefined;
    let controller: AbortController | undefined;
    let timer: number | undefined;
    function stop() {
      source?.close();
      controller?.abort();
      window.clearInterval(timer);
      setStreaming(false);
    }
    function start() {
      stop();
      if (!enabled || document.hidden || !navigator.onLine) return;
      // Mini App has no event endpoint. Poll until the stream actually delivers
      // data, and resume polling if it fails or closes.
      timer = window.setInterval(() => void refresh(), 30_000);
      if (connection.mini || !connection.mode) return;
      function changed() {
        window.clearInterval(timer);
        setStreaming(true);
        void refresh();
      }
      function disconnected() {
        stop();
        timer = window.setInterval(() => {
          void refresh();
          start();
        }, 30_000);
      }
      if (connection.mode === "live" && connection.headers.Authorization) {
        controller = new AbortController();
        const { signal } = controller;
        const ended = () => {
          if (!signal.aborted) disconnected();
        };
        void keyedEvents(connection, signal, changed).then(ended, ended);
      } else if (typeof EventSource !== "undefined") {
        source = new EventSource(apiURL(connection, "events"));
        source.onmessage = changed;
        source.onerror = disconnected;
      }
    }
    function resume() {
      setOffline(!navigator.onLine);
      if (navigator.onLine && !document.hidden) void refresh();
      start();
    }
    start();
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("offline", resume);
    window.addEventListener("online", resume);
    return () => {
      stop();
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("offline", resume);
      window.removeEventListener("online", resume);
    };
  }, [connection, enabled, refresh]);
  return { offline, streaming, refresh };
}
