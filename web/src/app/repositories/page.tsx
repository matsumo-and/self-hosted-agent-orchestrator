"use client";

import { useState } from "react";
import { api, patch, post, type Repository, type SystemInfo } from "@/lib/api";
import { useResource } from "@/lib/hooks";

export default function RepositoriesPage() {
  const { data, error, reload } = useResource<{ repositories: Repository[] }>("/repositories");
  const { data: sys } = useResource<SystemInfo>("/system");
  const limit = sys?.workers.limit ?? 16;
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
          <RepoItem key={r.id} repo={r} limit={limit} onChange={reload} />
        ))}
      </ul>
    </div>
  );
}

function RepoItem({ repo, limit, onChange }: { repo: Repository; limit: number; onChange: () => void }) {
  const [editing, setEditing] = useState(false);
  const [branch, setBranch] = useState(repo.default_branch);
  const [setupCmd, setSetupCmd] = useState(repo.setup_command);
  const [verifyCmd, setVerifyCmd] = useState(repo.verify_command);
  const [createPR, setCreatePR] = useState(repo.create_pr);
  const [maxConcurrent, setMaxConcurrent] = useState(repo.max_concurrent);
  const [requireApproval, setRequireApproval] = useState(repo.require_approval);
  const [issueLabel, setIssueLabel] = useState(repo.issue_label);
  const [error, setError] = useState("");

  function reset() {
    setBranch(repo.default_branch);
    setSetupCmd(repo.setup_command);
    setVerifyCmd(repo.verify_command);
    setCreatePR(repo.create_pr);
    setMaxConcurrent(repo.max_concurrent);
    setRequireApproval(repo.require_approval);
    setIssueLabel(repo.issue_label);
  }

  async function save() {
    setError("");
    try {
      await patch(`/repositories/${repo.id}`, {
        default_branch: branch.trim(),
        setup_command: setupCmd.trim(),
        verify_command: verifyCmd.trim(),
        create_pr: createPR,
        max_concurrent: maxConcurrent,
        require_approval: requireApproval,
        issue_label: issueLabel.trim(),
      });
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
        <div className="space-y-2">
          <label className="block space-y-1">
            <span className="text-sm">デフォルトブランチ</span>
            <input
              className="field py-1 font-mono text-sm"
              value={branch}
              onChange={(e) => setBranch(e.target.value)}
            />
          </label>
          <label className="block space-y-1">
            <span className="text-sm">セットアップコマンド（worktree 作成直後に 1 回。例: pnpm install）</span>
            <input
              className="field py-1 font-mono text-sm"
              value={setupCmd}
              onChange={(e) => setSetupCmd(e.target.value)}
              placeholder="なし"
            />
          </label>
          <label className="block space-y-1">
            <span className="text-sm">検証コマンド（実装後に実行。失敗すると出力を Agent に渡して修正させる。例: make test lint）</span>
            <input
              className="field py-1 font-mono text-sm"
              value={verifyCmd}
              onChange={(e) => setVerifyCmd(e.target.value)}
              placeholder="なし（検証せずに完了）"
            />
          </label>
          <label className="flex items-start gap-2 text-sm">
            <input
              type="checkbox"
              className="mt-1"
              checked={createPR}
              disabled={!repo.remote_url}
              onChange={(e) => setCreatePR(e.target.checked)}
            />
            <span>
              完了時にブランチを origin へ push して draft PR を作成する
              <span className="block text-xs text-zinc-500">
                {repo.remote_url
                  ? "Orchestrator が gh CLI の認証で push・PR 作成します（Agent には権限なし）。マージは手動です。"
                  : "origin リモートがないため利用できません。"}
              </span>
            </span>
          </label>
          <label className="flex items-start gap-2 text-sm">
            <input
              type="checkbox"
              className="mt-1"
              checked={requireApproval}
              onChange={(e) => setRequireApproval(e.target.checked)}
            />
            <span>
              完了前に承認を必須にする
              <span className="block text-xs text-zinc-500">
                コミットした時点で「承認待ち」になり、差分を確認して承認するまで push・PR 作成・完了を行いません。
              </span>
            </span>
          </label>
          <label className="block space-y-1">
            <span className="text-sm">Issue から取り込むラベル（空欄で無効）</span>
            <input
              className="field w-48 py-1 text-sm"
              value={issueLabel}
              maxLength={50}
              onChange={(e) => setIssueLabel(e.target.value)}
              disabled={!repo.remote_url}
              placeholder="agent"
            />
            <span className="block text-xs text-zinc-500">
              このラベルが付いた open な Issue（作成者がリポジトリの書き込み権限を持つもの）を 2 分ごとに確認し、1 件につき 1 回タスクを作ります。設定した時点で既にラベルが付いている
              Issue もまとめて取り込みます（それぞれ既定の予算を使用）。Issue の本文は信頼できない入力として Agent に渡します。承認必須との併用を推奨します。github.com
              のリポジトリのみ対応。
            </span>
          </label>
          <label className="block space-y-1">
            <span className="text-sm">同時実行数の上限（このリポジトリのタスク。0 は全体の上限のみ）</span>
            <input
              type="number"
              min={0}
              max={limit}
              className="field w-24 py-1 text-sm"
              value={maxConcurrent}
              onChange={(e) => setMaxConcurrent(Math.min(limit, Math.max(0, Math.trunc(Number(e.target.value) || 0))))}
            />
          </label>
          <p className="text-xs text-zinc-500">
            コマンドは worktree で /bin/sh -c として Orchestrator が実行します。Agent がリポジトリ内のスクリプトを書き換えると、その内容も実行されます。
          </p>
          <div className="flex gap-2">
            <button className="btn-primary py-1" onClick={save}>
              保存
            </button>
            <button
              className="btn-secondary py-1"
              onClick={() => {
                reset();
                setEditing(false);
              }}
            >
              取消
            </button>
          </div>
        </div>
      ) : (
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span>
            デフォルトブランチ: <span className="font-mono">{repo.default_branch}</span>
          </span>
          <span>
            検証: <span className="font-mono">{repo.verify_command || "なし"}</span>
          </span>
          <span>PR: {repo.create_pr ? "draft を作成" : "作成しない（ローカルにコミットのみ）"}</span>
          {repo.max_concurrent > 0 && <span>同時実行: {repo.max_concurrent}</span>}
          {repo.require_approval && <span>承認: 必須</span>}
          {repo.issue_label && (
            <span>
              Issue: <span className="font-mono">{repo.issue_label}</span>
            </span>
          )}
          {repo.setup_command && (
            <span>
              セットアップ: <span className="font-mono">{repo.setup_command}</span>
            </span>
          )}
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
