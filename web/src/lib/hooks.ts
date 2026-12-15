"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { api, newerTask, type LogEntry, type Task } from "./api";

/** Fetches a resource and exposes a reload function. */
export function useResource<T>(path: string | null, merge?: (prev: T | null, next: T) => T) {
  const mergeRef = useRef(merge);
  useEffect(() => {
    mergeRef.current = merge;
  });
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<Error | null>(null);
  const [version, setVersion] = useState(0);
  const reload = useCallback(() => setVersion((v) => v + 1), []);

  useEffect(() => {
    if (!path) return;
    let cancelled = false;
    api<T>(path)
      .then((d) => {
        if (cancelled) return;
        const m = mergeRef.current;
        setData((prev) => (m ? m(prev, d) : d));
        setError(null);
      })
      .catch((e: Error) => {
        if (!cancelled) setError(e);
      });
    return () => {
      cancelled = true;
    };
  }, [path, version]);

  return { data, error, reload, setData };
}

const LIST_REFRESH_MS = 30_000;

/**
 * Subscribes to task changes for list views. Notifications on the global
 * stream can be dropped under load, so onResync is also called on every
 * (re)connect and periodically to refetch the list.
 */
export function useTaskEvents(onTask: (t: Task) => void, onResync: () => void) {
  const cb = useRef({ onTask, onResync });
  useEffect(() => {
    cb.current = { onTask, onResync };
  });
  useEffect(() => {
    const es = new EventSource("/api/stream");
    // Resync on every (re)connect: events before subscribing or while
    // disconnected are not replayed on this stream.
    es.onopen = () => cb.current.onResync();
    es.addEventListener("task", (e) => cb.current.onTask(JSON.parse((e as MessageEvent).data)));
    const timer = setInterval(() => cb.current.onResync(), LIST_REFRESH_MS);
    return () => {
      es.close();
      clearInterval(timer);
    };
  }, []);
}

const MAX_LOGS = 5000;
const MAX_BACKOFF_MS = 30_000;

/**
 * Streams a task's state and logs. The last delivered log id is kept across
 * reconnects (and across the effect re-running when Next re-shows a hidden
 * route), and every new connection resumes with after_id, so lines are neither
 * lost nor duplicated. The browser retries network errors itself; when the
 * stream is closed for good (e.g. a 502 while the API restarts) it is
 * recreated with backoff.
 */
export function useTaskStream(id: string) {
  const [task, setTask] = useState<Task | null>(null);
  const [logs, setLogs] = useState<LogEntry[]>([]);
  const [connected, setConnected] = useState(false);
  const [notFound, setNotFound] = useState(false);
  const lastLogId = useRef(0);

  useEffect(() => {
    const path = `/tasks/${encodeURIComponent(id)}`;
    let es: EventSource | null = null;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let disposed = false;
    let delay = 1000;

    const retry = () => {
      if (disposed) return;
      timer = setTimeout(connect, delay);
      delay = Math.min(delay * 2, MAX_BACKOFF_MS);
    };

    function connect() {
      if (disposed) return;
      es = new EventSource(`/api${path}/stream?after_id=${lastLogId.current}`);
      es.onopen = () => {
        setConnected(true);
        delay = 1000;
      };
      es.onerror = () => {
        setConnected(false);
        if (!es || es.readyState !== EventSource.CLOSED) return; // the browser is retrying
        es.close();
        // EventSource exposes no status code; ask the API why.
        api<Task>(path).then(retry, (e) => {
          if (e?.status === 404) setNotFound(true);
          else if (e?.status !== 401) retry(); // 401 redirects to /login
        });
      };
      es.addEventListener("state", (e) => {
        const next: Task = JSON.parse((e as MessageEvent).data);
        setTask((prev) => newerTask(prev, next));
      });
      es.addEventListener("log", (e) => {
        const entry: LogEntry = JSON.parse((e as MessageEvent).data);
        if (entry.id <= lastLogId.current) return;
        lastLogId.current = entry.id;
        setLogs((prev) => {
          const next = [...prev, entry];
          return next.length > MAX_LOGS ? next.slice(next.length - MAX_LOGS) : next;
        });
      });
    }

    connect();
    return () => {
      disposed = true;
      clearTimeout(timer);
      es?.close();
    };
  }, [id]);

  return { task, setTask, logs, connected, notFound };
}
