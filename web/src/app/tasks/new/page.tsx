"use client";

import Link from "next/link";
import { useRouter } from "next/navigation";
import { useState } from "react";
import { post, type Repository, type SystemInfo, type Task } from "@/lib/api";
import { useResource } from "@/lib/hooks";

export default function NewTaskPage() {
  const router = useRouter();
  const { data: repos } = useResource<{ repositories: Repository[] }>("/repositories");
  const { data: sys } = useResource<SystemInfo>("/system");

  const [repoId, setRepoId] = useState("");
  const [title, setTitle] = useState("");
  const [instruction, setInstruction] = useState("");
  const [baseBranch, setBaseBranch] = useState("");
  const [priority, setPriority] = useState(0);
  const [timeoutMin, setTimeoutMin] = useState("");
  const [budget, setBudget] = useState("");
  // null = follow the server default until the user touches the checkbox.
  const [research, setResearch] = useState<boolean | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const repositories = repos?.repositories ?? [];
  const selectedRepo = repoId || repositories[0]?.id || "";

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      const t = await post<Task>("/tasks", {
        repository_id: selectedRepo,
        title: title.trim(),
        instruction: instruction.trim(),
        base_branch: baseBranch.trim() || undefined,
        priority,
        timeout_sec: timeoutMin ? Math.round(Number(timeoutMin) * 60) : undefined,
        budget_usd: budget ? Number(budget) : undefined,
        research: research ?? undefined,
      });
      // The page stays mounted (hidden) after navigation; reset it for next time.
      setTitle("");
      setInstruction("");
      setBaseBranch("");
      setPriority(0);
      setTimeoutMin("");
      setBudget("");
      setResearch(null);
      setBusy(false);
      router.push(`/tasks/${t.id}`);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  }

  if (repos && repositories.length === 0) {
    return (
      <p className="py-8 text-center text-sm text-zinc-500">
        先に{" "}
        <Link className="underline" href="/repositories">
          リポジトリを登録
        </Link>{" "}
        してください。
      </p>
    );
  }

  return (
    <form onSubmit={submit} className="space-y-4">
      <h1 className="text-lg font-semibold">新規タスク</h1>

      <label className="block space-y-1">
        <span className="text-sm">リポジトリ</span>
        <select className="field" value={selectedRepo} onChange={(e) => setRepoId(e.target.value)} required>
          {repositories.map((r) => (
            <option key={r.id} value={r.id}>
              {r.name} ({r.local_path})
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
          className="field min-h-48 font-mono text-sm"
          value={instruction}
          onChange={(e) => setInstruction(e.target.value)}
          maxLength={20000}
          required
        />
      </label>

      <label className="flex items-start gap-2 text-sm">
        <input
          type="checkbox"
          className="mt-1"
          checked={research ?? sys?.defaults.research ?? true}
          onChange={(e) => setResearch(e.target.checked)}
        />
        <span>
          先に調査して計画を立てる
          <span className="block text-xs text-zinc-500">
            読み取り専用の plan モードで調査 → 同じセッションで実装。小さな修正なら外すと速く安く済みます。
          </span>
        </span>
      </label>

      <details className="rounded border border-zinc-200 p-3 dark:border-zinc-800">
        <summary className="cursor-pointer text-sm">詳細設定</summary>
        <div className="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-2">
          <label className="block space-y-1">
            <span className="text-sm">ベースブランチ</span>
            <input
              className="field"
              value={baseBranch}
              onChange={(e) => setBaseBranch(e.target.value)}
              placeholder={repositories.find((r) => r.id === selectedRepo)?.default_branch ?? "main"}
            />
          </label>
          <label className="block space-y-1">
            <span className="text-sm">優先度 (-100〜100)</span>
            <input
              type="number"
              className="field"
              min={-100}
              max={100}
              value={priority}
              onChange={(e) => setPriority(Number(e.target.value))}
            />
          </label>
          <label className="block space-y-1">
            <span className="text-sm">タイムアウト（分）</span>
            <input
              type="number"
              className="field"
              min={1}
              max={1440}
              value={timeoutMin}
              onChange={(e) => setTimeoutMin(e.target.value)}
              placeholder={sys ? String(sys.defaults.timeout_sec / 60) : ""}
            />
          </label>
          <label className="block space-y-1">
            <span className="text-sm">予算（USD・目安）</span>
            <input
              type="number"
              className="field"
              min={0.01}
              max={100}
              step={0.01}
              value={budget}
              onChange={(e) => setBudget(e.target.value)}
              placeholder={sys ? String(sys.defaults.budget_usd) : ""}
            />
          </label>
        </div>
        <p className="mt-2 text-xs text-zinc-500">
          予算は Claude Code の --max-budget-usd に渡されますが、ターン終了後に判定されるため超過することがあります。
        </p>
      </details>

      {error && <p className="text-sm text-red-600">{error}</p>}
      <button type="submit" className="btn-primary w-full sm:w-auto" disabled={busy || !selectedRepo}>
        投入
      </button>
    </form>
  );
}
