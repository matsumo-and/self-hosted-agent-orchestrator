"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { api, type LogEntry, type Task } from "./api";

/** Fetches a resource and exposes a reload function. */
export function useResource<T>(path: string | null) {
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
        setData(d);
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
    let opened = false;
    es.onopen = () => {
      if (opened) cb.current.onResync(); // reconnect: we may have missed events
      opened = true;
    };
    es.addEventListener("task", (e) => cb.current.onTask(JSON.parse((e as MessageEvent).data)));
    const timer = setInterval(() => cb.current.onResync(), LIST_REFRESH_MS);
    return () => {
      es.close();
      clearInterval(timer);
    };
  }, []);
}

const MAX_LOGS = 5000;

/**
 * Streams a task's state and logs. EventSource reconnects automatically and
 * sends Last-Event-ID; the server replays from the DB, so lines are not lost.
 */
export function useTaskStream(id: string) {
  const [task, setTask] = useState<Task | null>(null);
  const [logs, setLogs] = useState<LogEntry[]>([]);
  const [connected, setConnected] = useState(false);
  const [notFound, setNotFound] = useState(false);

  useEffect(() => {
    const seen = new Set<number>();
    const es = new EventSource(`/api/tasks/${encodeURIComponent(id)}/stream`);
    es.onopen = () => setConnected(true);
    es.onerror = () => {
      setConnected(false);
      // EventSource gives no status code; check whether the task exists / we are logged in.
      api<Task>(`/tasks/${encodeURIComponent(id)}`).catch((e) => {
        if (e?.status === 404) {
          setNotFound(true);
          es.close();
        }
      });
    };
    es.addEventListener("state", (e) => {
      const next: Task = JSON.parse((e as MessageEvent).data);
      setTask((prev) => (prev && prev.version > next.version ? prev : next));
    });
    es.addEventListener("log", (e) => {
      const entry: LogEntry = JSON.parse((e as MessageEvent).data);
      if (seen.has(entry.id)) return;
      seen.add(entry.id);
      setLogs((prev) => {
        const next = [...prev, entry];
        return next.length > MAX_LOGS ? next.slice(next.length - MAX_LOGS) : next;
      });
    });
    return () => es.close();
  }, [id]);

  return { task, setTask, logs, connected, notFound };
}
