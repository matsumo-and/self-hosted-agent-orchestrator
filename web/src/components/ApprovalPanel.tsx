"use client";

import { useState } from "react";
import { post, type Task } from "@/lib/api";
import { useResource } from "@/lib/hooks";

interface DiffResponse {
  base: string;
  commit_sha: string;
  diff: string;
  truncated: boolean;
}

// ApprovalPanel shows the committed changes of a task in WAITING_APPROVAL and
// lets the user approve (push / PR / completion) or reject them.
export function ApprovalPanel({ task, onDecided }: { task: Task; onDecided: (t: Task) => void }) {
  const id = encodeURIComponent(task.id);
  // Keyed by commit: a new commit after a changed approval loads a new diff.
  const { data, error: loadError } = useResource<DiffResponse>(`/tasks/${id}/diff?c=${task.commit_sha}`);
  const [comment, setComment] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function decide(action: "approve" | "reject") {
    if (action === "reject" && !confirm("却下しますか？（タスクは FAILED になり、worktree は残ります）")) return;
    setBusy(true);
    setError("");
    try {
      onDecided(await post<Task>(`/tasks/${id}/${action}`, { comment: comment.trim() }));
      setComment("");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="space-y-2 rounded border border-amber-300 bg-amber-50 p-3 text-sm dark:border-amber-800 dark:bg-amber-950">
      <h2 className="font-semibold">承認待ち</h2>
      <p className="text-xs text-zinc-600 dark:text-zinc-400">
        コミット <span className="font-mono">{task.commit_sha.slice(0, 12)}</span> の内容を確認してください。承認すると push・PR
        作成（有効な場合）を行って完了します。承認後に worktree が変わっていた場合は、もう一度承認が必要です。
      </p>
      {loadError && <p className="text-red-600">差分を取得できませんでした: {loadError.message}</p>}
      {data && (
        <>
          <pre className="max-h-[32rem] overflow-auto rounded bg-white p-2 font-mono text-xs whitespace-pre dark:bg-zinc-900">
            {data.diff || "（差分なし）"}
          </pre>
          {data.truncated && <p className="text-xs text-zinc-500">差分が大きいため途中までを表示しています。</p>}
        </>
      )}
      <label className="block space-y-1">
        <span className="text-xs">コメント（任意。承認・却下の記録に残ります）</span>
        <textarea
          className="field min-h-16 text-sm"
          maxLength={4000}
          value={comment}
          onChange={(e) => setComment(e.target.value)}
        />
      </label>
      <div className="flex gap-2">
        <button className="btn-primary" disabled={busy} onClick={() => decide("approve")}>
          承認
        </button>
        <button className="btn-danger" disabled={busy} onClick={() => decide("reject")}>
          却下
        </button>
      </div>
      {error && <p className="text-red-600">{error}</p>}
    </section>
  );
}
