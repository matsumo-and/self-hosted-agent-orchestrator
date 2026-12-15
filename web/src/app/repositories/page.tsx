"use client";

import { useState } from "react";
import { api, patch, post, type Repository } from "@/lib/api";
import { useResource } from "@/lib/hooks";

export default function RepositoriesPage() {
  const { data, error, reload } = useResource<{ repositories: Repository[] }>("/repositories");
  const [path, setPath] = useState("");
  const [name, setName] = useState("");
  const [formError, setFormError] = useState("");
  const [busy, setBusy] = useState(false);

  async function add(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setFormError("");
    try {
      await post("/repositories", { local_path: path.trim(), name: name.trim() || undefined });
      setPath("");
      setName("");
      reload();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="space-y-6">
      <h1 className="text-lg font-semibold">リポジトリ</h1>

      <form onSubmit={add} className="space-y-3 rounded border border-zinc-200 p-3 dark:border-zinc-800">
        <h2 className="text-sm font-semibold">登録</h2>
        <label className="block space-y-1">
          <span className="text-sm">ローカルパス（git リポジトリのルート、許可ディレクトリ配下）</span>
          <input
            className="field font-mono"
            value={path}
            onChange={(e) => setPath(e.target.value)}
            placeholder="/Users/you/src/myrepo"
            required
          />
        </label>
        <label className="block space-y-1">
          <span className="text-sm">表示名（省略時はディレクトリ名）</span>
          <input className="field" value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        {formError && <p className="text-sm text-red-600">{formError}</p>}
        <button type="submit" className="btn-primary" disabled={busy || !path.trim()}>
          登録
        </button>
      </form>

      {error && <p className="text-sm text-red-600">読み込みに失敗しました: {error.message}</p>}
      <ul className="space-y-3">
        {data?.repositories.map((r) => (
          <RepoItem key={r.id} repo={r} onChange={reload} />
        ))}
      </ul>
    </div>
  );
}

function RepoItem({ repo, onChange }: { repo: Repository; onChange: () => void }) {
  const [editing, setEditing] = useState(false);
  const [branch, setBranch] = useState(repo.default_branch);
  const [error, setError] = useState("");

  async function save() {
    setError("");
    try {
      await patch(`/repositories/${repo.id}`, { default_branch: branch.trim() });
      setEditing(false);
      onChange();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  async function remove() {
    if (!confirm(`${repo.name} の登録を解除しますか？（ファイルは削除されません）`)) return;
    setError("");
    try {
      await api(`/repositories/${repo.id}`, { method: "DELETE" });
      onChange();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  return (
    <li className="space-y-2 rounded border border-zinc-200 p-3 dark:border-zinc-800">
      <div className="flex flex-wrap items-baseline gap-2">
        <span className="font-medium">{repo.name}</span>
        <span className="font-mono text-xs break-all text-zinc-500">{repo.local_path}</span>
      </div>
      {repo.remote_url && <div className="font-mono text-xs break-all text-zinc-500">{repo.remote_url}</div>}
      {editing ? (
        <div className="flex flex-wrap items-center gap-2">
          <input
            aria-label="デフォルトブランチ"
            className="field w-auto py-1 font-mono text-sm"
            value={branch}
            onChange={(e) => setBranch(e.target.value)}
          />
          <button className="btn-primary py-1" onClick={save}>
            保存
          </button>
          <button
            className="btn-secondary py-1"
            onClick={() => {
              setBranch(repo.default_branch);
              setEditing(false);
            }}
          >
            取消
          </button>
        </div>
      ) : (
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span>
            デフォルトブランチ: <span className="font-mono">{repo.default_branch}</span>
          </span>
          <button className="btn-secondary ml-auto py-1" onClick={() => setEditing(true)}>
            編集
          </button>
          <button className="btn-danger py-1" onClick={remove}>
            解除
          </button>
        </div>
      )}
      {error && <p className="text-sm text-red-600">{error}</p>}
    </li>
  );
}
