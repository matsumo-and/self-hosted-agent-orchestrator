# DB スキーマ (SQLite)

- ファイル：`$ORCH_DATA_DIR/orchestrator.db`
- 接続時 PRAGMA：`journal_mode=WAL`, `foreign_keys=ON`, `busy_timeout=5000`, `synchronous=NORMAL`
- 書き込みは単一コネクション（`SetMaxOpenConns(1)` の writer）+ 読み取り用プールに分離して `SQLITE_BUSY` を避ける
- 時刻はすべて UTC の RFC3339Nano 文字列（TEXT）
- マイグレーションは `internal/store/migrations/NNNN_*.sql` を `embed` し、`schema_migrations` で管理

## テーブル

```sql
CREATE TABLE schema_migrations (
  version     INTEGER PRIMARY KEY,
  applied_at  TEXT NOT NULL
);

-- 対象リポジトリ（ローカルに clone 済みのものを登録）
CREATE TABLE repositories (
  id              TEXT PRIMARY KEY,           -- ULID
  name            TEXT NOT NULL UNIQUE,       -- 表示名 例: "owner/repo"
  local_path      TEXT NOT NULL UNIQUE,       -- clone 済み絶対パス
  default_branch  TEXT NOT NULL DEFAULT 'main',
  remote_url      TEXT,                       -- PR 作成先の確認用
  setup_command   TEXT,                       -- worktree 作成後に実行 (例: pnpm install)
  verify_command  TEXT,                       -- Phase 3: テスト/lint
  create_pr       INTEGER NOT NULL DEFAULT 0, -- Phase 4 (0005): push + draft PR を行うか。origin が必要
  max_concurrent  INTEGER NOT NULL DEFAULT 0, -- Phase 6 (0006): このリポジトリの同時実行数の上限。0 は全体の上限のみ
  require_approval INTEGER NOT NULL DEFAULT 0, -- Phase 6 (0007): 完了前に承認を必須にするか
  issue_label      TEXT NOT NULL DEFAULT '',    -- Phase 6 (0009): このラベルの Issue をタスクにする（空で無効）
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);

CREATE TABLE tasks (
  id               TEXT PRIMARY KEY,          -- ULID
  title            TEXT NOT NULL,
  instruction      TEXT NOT NULL,
  repository_id    TEXT NOT NULL REFERENCES repositories(id),
  runtime          TEXT NOT NULL DEFAULT 'claude-code',
  state            TEXT NOT NULL,             -- State Machine の状態
  priority         INTEGER NOT NULL DEFAULT 0,
  source           TEXT NOT NULL DEFAULT 'ui',-- ui / api / schedule / github_issue
  source_ref       TEXT NOT NULL DEFAULT '',  -- Phase 6 (0009): 作成元の識別子（Issue は "HOST/OWNER/REPO#N"）。(repository_id, source_ref) は空以外で UNIQUE
  base_branch      TEXT NOT NULL,
  branch           TEXT,                      -- agent/<id>-<slug>
  worktree_path    TEXT,
  pr_url           TEXT,
  attempt          INTEGER NOT NULL DEFAULT 1,
  iteration        INTEGER NOT NULL DEFAULT 0,-- feedback loop 回数（attempt ごとにリセット）
  max_iterations   INTEGER NOT NULL DEFAULT 3,
  timeout_sec      INTEGER NOT NULL DEFAULT 3600,
  budget_usd       REAL    NOT NULL DEFAULT 5.0,
  cost_usd         REAL    NOT NULL DEFAULT 0,-- 累計（executions の合計をキャッシュ）
  agent_session_id TEXT,                      -- 現 attempt の Claude session UUID（調査と実装で共有）
  research         INTEGER NOT NULL DEFAULT 0,-- 調査フェーズを行うか（0002。既存タスクは 0、API は常に明示設定）
  plan             TEXT NOT NULL DEFAULT '',  -- 調査フェーズの出力（Redact 済み、retry でリセット）（0002）
  commit_sha       TEXT NOT NULL DEFAULT '',  -- 届けたブランチの HEAD（0005、retry でリセット。pr_url も同様）
  worktree_removed_at TEXT,                   -- worktree を削除した日時（0005、retry でリセット）
  error_code       TEXT,
  error_message    TEXT,
  cancel_requested INTEGER NOT NULL DEFAULT 0,
  version          INTEGER NOT NULL DEFAULT 0,-- 楽観ロック
  created_at       TEXT NOT NULL,
  started_at       TEXT,
  finished_at      TEXT,
  updated_at       TEXT NOT NULL
);
CREATE INDEX idx_tasks_state_priority ON tasks(state, priority DESC, created_at);
CREATE INDEX idx_tasks_created ON tasks(created_at DESC);

-- 外部プロセス 1 回の起動 = 1 行（agent / verify / setup / git / gh）
CREATE TABLE executions (
  id               TEXT PRIMARY KEY,          -- ULID
  task_id          TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  attempt          INTEGER NOT NULL,
  iteration        INTEGER NOT NULL,
  phase            TEXT NOT NULL,             -- RESEARCHING / IMPLEMENTING / VERIFYING / CREATING_PR
  kind             TEXT NOT NULL,             -- agent / verify / setup / git / gh
  status           TEXT NOT NULL,             -- running / succeeded / failed / killed / orphaned
  command          TEXT NOT NULL,             -- 実行コマンド（秘密情報はマスク済み）
  pid              INTEGER,
  pgid             INTEGER,
  proc_started_at  TEXT,                      -- PID 再利用検出用 (ps lstart)
  log_path         TEXT,                      -- raw 出力ファイル（stderr は同名の .stderr.log）
  stdout_offset    INTEGER NOT NULL DEFAULT 0,-- log_entries に保存済みの位置（0003。Adopt 時の重複防止）
  stderr_offset    INTEGER NOT NULL DEFAULT 0,
  exit_code        INTEGER,
  cost_usd         REAL,
  agent_session_id TEXT,
  error_message    TEXT,
  started_at       TEXT NOT NULL,
  finished_at      TEXT
);
CREATE INDEX idx_exec_task ON executions(task_id, started_at);
CREATE INDEX idx_exec_running ON executions(status) WHERE status = 'running';

-- UI 表示・SSE 再送用の正規化ログ（raw はファイル）
CREATE TABLE log_entries (
  id            INTEGER PRIMARY KEY AUTOINCREMENT, -- SSE の Last-Event-ID に使う
  task_id       TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id  TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
  ts            TEXT NOT NULL,
  stream        TEXT NOT NULL,              -- stdout / stderr / system
  kind          TEXT NOT NULL,              -- system / text / tool_use / tool_result / result / raw / setup / verify
  content       TEXT NOT NULL               -- 1 エントリ最大 64KB、超過分は切り詰め
);
CREATE INDEX idx_log_task ON log_entries(task_id, id);

-- 監査ログ：状態遷移・ユーザー操作
CREATE TABLE task_events (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  ts          TEXT NOT NULL,
  type        TEXT NOT NULL,                -- created / state_changed / cancel_requested / retried / approved / ...
  from_state  TEXT,
  to_state    TEXT,
  actor       TEXT NOT NULL,                -- system / user:<login> / recovery
  message     TEXT,
  data        TEXT                          -- JSON
);
CREATE INDEX idx_events_task ON task_events(task_id, id);

-- 実行時に変更したい設定。秘密情報は入れない
-- max_workers: UI から変更した同時実行数（整数の文字列）。ORCH_MAX_WORKERS より優先
CREATE TABLE settings (
  key         TEXT PRIMARY KEY,
  value       TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
```

## 方針メモ

- **ログを SQLite と raw ファイルの二重に持つ理由**：raw ファイルは Agent プロセスが直接書くため、Orchestrator 停止中も失われない（再接続の前提）。`log_entries` は UI のページング・SSE 再送（`Last-Event-ID`）・検索のための正規化済みビュー。
- ログ保持：終端状態（COMPLETED / FAILED / CANCELLED）になってから `ORCH_LOG_RETENTION_DAYS`（既定 30、0 で無期限）を過ぎたタスクの `log_entries` と raw ファイル（stdout / stderr）を、起動時と以後 24 時間ごとに削除する（`internal/retention`）。タスク本体・`executions`（`log_path` は空にする）・`task_events` は残し、`tasks.logs_purged_at`（0004）に削除日時を記録して version を上げる。
  - 対象の選定・`log_entries` 削除・`log_path` クリアは 1 トランザクションで行い、ファイル削除はその後に終了済み execution のパスだけを対象にする。retry 後の新しい attempt のログ（同じタスクディレクトリ）は消さない。削除は `ORCH_HOME/data/logs` 配下に限定する。
  - `logs_purged_at` は retry しても消さない（それ以前の attempt のログが無いことを示す）。retry 後の attempt のログは通常どおり残る。
  - タスクのログディレクトリは消さない（retry 直後の新しい attempt がそこにファイルを作るのと競合しないため）。空ディレクトリが残る。
  - running のままの execution（終了記録に失敗したもの）を持つタスクは対象外。
  - 既知の制約：DB のコミット後・ファイル削除前にクラッシュすると、その raw ファイルは `log_path` が空になっているため以後削除されない（手動で削除してよい）。
  - SQLite は削除後もファイルサイズが縮まない（空きページは再利用される）。縮めたい場合は停止中に `VACUUM` を実行する。
  - raw ファイルは Agent プロセスが直接書き込む（Adopt の前提）ため、実行中のファイル単位のローテーションは行わない。1 エントリの大きさは `MaxLogContent` で切り詰めている。Orchestrator 自身のログ（stdout/stderr）のローテーションは launchd 導入時（Phase 5）に newsyslog で扱う。
- 認証情報（GitHub token、Anthropic 認証）は一切保存しない。
- `approvals`（Phase 6, 0007）：承認・却下の記録。`(task_id, attempt, decision approved|rejected, commit_sha, comment, actor, created_at)`。`TransitionTask` と同じトランザクションで追記し、`commit_sha` はその時点の `tasks.commit_sha`。Delivery は attempt の最新の記録が approved かつ HEAD と一致するときだけ先へ進む。
- `schedules`（Phase 6, 0008）：定期実行。タスクのテンプレート（title / instruction / research / timeout_sec / budget_usd / max_iterations）、`cron`、`enabled`、`next_run_at`（UTC。無効または該当日時なしなら NULL）、`last_run_at`、`last_task_id`。リポジトリ削除で CASCADE。
- 将来テーブル（必要になった Phase で追加）：`runtimes`。
