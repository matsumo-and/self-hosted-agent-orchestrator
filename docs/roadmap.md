# ロードマップと実装計画

## ディレクトリ構成

```
.
├── cmd/orchestrator/          # Go エントリポイント (main.go)
├── internal/
│   ├── api/                   # HTTP ハンドラ, 認証, SSE
│   ├── config/
│   ├── events/                # プロセス内 pub/sub
│   ├── github/                # gh CLI ラッパー (Phase 4)
│   ├── gitwt/                 # Git Worktree Manager
│   ├── procutil/              # プロセスグループ・生存確認
│   ├── runtime/               # Runtime interface
│   │   └── claudecode/        # Claude Code CLI adapter
│   ├── scheduler/
│   ├── store/                 # SQLite + migrations/ (embed)
│   ├── task/                  # ドメイン + State Machine
│   └── worker/                # Worker Manager + pipeline
├── web/                       # Next.js (App Router, TS, Tailwind)
├── deploy/launchd/            # plist テンプレート (Phase 5)
├── docs/
├── scripts/                   # 開発補助
├── .github/                   # CI, Dependabot, テンプレート
├── Makefile
└── go.mod
```

Go モジュールはリポジトリ直下、フロントは `web/` に独立した `package.json`。単一リポジトリで管理し、デプロイ単位（プロセス）は 2 つ。

実行時データ（リポジトリ外）：

```
~/agent-orchestrator/          # ORCH_HOME
├── data/orchestrator.db
├── data/logs/<task-id>/<execution-id>.ndjson
├── worktrees/<task-id>/
└── config.toml                # 任意（環境変数で上書き可）
```

## Phase 1：最小 Task Runner（今回の実装対象）

### ゴール
ブラウザでタスクを投入 → Go が Claude Code CLI を起動 → 指定リポジトリの **専用 worktree** 内で実行 → ログがブラウザにリアルタイム表示され、終了状態が残る。

### 含める
- **Backend**
  - `config`：`ORCH_HOME`, `ORCH_LISTEN`(127.0.0.1:8080), `ORCH_API_TOKEN`, `ORCH_MAX_WORKERS`(既定 1), `ORCH_ALLOWED_REPO_ROOTS`
  - `store`：SQLite + マイグレーション（`repositories`, `tasks`, `executions`, `log_entries`, `task_events`）
    - 仕様上は Phase 2 だが、in-memory 実装を作って捨てるより安いので Phase 1 から導入する
  - `task`：State Machine（全状態の遷移表 + テスト）。pipeline は `PENDING → IMPLEMENTING → COMPLETED/FAILED/CANCELLED` のみ使用
  - `runtime` interface + `claudecode` 実装（`-p`, stream-json, `--session-id`, `--permission-mode acceptEdits`, `--settings` で deny list, `--max-budget-usd`）
  - `procutil`：Setpgid 起動、stdout→ファイル、グループ kill、PID+起動時刻の記録
  - `gitwt`：worktree + ブランチ作成のみ（削除は手動 / Phase 4）
  - `worker` + `scheduler`：並列上限、タイムアウト、キャンセル
  - `api`：healthz, session, repositories CRUD, tasks (create/list/get/cancel/retry), logs, SSE
  - 起動時リカバリは **最小限**：running の execution を `orphaned` にしてタスクを `FAILED(orchestrator_restart)` にする（二重実行しないことだけ保証。Adopt は Phase 2）
- **Frontend**
  - ログイン（トークン入力）
  - タスク一覧（状態バッジ、SSE で自動更新）
  - タスク作成フォーム（リポジトリ選択、タイトル、指示）
  - タスク詳細（状態、メタ情報、ログのリアルタイム表示、キャンセル / 再実行）
  - リポジトリ登録画面（最小）
  - モバイル幅を前提にしたレイアウト
- **品質**
  - Go：`task`（遷移表）, `store`（実 SQLite を temp dir で）, `claudecode`（stream-json パーサ、引数組み立て）, `procutil`（ダミースクリプトで kill/timeout）のユニットテスト
  - Runtime はダミー実装（`fake` runtime：シェルスクリプトで stream-json を吐く）で worker の結合テスト。CI で本物の Claude は呼ばない
  - `make dev` で Go + Next.js を同時起動

### 含めない（後続 Phase）
RESEARCHING / VERIFYING / feedback loop / commit・push・PR / worktree 自動削除 / Adopt による再接続 / launchd / Tailscale 認証 / 承認フロー / 定期実行。

### 完了条件 (Definition of Done)
1. 登録したローカルリポジトリに対し、ブラウザからタスクを作ると `~/agent-orchestrator/worktrees/<id>` が作られ Claude Code が実行される
2. ブラウザを閉じても実行が続き、再度開くと途中からログが見える（SSE 再接続で欠落なし）
3. キャンセルでプロセスグループごと停止し `CANCELLED` になる
4. タイムアウトで `FAILED(timeout)` になる
5. 実行中に Orchestrator を kill → 再起動してもタスクが二重実行されない
6. `ORCH_MAX_WORKERS=1` で 2 件投入すると 1 件ずつ実行される
7. CI（lint, test, build, trivy）が緑

### 実装ステップ（目安：PR 単位）
1. Go 骨格：config, slog, healthz, graceful shutdown, Makefile
2. store：マイグレーション + repositories/tasks の CRUD + テスト
3. task：State Machine + `TransitionTask` + テスト
4. procutil + runtime interface + fake runtime
5. claudecode adapter（stream-json パーサ + テスト、手動で実 CLI 確認）
6. gitwt（worktree 作成）
7. worker + scheduler（timeout / cancel / 並列上限）+ 起動時リカバリ（最小）
8. api：tasks / logs / SSE / 認証
9. web：ログイン・一覧・作成・詳細・ログ表示
10. 手動 E2E（DoD 1〜6）とドキュメント更新

## Phase 2：永続化と状態管理の強化
- RESEARCHING（plan モード）→ IMPLEMENTING（`--resume`）の 2 段実行
- `Adopt()`：再起動時に生存プロセスへ再接続、ログ tail 再開、`result` イベントでの完了判定
- ログ保持期間・ローテーション
- 実行履歴 UI（executions 一覧）

## Phase 3：Feedback Loop
- repositories.setup_command / verify_command
- VERIFYING とフィードバック遷移、`max_iterations` / 累計コスト / 全体タイムアウトでの打ち切り
- 失敗出力の要約・切り詰め

## Phase 4：GitHub Integration
- 変更があればコミット（Orchestrator が実行、作者・メッセージ規約）
- `git push`（Orchestrator のみ。Agent には push 権限を与えない）
- `gh pr create --draft` → URL 保存。既存 PR があれば再利用（冪等）
- PR 作成後の worktree クリーンアップ（dirty / 実行中チェック付き）

## Phase 5：常駐化
- Tailscale 導入、`tailscale serve` 設定、`Tailscale-User-Login` による認証
- launchd plist（Go / Next.js）、`KeepAlive`、ログ出力先、`ThrottleInterval`
- Next.js は `next build` + `next start`（standalone 出力）
- バックアップ：SQLite の日次 `VACUUM INTO`

## Phase 6：高度化
- [x] 並列数の動的変更、リポジトリ単位の並列制限（#12）
- [x] 承認フロー（`WAITING_APPROVAL`, `approvals`）（#13）
- [x] 定期実行（`schedules`）（#14）
- [x] GitHub Issues → タスク自動作成（ラベル起点）（#15）
- [ ] Codex 等の追加 Runtime：保留。CLI の実機と認証が必要（設計と確認項目は `architecture.md` §10）
- [ ] Docker による実行環境分離：保留。コンテナへの認証の渡し方を利用者が決める必要がある（同上）

## リスクと対策

| リスク | 対策 |
|---|---|
| Claude Code CLI の仕様変更（フラグ・出力形式） | adapter に閉じ込め、stream-json パーサはテストフィクスチャで固定。CLI バージョンを `/api/system` に表示 |
| Agent の暴走（危険コマンド・コスト） | deny list、cwd 固定、`--max-budget-usd`、タイムアウト、push/PR は Orchestrator 側 |
| PID 再利用による誤判定・誤 kill | PID + プロセス起動時刻 + PGID の組で同一性確認 |
| SQLite のロック競合 | WAL + writer 単一コネクション + busy_timeout |
| Go が amd64 (Rosetta) | arm64 版 Go をインストール（Phase 1 着手前に推奨） |
