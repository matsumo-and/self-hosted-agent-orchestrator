"use client";

import Link from "next/link";
import { useMemo, useState } from "react";
import { api, patch, post, type Repository, type Schedule } from "@/lib/api";
import { formatTime } from "@/lib/format";
import { useResource } from "@/lib/hooks";

const EXAMPLES = [
  ["0 3 * * *", "毎日 3:00"],
  ["0 9 * * 1-5", "平日 9:00"],
  ["0 */6 * * *", "6 時間ごと"],
  ["30 8 1 * *", "毎月 1 日 8:30"],
];

export default function SchedulesPage() {
  const { data, error, reload } = useResource<{ schedules: Schedule[] }>("/schedules");
  const { data: repos } = useResource<{ repositories: Repository[] }>("/repositories");
  const repoName = useMemo(() => new Map(repos?.repositories.map((r) => [r.id, r.name]) ?? []), [repos]);

  const [repoId, setRepoId] = useState("");
  const [title, setTitle] = useState("");
  const [instruction, setInstruction] = useState("");
  const [cron, setCron] = useState("0 3 * * *");
  const [formError, setFormError] = useState("");
  const [busy, setBusy] = useState(false);
  const selectedRepo = repoId || repos?.repositories[0]?.id || "";

  async function add(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setFormError("");
    try {
      await post("/schedules", { repository_id: selectedRepo, title: title.trim(), instruction: instruction.trim(), cron });
      setTitle("");
      setInstruction("");
      reload();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="space-y-6">
      <h1 className="text-lg font-semibold">定期実行</h1>

      <form onSubmit={add} className="space-y-3 rounded border border-zinc-200 p-3 dark:border-zinc-800">
        <h2 className="text-sm font-semibold">追加</h2>
        <label className="block space-y-1">
          <span className="text-sm">リポジトリ</span>
          <select className="field" value={selectedRepo} onChange={(e) => setRepoId(e.target.value)} required>
            {repos?.repositories.map((r) => (
              <option key={r.id} value={r.id}>
                {r.name}
              </option>
            ))}
          </select>
        </label>
        <label className="block space-y-1">
          <span className="text-sm">タイトル</span>
          <input className="field" value={title} onChange={(e) => setTitle(e.target.value)} maxLength={200} required />
        </label>
        <label className="block space-y-1">
          <span className="text-sm">指示</span>
          <textarea
            className="field min-h-24"
            value={instruction}
            onChange={(e) => setInstruction(e.target.value)}
            required
          />
        </label>
        <label className="block space-y-1">
          <span className="text-sm">cron（分 時 日 月 曜日。この Mac のローカル時刻）</span>
          <input className="field font-mono" value={cron} onChange={(e) => setCron(e.target.value)} required />
          <span className="flex flex-wrap gap-2 text-xs text-zinc-500">
            {EXAMPLES.map(([expr, label]) => (
              <button key={expr} type="button" className="underline" onClick={() => setCron(expr)}>
                {label}
              </button>
            ))}
          </span>
        </label>
        <p className="text-xs text-zinc-500">
          予算・タイムアウト・調査フェーズは新規タスクの既定値を使います。前回のタスクが終わっていなければその回は飛ばします。停止中に過ぎた回は実行しません。
        </p>
        {formError && <p className="text-sm text-red-600">{formError}</p>}
        <button type="submit" className="btn-primary" disabled={busy || !selectedRepo || !title.trim() || !instruction.trim()}>
          追加
        </button>
      </form>

      {error && <p className="text-sm text-red-600">読み込みに失敗しました: {error.message}</p>}
      <ul className="space-y-2">
        {data?.schedules.map((s) => (
          <ScheduleItem key={`${s.id}:${s.cron}`} schedule={s} repoName={repoName.get(s.repository_id) ?? s.repository_id} onChange={reload} />
        ))}
        {data && data.schedules.length === 0 && <li className="text-sm text-zinc-500">定期実行はありません。</li>}
      </ul>
    </div>
  );
}

function ScheduleItem({ schedule: s, repoName, onChange }: { schedule: Schedule; repoName: string; onChange: () => void }) {
  const [cron, setCron] = useState(s.cron);
  const [error, setError] = useState("");

  async function update(body: Partial<Schedule>) {
    setError("");
    try {
      await patch(`/schedules/${s.id}`, body);
      onChange();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  async function remove() {
    if (!confirm(`「${s.title}」を削除しますか？（作成済みのタスクは残ります）`)) return;
    try {
      await api(`/schedules/${s.id}`, { method: "DELETE" });
      onChange();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  return (
    <li className="space-y-2 rounded border border-zinc-200 p-3 text-sm dark:border-zinc-800">
      <div className="flex flex-wrap items-baseline gap-2">
        <span className="font-medium">{s.title}</span>
        <span className="text-xs text-zinc-500">{repoName}</span>
        <label className="ml-auto flex items-center gap-1 text-xs">
          <input type="checkbox" checked={s.enabled} onChange={(e) => update({ enabled: e.target.checked })} />
          有効
        </label>
      </div>
      <p className="line-clamp-2 whitespace-pre-wrap text-zinc-600 dark:text-zinc-400">{s.instruction}</p>
      <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-500">
        <input
          aria-label="cron"
          className="field w-40 py-0.5 font-mono text-xs"
          value={cron}
          onChange={(e) => setCron(e.target.value)}
        />
        {cron !== s.cron && (
          <button className="btn-secondary py-0.5 text-xs" onClick={() => update({ cron })}>
            保存
          </button>
        )}
        <span>次回: {s.next_run_at ? formatTime(s.next_run_at) : "—"}</span>
        <span>前回: {s.last_run_at ? formatTime(s.last_run_at) : "—"}</span>
        {s.last_task_id && (
          <Link className="underline" href={`/tasks/${s.last_task_id}`}>
            最後のタスク
          </Link>
        )}
        <button className="btn-danger ml-auto py-0.5 text-xs" onClick={remove}>
          削除
        </button>
      </div>
      {error && <p className="text-red-600">{error}</p>}
    </li>
  );
}
