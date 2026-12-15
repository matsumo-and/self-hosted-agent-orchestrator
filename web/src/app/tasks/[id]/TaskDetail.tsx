"use client";

import Link from "next/link";
import { useParams } from "next/navigation";
import { useEffect, useState } from "react";
import { ApprovalPanel } from "@/components/ApprovalPanel";
import { LogView } from "@/components/LogView";
import { StateBadge } from "@/components/StateBadge";
import {
  canCancel,
  canRetry,
  isActive,
  isHttpsUrl,
  isTerminal,
  newerTask,
  post,
  type Execution,
  type Repository,
  type Task,
} from "@/lib/api";
import { formatDuration, formatTime, usd } from "@/lib/format";
import { useResource, useTaskStream } from "@/lib/hooks";

export function TaskDetail() {
  const { id } = useParams<{ id: string }>();
  // Keyed so another task's page never reuses this one's stream state.
  return <TaskDetailView key={id} id={id} />;
}

function TaskDetailView({ id }: { id: string }) {
  const { task, setTask, logs, connected, notFound } = useTaskStream(id);
  const { data: execs, reload: reloadExecs } = useResource<{ executions: Execution[] }>(
    `/tasks/${encodeURIComponent(id)}/executions`,
  );
  const { data: repo } = useResource<Repository>(task ? `/repositories/${task.repository_id}` : null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [now, setNow] = useState(() => Date.now());

  // Refresh executions whenever the task state or attempt changes.
  const stateKey = task ? `${task.state}:${task.attempt}` : "";
  useEffect(() => {
    if (stateKey) reloadExecs();
  }, [stateKey, reloadExecs]);

  // Tick the elapsed-time display while running.
  const running = task ? isActive(task.state) : false;
  useEffect(() => {
    if (!running) return;
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, [running]);

  async function act(action: "cancel" | "retry" | "cleanup") {
    if (action === "cancel" && !confirm("このタスクをキャンセルしますか？")) return;
    if (action === "cleanup" && !confirm("worktree を削除しますか？（ブランチとコミットはリポジトリに残ります）")) return;
    setBusy(true);
    setError("");
    try {
      const next = await post<Task>(`/tasks/${encodeURIComponent(id)}/${action}`);
      setTask((prev) => newerTask(prev, next)); // SSE may already have delivered a newer state
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  if (notFound) {
    return (
      <p className="py-8 text-center text-sm text-zinc-500">
        タスクが見つかりません。<Link className="underline" href="/">一覧へ</Link>
      </p>
    );
  }
  if (!task) return <p className="text-sm text-zinc-500">読み込み中…</p>;

  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <div className="flex flex-wrap items-center gap-2">
          <StateBadge state={task.state} />
          {task.cancel_requested && isActive(task.state) && <span className="text-xs text-amber-600">キャンセル中…</span>}
          <span
            className={`ml-auto text-xs ${connected ? "text-emerald-600" : "text-zinc-400"}`}
            title="ライブ更新の接続状態"
          >
            ● {connected ? "live" : "offline"}
          </span>
        </div>
        <h1 className="text-lg font-semibold break-words">{task.title}</h1>
        <div className="flex flex-wrap gap-2">
          {canCancel(task.state) && (
            <button className="btn-danger" disabled={busy || task.cancel_requested} onClick={() => act("cancel")}>
              キャンセル
            </button>
          )}
          {canRetry(task.state) && (
            <button className="btn-secondary" disabled={busy} onClick={() => act("retry")}>
              リトライ
            </button>
          )}
          {isTerminal(task.state) && task.worktree_path && !task.worktree_removed_at && (
            <button className="btn-secondary" disabled={busy} onClick={() => act("cleanup")}>
              worktree を削除
            </button>
          )}
        </div>
        {error && <p className="text-sm text-red-600">{error}</p>}
      </div>

      {task.state === "WAITING_APPROVAL" && (
        <ApprovalPanel task={task} onDecided={(next) => setTask((prev) => newerTask(prev, next))} />
      )}

      {task.error && (
        <div className="rounded border border-red-200 bg-red-50 p-3 text-sm dark:border-red-900 dark:bg-red-950">
          <span className="font-mono font-semibold">{task.error.code}</span>: {task.error.message}
        </div>
      )}

      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
        <dt className="text-zinc-500">リポジトリ</dt>
        <dd className="break-all">{repo ? `${repo.name} (${repo.local_path})` : task.repository_id}</dd>
        <dt className="text-zinc-500">ブランチ</dt>
        <dd className="font-mono break-all">
          {task.branch || "-"} <span className="text-zinc-400">← {task.base_branch || repo?.default_branch}</span>
        </dd>
        {task.source === "github_issue" && task.source_ref && (
          <>
            <dt className="text-zinc-500">Issue</dt>
            <dd className="break-all">
              <a className="underline" href={issueUrl(task.source_ref)} target="_blank" rel="noopener noreferrer">
                {task.source_ref}
              </a>
            </dd>
          </>
        )}
        {task.source === "schedule" && (
          <>
            <dt className="text-zinc-500">作成元</dt>
            <dd>定期実行</dd>
          </>
        )}
        <dt className="text-zinc-500">Worktree</dt>
        <dd className="font-mono text-xs break-all">
          {task.worktree_path || "-"}
          {task.worktree_removed_at && <span className="ml-1 font-sans text-zinc-400">（削除済み）</span>}
        </dd>
        {task.commit_sha && (
          <>
            <dt className="text-zinc-500">コミット</dt>
            <dd className="font-mono text-xs">{task.commit_sha.slice(0, 12)}</dd>
          </>
        )}
        {task.pr_url && (
          <>
            <dt className="text-zinc-500">PR</dt>
            <dd className="break-all">
              {isHttpsUrl(task.pr_url) ? (
                <a className="underline" href={task.pr_url} target="_blank" rel="noopener noreferrer">
                  {task.pr_url}
                </a>
              ) : (
                <span className="font-mono text-xs">{task.pr_url}</span>
              )}
              <span className="ml-1 text-xs text-zinc-400">（draft・マージは手動）</span>
            </dd>
          </>
        )}
        <dt className="text-zinc-500">試行</dt>
        <dd>
          attempt {task.attempt}
          <span className="text-zinc-400"> · {task.research ? "調査 → 実装" : "実装のみ"}</span>
        </dd>
        <dt className="text-zinc-500">作成</dt>
        <dd>{formatTime(task.created_at)}</dd>
        <dt className="text-zinc-500">経過</dt>
        <dd>{formatDuration(task.started_at, task.finished_at, now)}</dd>
        <dt className="text-zinc-500">コスト</dt>
        <dd>
          {usd(task.cost_usd)} <span className="text-zinc-400">/ {usd(task.limits.budget_usd)}</span>
        </dd>
      </dl>

      {task.plan && (
        <details open className="rounded border border-sky-200 p-3 dark:border-sky-900">
          <summary className="cursor-pointer text-sm font-semibold">調査フェーズの計画</summary>
          <pre className="mt-2 text-sm break-words whitespace-pre-wrap">{task.plan}</pre>
        </details>
      )}

      <details className="rounded border border-zinc-200 p-3 dark:border-zinc-800">
        <summary className="cursor-pointer text-sm">指示</summary>
        <pre className="mt-2 text-sm break-words whitespace-pre-wrap">{task.instruction}</pre>
      </details>

      <section className="space-y-2">
        <h2 className="text-sm font-semibold">ログ</h2>
        {task.logs_purged_at && (
          <p className="text-xs text-zinc-500">
            {formatTime(task.logs_purged_at)}{" "}
            に保持期間を過ぎたログ（それまでの attempt の分）を削除しました。状態の履歴と実行記録は残っています。
          </p>
        )}
        <LogView logs={logs} />
      </section>

      {execs && execs.executions.length > 0 && (
        <section className="space-y-2">
          <h2 className="text-sm font-semibold">実行履歴</h2>
          <ul className="space-y-1 text-xs">
            {execs.executions.map((e) => (
              <li key={e.id} className="flex flex-wrap gap-x-3 rounded border border-zinc-200 px-2 py-1 dark:border-zinc-800">
                <span className="font-mono">#{e.attempt}</span>
                <span className="font-mono">{e.phase}</span>
                <span>{e.status}</span>
                <span>{formatTime(e.started_at)}</span>
                <span>{formatDuration(e.started_at, e.finished_at ?? null, now)}</span>
                {e.exit_code != null && <span>exit {e.exit_code}</span>}
                {e.cost_usd != null && <span>{usd(e.cost_usd)}</span>}
                {e.error_message && <span className="text-red-600">{e.error_message}</span>}
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}

/** "github.com/o/r#12" → https://github.com/o/r/issues/12 */
function issueUrl(ref: string): string {
  const [repo, num] = ref.split("#");
  return `https://${repo}/issues/${encodeURIComponent(num ?? "")}`;
}
