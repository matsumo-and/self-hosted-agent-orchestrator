# HTTP API

- Base path：`/api`（Go Orchestrator、`127.0.0.1:8080`）
- 形式：JSON（`Content-Type: application/json`）。日時は RFC3339 UTC。
- 認証：`Authorization: Bearer <token>` または セッション cookie `orch_session`（`/healthz` 以外すべて必須）
- 状態変更系（POST/PATCH/DELETE）は `Origin` 検証あり
- エラー形式：

```json
{ "error": { "code": "invalid_transition", "message": "task is already COMPLETED" } }
```

| HTTP | code 例 |
|---|---|
| 400 | `validation_error` |
| 401 | `unauthorized` |
| 404 | `not_found` |
| 409 | `invalid_transition`, `conflict` |
| 500 | `internal` |

## エンドポイント

### システム

| Method | Path | 説明 |
|---|---|---|
| GET | `/api/healthz` | 死活監視（認証不要）。`{"status":"ok"}` |
| GET | `/api/system` | バージョン、稼働 Worker 数 / 上限（`workers: {running, max, limit}`）、利用可能 runtime、claude/gh/git の検出結果 |
| PUT | `/api/system/workers` | `{"max": n}`（1〜`limit`＝16）。同時実行数の上限を変更し DB に保存（再起動後も有効、`ORCH_MAX_WORKERS` より優先）。下げても実行中のタスクは止めない |
| POST | `/api/session` | `{"token": "..."}` → cookie 発行 |
| DELETE | `/api/session` | ログアウト |

### リポジトリ

| Method | Path | 説明 |
|---|---|---|
| GET | `/api/schedules` | 定期実行の一覧（Phase 6） |
| POST | `/api/schedules` | `{repository_id, title, instruction, cron, enabled?, research?, timeout_sec?, budget_usd?, max_iterations?}`。cron は 5 フィールド（分 時 日 月 曜日、`*`・数値・`a-b`・`a,b`・`/n`。名前や `@daily` は不可）で Mac のローカル時刻。省略値は新規タスクの既定値。応答に `next_run_at` |
| GET / PATCH / DELETE | `/api/schedules/{id}` | 取得・更新（`repository_id` 以外。保存時に `next_run_at` を現在時刻から再計算し、無効なら null）・削除（作成済みタスクは残る） |
| GET | `/api/repositories` | 一覧 |
| POST | `/api/repositories` | 登録。`local_path` が git リポジトリであること、許可ルート配下であることを検証 |
| GET | `/api/repositories/{id}` | 詳細 |
| PATCH | `/api/repositories/{id}` | `default_branch` / `setup_command` / `verify_command` / `create_pr`（true には origin リモートが必要）/ `max_concurrent`（0〜16、0 は無制限）/ `require_approval` / `issue_label`（Issue 取り込みのラベル。50 文字まで、カンマ不可、空で無効。origin が github.com であること）の更新 |
| DELETE | `/api/repositories/{id}` | 非終端タスクが無い場合のみ |

### タスク

| Method | Path | 説明 |
|---|---|---|
| GET | `/api/tasks?state=&repository_id=&limit=50&cursor=` | 一覧（作成日時降順、cursor ページング） |
| POST | `/api/tasks` | 作成 → `PENDING` でキュー登録 |
| GET | `/api/tasks/{id}` | 詳細（最新 executions のサマリ含む） |
| POST | `/api/tasks/{id}/cancel` | キャンセル要求。実行中ならプロセスグループ停止後 `CANCELLED` |
| POST | `/api/tasks/{id}/retry` | `FAILED`/`CANCELLED` → `PENDING`（attempt+1）。任意で追加指示 `{"note": "..."}` |
| POST | `/api/tasks/{id}/approve` | `{"commit_sha", "comment"?}`（comment は 4000 バイトまで）。`commit_sha` は確認した差分のコミット（`GET /diff` の値）で必須。`WAITING_APPROVAL` のタスクを承認し、そのコミットを push・PR・完了へ進める。タスクのコミットと違えば 409 `stale_review`、他の状態は 409 `invalid_transition`、worktree が無ければ 409 `worktree_missing` |
| POST | `/api/tasks/{id}/reject` | `{"comment"?}`。`WAITING_APPROVAL` のタスクを `FAILED(rejected)` にする（worktree は残す） |
| GET | `/api/tasks/{id}/approvals` | 承認・却下の履歴 |
| GET | `/api/tasks/{id}/diff` | `{base, commit_sha, diff, truncated}`。ブランチのコミット済みの差分（base...HEAD、512KB まで、Redact 済み）。`commit_sha` は差分を計算した HEAD。worktree が登録リポジトリのものと確認できなければ 409。`--no-ext-diff --no-textconv --text` で、リポジトリ側の diff ドライバ・textconv を動かさず、`binary` 属性でも中身を出す。30 秒で打ち切り。実行中・worktree が無ければ 409 |
| POST | `/api/tasks/{id}/cleanup` | 終端タスクの worktree を削除（ブランチは残す）。実行中・未終端は 409 `invalid_state`、未コミットの変更があれば 409 `worktree_dirty`。冪等 |
| GET | `/api/tasks/{id}/executions` | 実行履歴 |
| GET | `/api/executions` | 全タスク横断の実行履歴。新しい順（id 降順）、`?status=failed,killed`・`?limit=`（1-200、既定 50）・`?cursor=`（前ページの `next_cursor`）。各要素に `task_title` / `task_state` を含む。応答は `{executions, next_cursor}`（続きが無ければ空文字） |
| GET | `/api/tasks/{id}/events` | 状態遷移・操作の監査ログ |
| GET | `/api/tasks/{id}/logs?after_id=&limit=500` | ログ（ページング） |
| GET | `/api/tasks/{id}/stream` | **SSE**：そのタスクのログ・状態変化 |
| GET | `/api/stream` | **SSE**：全タスクの状態変化（一覧画面用） |

#### POST /api/tasks

```json
{
  "title": "README の誤字修正",
  "instruction": "README.md の typo を直して",
  "repository_id": "01JF...",
  "runtime": "claude-code",
  "base_branch": "main",
  "priority": 0,
  "max_iterations": 3,
  "timeout_sec": 3600,
  "budget_usd": 5.0,
  "research": true
}
```

`runtime` / `base_branch` / 上限値 / `research` は省略時に設定値・リポジトリ既定を使う。`research: true` のときは読み取り専用の調査フェーズ（RESEARCHING）の後、同じ session で実装する。

#### Task レスポンス

```json
{
  "id": "01JF...",
  "title": "...",
  "instruction": "...",
  "repository": { "id": "01JF...", "name": "owner/repo" },
  "runtime": "claude-code",
  "state": "IMPLEMENTING",
  "priority": 0,
  "base_branch": "main",
  "branch": "agent/01jf8k-readme-typo",
  "pr_url": null,
  "commit_sha": "",
  "worktree_removed_at": null,
  "attempt": 1,
  "iteration": 0,
  "limits": { "max_iterations": 3, "timeout_sec": 3600, "budget_usd": 5.0 },
  "cost_usd": 0.42,
  "research": true,
  "plan": "（調査フェーズの出力。未実施なら空文字）",
  "logs_purged_at": null,
  "error": null,
  "created_at": "...", "started_at": "...", "finished_at": null, "updated_at": "..."
}
```

## SSE 仕様

```
GET /api/tasks/{id}/stream
Last-Event-ID: 1234        # 再接続時（ブラウザが自動付与）

event: log
id: 1235
data: {"execution_id":"...","ts":"...","stream":"stdout","kind":"text","content":"..."}

event: state
data: {"task_id":"...","from":"IMPLEMENTING","to":"VERIFYING","ts":"..."}

: ping   # 15 秒ごとの keep-alive コメント
```

- `log` の `id` は `log_entries.id`。再接続時は `Last-Event-ID` より大きいものを DB から再送してからライブ配信に切り替える（取りこぼしなし）。
- 接続直後に `state` イベントで現在状態を 1 回送る。
- `X-Accel-Buffering: no`, `Cache-Control: no-cache` を付与（プロキシのバッファリング対策）。
