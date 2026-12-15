"use client";

import Link from "next/link";
import { useCallback, useEffect, useRef, useState } from "react";
import { StateBadge } from "@/components/StateBadge";
import { api, EXEC_STATUSES, type ExecutionSummary } from "@/lib/api";
import { formatDuration, formatTime, usd } from "@/lib/format";
import { useResource, useTaskEvents } from "@/lib/hooks";

type Page = { executions: ExecutionSummary[]; next_cursor: string };

const statusColor: Record<string, string> = {
  running: "text-sky-600",
  succeeded: "text-green-600",
  failed: "text-red-600",
  killed: "text-amber-600",
  orphaned: "text-amber-600",
};

export default function ExecutionsPage() {
  const [status, setStatus] = useState("");
  const path = `/executions?limit=50${status ? `&status=${status}` : ""}`;
  const { data, error, reload } = useResource<Page>(path);
  // Older pages loaded with "さらに表示". They survive refetches of the first
  // page (which only refresh the newest entries); a changed filter drops them.
  const [more, setMore] = useState<{ path: string; items: ExecutionSummary[]; next: string } | null>(null);
  const [loading, setLoading] = useState(false);
  const [moreError, setMoreError] = useState<string | null>(null);

  const extra = more && more.path === path ? more : null;
  const first = data?.executions ?? [];
  const firstIds = new Set(first.map((e) => e.id));
  // The first page wins for entries it also contains (it is the fresher copy).
  const items = [...first, ...(extra?.items ?? []).filter((e) => !firstIds.has(e.id))];
  const next = extra ? extra.next : (data?.next_cursor ?? "");

  // Executions start and finish with task changes. Refetch the first page,
  // coalescing bursts of events into one request.
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const onTask = useCallback(() => {
    if (timer.current) return;
    timer.current = setTimeout(() => {
      timer.current = null;
      reload();
    }, 1000);
  }, [reload]);
  useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
      timer.current = null;
    },
    [],
  );
  useTaskEvents(onTask, reload);

  async function loadMore() {
    if (!next) return;
    const base = path;
    setLoading(true);
    setMoreError(null);
    try {
      const page = await api<Page>(`${base}&cursor=${encodeURIComponent(next)}`);
      setMore((prev) => {
        const kept = prev && prev.path === base ? prev.items : [];
        return { path: base, items: [...kept, ...page.executions], next: page.next_cursor };
      });
    } catch (e) {
      setMoreError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h1 className="text-lg font-semibold">実行履歴</h1>
        <select
          aria-label="結果で絞り込み"
          className="field ml-auto w-auto py-1 text-sm"
          value={status}
          onChange={(e) => setStatus(e.target.value)}
        >
          <option value="">すべて</option>
          {EXEC_STATUSES.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </select>
        <button className="btn-secondary py-1" onClick={reload}>
          更新
        </button>
      </div>

      {error && <p className="text-sm text-red-600">読み込みに失敗しました: {error.message}</p>}
      {data && items.length === 0 && <p className="py-8 text-center text-sm text-zinc-500">実行はまだありません。</p>}

      {items.length > 0 && (
        <ul className="divide-y divide-zinc-200 rounded border border-zinc-200 dark:divide-zinc-800 dark:border-zinc-800">
          {items.map((e) => (
            <li key={e.id}>
              <Link href={`/tasks/${e.task_id}`} className="block px-3 py-2 hover:bg-zinc-50 dark:hover:bg-zinc-900">
                <div className="flex items-start gap-2">
                  <StateBadge state={e.task_state} />
                  <span className="min-w-0 flex-1 truncate text-sm font-medium">{e.task_title}</span>
                  <span className={`text-xs font-medium ${statusColor[e.status] ?? ""}`}>{e.status}</span>
                </div>
                <div className="mt-1 flex flex-wrap gap-x-3 text-xs text-zinc-500">
                  <span className="font-mono">
                    #{e.attempt} {e.phase}
                  </span>
                  <span>{formatTime(e.started_at)}</span>
                  <span>{formatDuration(e.started_at, e.finished_at ?? null)}</span>
                  {e.exit_code != null && <span>exit {e.exit_code}</span>}
                  {e.cost_usd != null && <span>{usd(e.cost_usd)}</span>}
                </div>
                {e.error_message && <p className="mt-1 truncate text-xs text-red-600">{e.error_message}</p>}
              </Link>
            </li>
          ))}
        </ul>
      )}

      {moreError && <p className="text-sm text-red-600">追加の読み込みに失敗しました: {moreError}</p>}
      {next && (
        <div className="text-center">
          <button className="btn-secondary py-1" onClick={loadMore} disabled={loading}>
            {loading ? "読み込み中…" : "さらに表示"}
          </button>
        </div>
      )}
    </div>
  );
}
