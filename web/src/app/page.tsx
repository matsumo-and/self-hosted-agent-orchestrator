"use client";

import Link from "next/link";
import { useCallback, useMemo, useState } from "react";
import { StateBadge } from "@/components/StateBadge";
import { ALL_STATES, newerTask, put, type Repository, type SystemInfo, type Task, type TaskState } from "@/lib/api";
import { formatDuration, formatTime, usd } from "@/lib/format";
import { useResource, useTaskEvents } from "@/lib/hooks";

// A refetch can return snapshots older than what SSE already applied.
function keepNewer(prev: { tasks: Task[] } | null, next: { tasks: Task[] }) {
  if (!prev) return next;
  const seen = new Map(prev.tasks.map((t) => [t.id, t]));
  return { ...next, tasks: next.tasks.map((t) => newerTask(seen.get(t.id) ?? null, t)) };
}

export default function TaskListPage() {
  const [filter, setFilter] = useState<TaskState | "">("");
  const path = filter ? `/tasks?limit=100&state=${filter}` : "/tasks?limit=100";
  const { data, error, setData, reload } = useResource<{ tasks: Task[] }>(path, keepNewer);
  const { data: repos } = useResource<{ repositories: Repository[] }>("/repositories");
  const { data: sys, reload: reloadSys } = useResource<SystemInfo>("/system");

  const repoName = useMemo(() => {
    const m = new Map<string, string>();
    repos?.repositories.forEach((r) => m.set(r.id, r.name));
    return m;
  }, [repos]);

  const onTask = useCallback(
    (t: Task) => {
      reloadSys();
      setData((prev) => {
        if (!prev) return prev;
        const i = prev.tasks.findIndex((x) => x.id === t.id);
        const matches = !filter || t.state === filter;
        if (i >= 0) {
          if (prev.tasks[i].version > t.version) return prev; // stale, out-of-order event
          const tasks = [...prev.tasks];
          if (matches) tasks[i] = t;
          else tasks.splice(i, 1);
          return { tasks };
        }
        return matches ? { tasks: [t, ...prev.tasks] } : prev;
      });
    },
    [filter, setData, reloadSys],
  );
  const resync = useCallback(() => {
    reload();
    reloadSys();
  }, [reload, reloadSys]);
  useTaskEvents(onTask, resync);

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h1 className="text-lg font-semibold">タスク</h1>
        {sys && <WorkerLimit workers={sys.workers} onChange={reloadSys} />}
        <select
          aria-label="状態で絞り込み"
          className="field ml-auto w-auto py-1 text-sm"
          value={filter}
          onChange={(e) => setFilter(e.target.value as TaskState | "")}
        >
          <option value="">すべて</option>
          {ALL_STATES.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </select>
        <button className="btn-secondary py-1" onClick={reload}>
          更新
        </button>
        <Link href="/tasks/new" className="btn-primary py-1">
          新規タスク
        </Link>
      </div>

      {error && <p className="text-sm text-red-600">読み込みに失敗しました: {error.message}</p>}
      {data && data.tasks.length === 0 && (
        <p className="py-8 text-center text-sm text-zinc-500">
          タスクはまだありません。
          {repos?.repositories.length === 0 && (
            <>
              まず{" "}
              <Link className="underline" href="/repositories">
                リポジトリを登録
              </Link>{" "}
              してください。
            </>
          )}
        </p>
      )}

      {data && data.tasks.length > 0 && (
        <ul className="divide-y divide-zinc-200 rounded border border-zinc-200 dark:divide-zinc-800 dark:border-zinc-800">
          {data.tasks.map((t) => (
            <li key={t.id}>
              <Link href={`/tasks/${t.id}`} className="block px-3 py-3 hover:bg-zinc-50 dark:hover:bg-zinc-900">
                <div className="flex items-start gap-2">
                  <StateBadge state={t.state} />
                  <span className="min-w-0 flex-1 truncate font-medium">{t.title}</span>
                </div>
                <div className="mt-1 flex flex-wrap gap-x-3 text-xs text-zinc-500">
                  <span>{repoName.get(t.repository_id) ?? t.repository_id}</span>
                  <span>{formatTime(t.created_at)}</span>
                  {t.started_at && <span>{formatDuration(t.started_at, t.finished_at)}</span>}
                  {t.cost_usd > 0 && <span>{usd(t.cost_usd)}</span>}
                  {t.attempt > 1 && <span>attempt {t.attempt}</span>}
                  {t.error && <span className="text-red-600">{t.error.code}</span>}
                </div>
              </Link>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// WorkerLimit shows running/max and lets the user change the concurrency limit.
// Lowering it does not stop running tasks.
function WorkerLimit({ workers, onChange }: { workers: SystemInfo["workers"]; onChange: () => void }) {
  const [error, setError] = useState("");
  async function change(max: number) {
    setError("");
    try {
      await put("/system/workers", { max });
      onChange();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }
  return (
    <span className="flex items-center gap-1 text-xs text-zinc-500">
      Worker {workers.running}/
      <select
        aria-label="同時実行数"
        title="同時に実行するタスクの上限（下げても実行中のタスクは止まりません）"
        className="rounded border border-zinc-300 bg-transparent px-1 py-0.5 dark:border-zinc-700"
        value={workers.max}
        onChange={(e) => change(Number(e.target.value))}
      >
        {Array.from({ length: workers.limit }, (_, i) => i + 1).map((n) => (
          <option key={n} value={n}>
            {n}
          </option>
        ))}
      </select>
      {error && <span className="text-red-600">{error}</span>}
    </span>
  );
}
