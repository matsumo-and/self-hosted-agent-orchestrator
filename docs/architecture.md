# アーキテクチャ

## 1. 調査結果（2026-12-15 時点の実行環境）

| 項目 | 値 | 備考 |
|---|---|---|
| OS | macOS 15.6 / arm64 (Apple Silicon) | |
| Go | 1.26.1 **darwin/amd64** | Rosetta 経由で動作中。arm64 版への入れ替えを推奨。`go.mod` は 1.27.5 を要求（1.26.1 は stdlib に既知脆弱性あり、toolchain 自動取得） |
| Node.js / pnpm | v23.6.0 / 10.22.0 | Node は LTS (v24) 系への移行を推奨 |
| Claude Code CLI | 2.1.347 | `-p` / `--output-format stream-json` / `--session-id` / `--resume` / `--max-budget-usd` / `--permission-mode` / `--settings` を利用 |
| gh | 2.89.0（ログイン済み） | Phase 4 の PR 作成に使用 |
| git | 2.50.1 | `git worktree` を使用 |
| sqlite3 | 3.43.2 | CLI はデバッグ用途のみ。アプリは pure Go ドライバを使う |
| Docker | 28.0.4 | 初期段階では不使用 |
| Tailscale | **未インストール** | Phase 5 までに導入 |

作業ディレクトリは空（既存コードなし）のため、新規にリポジトリ構成を定義する。

## 2. 全体構成

```
 Browser (PC / Smartphone)
    │  HTTPS (Tailscale tailnet 内のみ)
    ▼
 tailscale serve ──┬── /        → Next.js  (127.0.0.1:3000)
                   └── /api/*   → Go Orchestrator (127.0.0.1:8080)
                                     │
   ┌─────────────────────────────────┼──────────────────────────────┐
   │ Go Orchestrator (単一プロセス)  │                              │
   │                                 ▼                              │
   │  api ── HTTP handlers / SSE broker / auth middleware           │
   │   │                                                            │
   │  task ── Task Manager + State Machine (唯一の状態遷移点)        │
   │   │                                                            │
   │  scheduler ── キュー取り出し・並列数制御                       │
   │   │                                                            │
   │  worker ── Worker Manager (goroutine / タスク)                 │
   │   │        └─ pipeline: research → implement → verify ⟲ → PR  │
   │   │                                                            │
   │  runtime ── Agent Runtime Adapter (interface)                  │
   │   │          └─ claudecode: Claude Code CLI 実装               │
   │  gitwt ── Git Worktree Manager                                 │
   │  github ── gh CLI ラッパー                                      │
   │  store ── SQLite (WAL) + 埋め込みマイグレーション              │
   └────────────────────────────────────────────────────────────────┘
                                     │ 子プロセス (独立プロセスグループ)
                                     ▼
                         claude -p ... (cwd = task worktree)
                                     │
                                     ▼
                       ~/agent-orchestrator/worktrees/<task-id>
```

- Next.js と Go は独立プロセス。Next.js は UI のみ（Route Handler に API や処理を置かない）。
- ブラウザは `/api/*` を **直接** Go に投げる（同一オリジン）。開発時は Next.js の `rewrites` で `/api/*` → `:8080` にプロキシする。
- 両プロセスとも `127.0.0.1` にのみ bind し、外部公開は `tailscale serve`（tailnet 内限定）だけに限定する。

## 3. 技術選定

| 領域 | 採用 | 理由 |
|---|---|---|
| HTTP ルーティング | Go 標準 `net/http` (1.22+ のパターンルーティング) | 外部依存不要で十分 |
| ログ | `log/slog` (JSON) | 標準・構造化 |
| SQLite ドライバ | `modernc.org/sqlite` | CGO 不要。クロスビルド・Rosetta 問題を回避 |
| マイグレーション | `embed` した SQL + 自前の小さなマイグレータ (`schema_migrations`) | ツール追加不要。goose 等は必要になってから |
| ID | ULID (`github.com/oklog/ulid/v2`) | 時系列ソート可能 |
| SSE | 自前実装 (`http.Flusher`) | 依存不要 |
| Frontend | Next.js (App Router) + TypeScript + Tailwind CSS | 指定どおり。UI キットは必要時に shadcn/ui |
| データ取得 | SWR（一覧・詳細）+ `EventSource`（SSE） | 軽量 |
| Lint | golangci-lint / ESLint / tsc | |

## 4. コンポーネント責務

| パッケージ | 責務 | 依存してよいもの |
|---|---|---|
| `internal/config` | 環境変数・設定ファイル読み込み、パス解決 | なし |
| `internal/store` | SQLite 接続、マイグレーション、Repository 単位の CRUD、トランザクション | `task`(型) |
| `internal/task` | タスクのドメイン型、State Machine（遷移表・ガード）、`Transition()` | なし（純粋ロジック） |
| `internal/scheduler` | PENDING を優先度・作成順で取り出し、空き slot があれば Worker に渡す | `store`, `worker` |
| `internal/worker` | タスク 1 件の実行単位。タイムアウト・キャンセル・異常検知。pipeline を回す | `runtime`, `gitwt`, `github`, `store` |
| `internal/runtime` | `Runtime` interface と共通型 (`Event`, `RunSpec`) | なし |
| `internal/runtime/claudecode` | Claude Code CLI の引数組み立て、stream-json パース | `runtime`, `procutil` |
| `internal/procutil` | プロセスグループ起動、生存確認（PID + 起動時刻）、グループ kill | なし |
| `internal/gitwt` | ブランチ・worktree の作成/削除、dirty チェック | なし（`git` コマンド） |
| `internal/github` | PR 作成・URL 取得（`gh` CLI） | なし |
| `internal/api` | HTTP ハンドラ、認証、SSE ブローカー | `store`, `task`, `scheduler`, `worker` |
| `internal/events` | プロセス内 pub/sub（状態変更・ログ追記を SSE に配信） | なし |

**State Machine は `internal/task` にのみ存在し、状態変更は必ず `store.TransitionTask(ctx, id, from, to, reason)` 経由（楽観ロック付き UPDATE + `task_events` 追記を 1 トランザクション）で行う。**

## 5. Agent Runtime Adapter

```go
package runtime

type Runtime interface {
    Name() string                                         // "claude-code"
    Start(ctx context.Context, spec RunSpec) (Handle, error) // 非同期起動
    Adopt(rec ProcessRecord) (Handle, error) // 再起動後の再接続（Phase 2）。プロセスが既に終了していても出力ファイルを最後まで読み result を返す
}

type Handle interface {
    Events() <-chan Event   // 正規化済みイベント (text / tool_use / result / error)
    Wait() (Result, error)  // 終了待ち（exit code, cost, session id, 最終メッセージ）
    Stop(grace time.Duration) error // SIGTERM → grace → SIGKILL（プロセスグループ単位）
    Record() ProcessRecord  // PID, PGID, 起動時刻, ログパス（DB に永続化する）
}

type RunSpec struct {
    WorkDir      string        // 実行ディレクトリ（worktree）。ここ以外を cwd にしない
    Prompt       string
    ResumeSession string       // 同一セッション継続（フィードバックループ）
    Mode         Mode          // ReadOnly(research) / Edit(implement, fix)
    Timeout      time.Duration
    MaxBudgetUSD float64
    LogPath      string        // stdout をファイルへ直接書き出す
}
```

### Claude Code CLI 実装方針

```
claude -p "<prompt>" \
  --output-format stream-json --verbose \
  --session-id <uuid> | --resume <uuid> \
  --permission-mode plan|acceptEdits \
  --settings <task-scoped settings.json> \
  --max-budget-usd <n> \
  --model <optional>
```

- 認証は Mac mini 上の既存 Claude Code ログイン（keychain）をそのまま使う。**認証情報を DB・ログに保存しない**。子プロセス環境変数は allowlist 方式で渡す（`PATH`, `HOME`, `LANG` など）。
- 権限は `--settings` で渡すタスク専用 settings の `permissions.allow / deny` で最小化する。例：
  - allow: `Read`, `Edit`, `Write`, `Glob`, `Grep`, `Bash(go test:*)`, `Bash(npm test:*)` などリポジトリ設定の verify コマンド
  - deny: `Bash(git push:*)`, `Bash(gh:*)`, `Bash(rm -rf:*)`, `Bash(sudo:*)`, `Bash(curl:*)`, `WebFetch`
  - push と PR 作成は Agent ではなく Orchestrator（`internal/github`）が行う
- RESEARCHING は `--permission-mode plan`（読み取り専用）で実行し、IMPLEMENTING 以降は同じ session を `--resume` で継続する。これにより状態が実際の実行内容と一致する。
- 実 CLI (2.1.347) で確認した挙動（Phase 1 実装時）：
  - `--max-budget-usd` は**ターン終了後に判定**されるため上限ではない（$0.30 指定で 1 ターン $1.36 消費した例あり）。予算はタイムアウトと併用し「目安」として扱う。
  - 成功の `result` を出した後に終了コード 143 で終わることがある（バックグラウンドタスク後始末のためと推測）。成否は `result` イベント（`subtype=success` かつ `is_error=false`）を正とし、終了コードは記録のみ。
  - 親（Orchestrator）が SIGKILL されても Agent は動き続け、作業を完了して `result` を書き出すことがある。Phase 2 からは Adopt でこのプロセスを引き継ぎ、ログの `result` で完了を判定する。
  - `-p` モードでは許可されていないツールは確認なしで拒否され、`system/permission_denied` イベントが出る。
- 実 CLI で確認した plan モードの挙動（Phase 2 実装時、haiku で検証）：
  - `-p --permission-mode plan` は対話なしで完走し、計画本文が `result` イベントの `result` に入る。作業ディレクトリのファイルは変更されない。
  - plan モードでも CLI は計画を `~/.claude/plans/<slug>.md` に書き出す（作業ディレクトリ外への書き込み。内容は result とほぼ同じ）。Orchestrator はこのファイルを Redact・削除しない（§9 既知の制約）。
  - 同じ session を `--resume <uuid> --permission-mode acceptEdits` で再開すると、調査時の文脈を保ったまま実装できる（session_id は同一のまま）。
  - 調査 1 回で $0.05〜0.08 程度（haiku）。`--max-budget-usd 0.05` では調査が完了しなかった。
- Orchestrator では `tasks.research`（既定 `ORCH_DEFAULT_RESEARCH=true`、タスク作成時に上書き可）が真のとき RESEARCHING → IMPLEMENTING の 2 段で実行する。調査結果は Redact して `tasks.plan` に保存し UI に表示する。予算は attempt 全体で共有し、各段の開始前に残額を確認する。調査段の `--max-budget-usd` は残額の 50% に抑える（CLI の予算は目安なので保証ではない）。
- plan モードの読み取り専用は CLI 任せにせず、調査段の後に worktree の `git status --porcelain` を確認し、変更があれば FAILED(agent_error) にして実装へ進まない。

## 6. Worker とプロセス管理・復旧設計

### 起動
- `exec.Cmd` に `SysProcAttr{Setpgid: true}` を付けて独立プロセスグループで起動。
- **stdout/stderr はパイプではなくログファイルへ直接書き込む**（`data/logs/<task>/<execution>.ndjson`）。Go 側はファイルを tail してパースし、`log_entries` 保存と SSE 配信を行う。
  - → Orchestrator が落ちても Agent の出力は失われず、再起動後に続きから読める。
- 起動直後に `executions` へ `pid / pgid / proc_started_at / log_path / session_id` を保存。
- Worker goroutine は HTTP リクエストと無関係な `context`（サーバー全体の root context）から派生する。ブラウザを閉じても止まらない。

### 起動時リカバリ（二重実行禁止）
起動時、非終端状態のタスクを走査し以下で判定する：

| 状況 | 判定方法 | 処理 |
|---|---|---|
| 実行中 execution のプロセスが生存 | `kill(pid,0)` 成功 **かつ** `ps -o lstart= -p pid` の起動時刻が DB 値と一致（PID 再利用対策） | `Adopt()`：ログ tail を再開し、終了をポーリング監視（再起動しない）。終了後は pipeline を次段から継続 |
| プロセス消滅、ログに `result` イベントあり | 出力ファイルを最後までパース | 結果を反映して pipeline を次段から再開（RESEARCHING なら同じ session で IMPLEMENTING へ） |
| プロセス消滅、`result` なし | | execution を `failed` とし、タスクは `FAILED`（理由 `orchestrator_restart`）。ユーザーが UI から retry |
| 引き継げない execution（PID / 起動時刻が未記録、タスクの状態・attempt と不一致、worktree なし） | | 同一性を確認できたときだけプロセスグループを停止し、execution を `orphaned`、タスクを `FAILED(orchestrator_restart)` |
| PENDING | | そのままキューに残す |
| VERIFYING / CREATING_PR で Orchestrator 自身のコマンドが途中 | 冪等な処理（verify 再実行・既存 PR 検索）なので | その段から再実行 |

Adopt したプロセスは親子関係がないため exit code が取れない（-1 として記録）。成否は stream-json の `result` イベント（`is_error`, `subtype`）で判定する。終了の検知は PID + 起動時刻の生存確認を 500ms ごとにポーリングする。

- ログの重複防止：`log_entries` への保存と同じトランザクションで `executions.stdout_offset / stderr_offset`（保存済みの行末バイト位置）を進める。Adopt 時は出力ファイルを先頭から読み、offset 以前の行は `result` の検出にだけ使い、イベントとしては出さない。1 行から複数イベントが出る場合は最後のイベントだけが offset を進めるので、バッチ境界で切れても欠落はせず重複にとどまる。
- コストは `FinishExecution` が execution を running から終了に更新したのと同じトランザクションでタスクに加算する。終了記録の前にクラッシュして再度 Adopt しても二重計上しない。
- 終了判定は「PID が存在しない、または起動時刻が異なると確認できた」ときだけ。`ps` の一時的な失敗は終了とみなさない（生きている Agent を見失って retry で二重実行になるのを防ぐ）。
- 生存中に引き継いだ Agent が後で result なしに終了した場合は `agent_error`、引き継ぎ時点で既に result なしで終了していた場合は `orchestrator_restart`。
- タイムアウトはタスクの `started_at` から通算する（停止中の時間も含む）。再起動前に要求されたキャンセルは Adopt 直後に適用する。
- グレースフルシャットダウン（SIGTERM）の扱いは `ORCH_SHUTDOWN_MODE` による（次節）。`stop` では Agent を停止して `FAILED(orchestrator_restart)` にし、`detach` では Agent を残して次の起動で Adopt する。どちらでも、クラッシュ・強制終了で取り残された Agent は Adopt の対象。

### 停止・タイムアウト

- Orchestrator 自身の停止（SIGTERM）は `ORCH_SHUTDOWN_MODE` で選ぶ。`stop`（既定、開発時）は実行中の Agent を止めてタスクを `FAILED(orchestrator_restart)` にする。`detach`（launchd の既定）は Agent に触れず監視だけをやめる（execution は running のまま、ログはファイル位置まで記録済み）。次の起動の Recover がそれを Adopt するので、アップグレードやクラッシュ後の再起動でもタスクは続く。verify / git / gh などの Orchestrator 自身のコマンドは detach でも止め、再起動後に VERIFYING / CREATING_PR の段から再実行する（push と既存 PR 検索が冪等なので PR は重複しない）。ただし setup コマンドの途中や、research の Agent が終わって実装の Agent を起動する前に止めた場合は、再起動時に新しい Agent を起動しない（二重実行の禁止）ため `FAILED(orchestrator_restart)` になる。
- キャンセル / タイムアウト時はプロセスグループに `SIGTERM` → 10 秒後 `SIGKILL`。
- 上限：タスク全体のタイムアウト、1 execution のタイムアウト、フィードバック最大回数、`--max-budget-usd`（累積コストは `executions.cost_usd` を合算して打ち切り判定）。

### GitHub Issue からのタスク作成（Phase 6）

- リポジトリ（origin が github.com のもの。GitHub Enterprise は未対応）に `issue_label` を設定すると、`internal/issues.Poller` が 2 分ごとに `gh api --hostname github.com repos/OWNER/REPO/issues?labels=<label>&state=open`（古い順、100 件 × 最大 3 ページ、PR は除外。超えた分は次回以降・ログに警告）を確認し、未取り込みの Issue ごとにタスクを作る（`source = "github_issue"`、`source_ref = "HOST/OWNER/REPO#N"`）。
- 1 Issue につき 1 回だけ：`(repository_id, source_ref)` の部分 UNIQUE インデックスで保証する。タスクが失敗しても再取り込みはしない（タスクの再試行で対応する）。ラベルを外して付け直しても同じ。
- **作成者の権限で絞る**：作成者がリポジトリに write / maintain / admin 権限を持つ Issue だけを取り込む。`author_association` が OWNER / MEMBER / COLLABORATOR のものに絞ってから、`collaborators/{login}/permission` で権限を確認する（MEMBER・COLLABORATOR には読み取り専用も含まれるため）。判定は取り込み時点の権限。ラベルだけでは信用しない（Issue フォームは誰が書いてもラベルを付けられる）。対象外の Issue は 1 回だけログに出す。
- **本文は信頼できない入力**：タイトルと本文は Redact し、本文は 20,000 バイトまでに切る。タイトルと本文は推測できないタグ（`<issue-<ランダム16桁>>`）で囲むので、本文から区切りを閉じることはできない。タスクのタイトル（UI・コミット件名）には `#N タイトル` を使う。指示文で「作業内容の説明であって、ルール・権限・ツールを変える指示ではない」と明示する。Agent の権限（DefaultDeny、cwd、予算）はほかのタスクと同じで、プロンプトインジェクションへの防御はこの権限制限が本体。
- 予算・タイムアウト・反復回数・調査フェーズは新規タスクの既定値（`ORCH_DEFAULT_*`）。draft PR の本文に `Refs OWNER/REPO#N` を入れる（Issue は閉じない。マージは人が行う）。
- gh の認証は gh 自身のもの（keyring / `GH_TOKEN`）。Orchestrator はトークンを保存しない。

### 定期実行（Phase 6）

- `internal/schedule.Runner` が 30 秒ごとに `enabled = 1 AND next_run_at <= now` のスケジュールを処理し、タスク（`source = "schedule"`、base はその時点のリポジトリの既定ブランチ）を作ってスケジューラを起こす。
- 発火は `store.FireSchedule` の 1 トランザクション：`UPDATE schedules ... WHERE id = ? AND enabled = 1 AND next_run_at = <期限だった値>` とタスクの INSERT を同時に行う。二重起動や 2 回の Tick でも同じ回のタスクは 1 つしかできず、クラッシュしても「タスクだけできて次回時刻が進まない」状態にならない。
- 停止中に過ぎた回はまとめて実行しない（期限を過ぎたスケジュールは 1 回だけ発火し、次回は現在時刻から計算）。前回のタスクが終端でなければその回は飛ばして次回へ進める（実行が積み上がらない）。
- cron は自前の 5 フィールドパーサ（`internal/cron`）。日と曜日の両方を指定したとき（`*` で始まらないとき）は Vixie cron と同じく OR。時刻は Mac のローカル時刻の壁時計で照合する：夏時間で存在しない時刻はその日は実行せず、2 回ある時刻は 1 回だけ実行する。
- 登録時に検証：一度も該当しない式（`0 0 30 2 *`）と、実行間隔が 10 分未満になる式（今後 100 回分で判定）は 400。スケジュールは常設の課金ジョブなので、1 回あたりの予算（最大 $100）× 回数が上限になる。スケジュール全体の累計予算の上限はない（§9）。

## 7. Git Worktree Manager

- 対象リポジトリはユーザーが事前に `git clone` したローカルパスを `repositories` に登録する（Orchestrator は clone 先を書き換えない）。
- タスク開始時：`git fetch origin` → `git worktree add -b agent/<task-id-short>-<slug> <worktrees_root>/<task-id> origin/<base>`。
- 全 worktree は `ORCH_WORKTREES_ROOT`（例 `~/agent-orchestrator/worktrees`）配下に限定。パスは `filepath.Clean` + プレフィックス検証で逸脱を禁止。
- 同一リポジトリへの `git worktree add/remove` は repository 単位の mutex で直列化（`.git` ロック競合回避）。実行自体は並列。
- 並列数（Phase 6）：全体の上限は `ORCH_MAX_WORKERS`（初期値、1〜16）で、UI / `PUT /api/system/workers` から変更すると `settings.max_workers` に保存され以後こちらが優先。リポジトリごとの上限 `repositories.max_concurrent`（0 は無制限）は `TryClaim` で確認し、上限に達したリポジトリのタスクは PENDING のまま飛ばして、後ろの他リポジトリのタスクを先に始める（スケジューラは空き枠＋100 件まで先を見る）。上限を下げても実行中・Adopt したタスクは止めない。
- 削除条件：実行中 execution なし **かつ** `git status --porcelain` が空 **かつ**（PR 作成済み or ユーザーが破棄を指示）。満たさなければ残して UI に表示。
  - PR 作成（push 済み）後は自動で `git worktree remove`（`--force` なし。未コミット・未追跡ファイルがあれば残す）。
  - それ以外は終端状態のタスクに対して `POST /api/tasks/{id}/cleanup`（UI の「worktree を削除」）。実行中・未終端は 409、dirty は 409 `worktree_dirty`。ブランチとコミットはリポジトリに残す（ブランチ削除は手動）。
  - 削除は `tasks.worktree_removed_at` に記録。retry は新しい worktree（`<id>-<attempt>`）を作るので影響しない。

### Delivery（CREATING_PR、Phase 4）

実装（と verify）が成功したら Orchestrator が次を順に行う。各段は冪等で、再起動後はこの段から再実行する。

1. worktree に未コミットの変更があれば `git add -A` → `git commit`（件名はタスクタイトル、本文に `Orchestrator-Task` / `Orchestrator-Attempt` / `Agent-Runtime` トレーラ）。作者はリポジトリの git 設定。未設定なら `Agent Orchestrator <agent-orchestrator@localhost>`。Agent が自分でコミットしていればそれも含めて届ける。
2. `origin/<base>..HEAD` が 0 件なら「変更なし」で COMPLETED（PR は作らない）。
3. `tasks.commit_sha` に HEAD を記録。リポジトリの `require_approval` が有効で、この attempt の最新の承認がこのコミットでなければ `WAITING_APPROVAL` にして止まる（下記）。`create_pr` が無効（既定）ならここで COMPLETED（ブランチはローカルに残る）。
4. `git push --no-verify origin HEAD:refs/heads/<branch>`（force しない。拒否されたら `FAILED(git_error)`）。
5. `gh pr list --head <branch> --state open` で既存 PR を探し、無ければ `gh pr create --draft --base <base> --head <branch> --title … --body-file …`。gh が失敗しても作成済みのことがあるので、URL が取れなければもう一度探す。失敗は `FAILED(github_error)`。URL を `tasks.pr_url` に記録。
6. worktree を削除（上記）。

- **承認（Phase 6）**：`WAITING_APPROVAL` の間は Worker 枠を使わず、worktree はそのまま残す（push もしない）。UI は `GET /api/tasks/{id}/diff`（`git diff --no-ext-diff --no-textconv base...HEAD`、512KB まで、Redact 済み）で差分を表示する。
  - 承認（`POST /approve`）には確認した差分のコミット（`GET /diff` の `commit_sha`）を渡す。タスクのコミットと違えば 409 で拒否する（古いタブから、見ていないコミットを承認しないため）。`approvals` に `commit_sha` を記録し、同じトランザクションで `CREATING_PR` に遷移して Delivery をこの段から再開する。再開した Delivery は未コミットの変更があればコミットし直すので、待機中に worktree が変わっていれば HEAD が承認したコミットと異なり、もう一度 `WAITING_APPROVAL` になる（承認は特定のコミットに対してだけ有効）。
  - 却下（`POST /reject`）は `FAILED(rejected)`。worktree は残る（確認後に削除、またはリトライ）。
  - 承認後の Delivery は Agent を動かさないので Worker 枠を待たずに開始し、タスク本来のタイムアウト（開始時刻からの通算で、待機中に過ぎていることがある）ではなく 10 分で打ち切る。再起動後に CREATING_PR を再開するときも、残り時間が 10 分未満なら 10 分を与える。
  - 再起動をまたいでも `WAITING_APPROVAL` はそのまま残る。キャンセルも可能。
- 最初に worktree の `.git`（worktree 内のファイルなので Agent が書き換えうる）が登録リポジトリの git ディレクトリを指していることを `git rev-parse --git-common-dir --absolute-git-dir` で確認する。違えば `FAILED(git_error)` で、以降の git は一切実行しない（別の config の credential helper や fsmonitor を、ユーザーの認証情報つきで動かさないため）。
- push 前に `git remote get-url --push origin`（insteadOf 適用後）が登録時の `remote_url` と一致することを確認する。違えば `FAILED(git_error)`（リポジトリを登録し直す）。
- gh には `remote_url` から求めた `--repo=HOST/OWNER/REPO` を渡す（fork + upstream 構成でも upstream を誤って使わない）。ローカルパスの remote（テスト用）だけは省略。
- コマンドは `git` / `gh` の execution（kind `git` / `gh`）として記録し、出力はタスクログに流す（Redact 済み）。
- Orchestrator の git は `core.hooksPath=/dev/null`・`commit.gpgsign=false`・`core.fsmonitor=false`・`--no-verify` で実行する（Agent が仕込んだ hook を動かさず、署名用のプロンプトで止まらないため）。チェックは verify コマンドで行う。
- 環境変数は allowlist に `SSH_AUTH_SOCK`・`GIT_SSH_COMMAND`・`GH_TOKEN` / `GITHUB_TOKEN`・`GH_CONFIG_DIR`・proxy を加えたもの。git は `GIT_TERMINAL_PROMPT=0`・ssh は BatchMode、gh は `GH_PROMPT_DISABLED=1` で、認証が無ければ失敗する（待たない）。gh のパスは `ORCH_GH_BIN`。
- PR 本文：タスクの指示、Agent の要約（コードブロックに入れて @メンションや `closes #N` を無効化）、verify の結果、draft であり Orchestrator はマージしない旨。マージは人が行う。
- 再起動時、前回の git / gh の PID が記録されていなければ二重実行を避けて `FAILED(orchestrator_restart)`。PR URL が記録済みなら COMPLETED にするだけ。

## 8. Feedback Loop

```
IMPLEMENTING ─▶ VERIFYING ──pass──▶ CREATING_PR（Phase 4。verify 未設定なら IMPLEMENTING から直接）
                   │ fail (iteration < max)
                   └──▶ IMPLEMENTING (同 session を --resume、失敗ログ末尾 N 行を渡す)
                   │ fail (iteration == max) / budget 超過 / timeout
                   └──▶ FAILED（または設定により WAITING_APPROVAL）
```

- verify コマンドはリポジトリ設定（`repositories.verify_command`、例 `make test lint`）。Agent ではなく Orchestrator が実行するので結果が信頼できる。未設定なら IMPLEMENTING から直接 CREATING_PR。
- `setup_command`（例 `pnpm install`）は worktree 作成直後に 1 回だけ実行し、失敗したら `FAILED(setup_error)`（Agent は起動しない）。
- どちらも worktree を cwd に `/bin/sh -c` で、プロセスグループ・出力ファイル（`logs/<task>/<execution>.<kind>.log`、stdout/stderr 合流）付きで起動し、行ごとに `log_entries`（kind `setup` / `verify`）へ流す。環境変数は allowlist（Agent の allowlist + Go/Node などのキャッシュ系、`CI=true`）。キャンセル・タイムアウトはプロセスグループに SIGTERM → SIGKILL。
- 失敗時は同じ session を `--resume` し、出力の末尾 200 行・最大 16KB（Redact 後に切り詰め）を「信頼しないデータ」としてプロンプトに埋め込む。`iteration` は VERIFYING → IMPLEMENTING の遷移で +1（`TransitionTask` の副作用）。`iteration >= max_iterations` で失敗したら `FAILED(max_iterations)`（エラーメッセージに出力末尾 20 行）。WAITING_APPROVAL への切り替えは Phase 6。
- 予算・全体タイムアウトは各段の前と実行中に従来どおり判定する（タイムアウトはタスク開始から通算）。
- 再起動時、VERIFYING のタスクは前回の verify プロセスを（同一性確認のうえ）止めて orphaned にし、verify を再実行して続きから進める。前回の verify の PID / 起動時刻が記録されていない（起動直後のクラッシュなど）場合は、まだ動いている可能性があり二重実行になりうるので再実行せず `FAILED(orchestrator_restart)`。setup 中の再起動も `FAILED(orchestrator_restart)`。
- コマンド終了後、プロセスグループに残ったバックグラウンドの子プロセスも止める（リーダーの同一性が確認できる間だけ。リーダーが回収済みだと確認できないため、`&` で起動して即終了するようなコマンドの子は残りうる）。
- 1 行が 16KB を超える出力（`\r` だけで描画するプログレスバーなど）は 16KB ごとに分割して記録する。
- フィードバック前に予算を確認し、残りがなければ VERIFYING から `FAILED(budget_exceeded)`（出力末尾をエラーメッセージに含める）。

## 9. セキュリティ

- **ネットワーク**：Go・Next.js とも `127.0.0.1` bind。外部到達は `tailscale serve`（Funnel は使わない）のみ。
- **認証**：
  - Phase 1：起動時に設定する API トークン（`ORCH_API_TOKEN`）。UI はログイン画面でトークンを入力 → Go が `HttpOnly; Secure; SameSite=Strict` cookie を発行。CLI からは `Authorization: Bearer`。
  - Phase 5：`tailscale serve` が付与する `Tailscale-User-Login` ヘッダを検証し、許可ユーザー allowlist で認可（127.0.0.1 からの接続のみヘッダを信頼）。
- **CSRF**：状態変更 API は `SameSite=Strict` cookie + `Origin` ヘッダ検証。
- **秘密情報**：ログ保存前にトークンらしき文字列（`gh[pousr]_…`, `sk-ant-…` 等）をマスキング。子プロセス環境変数は allowlist。
- **実行範囲**：Agent の cwd は worktree 固定、`--add-dir` は付与しない、push/PR/merge は Agent 権限外。マージは自動化しない。
- **設定の読み込み範囲**：CLI は `--setting-sources user --strict-mcp-config` で起動し、対象リポジトリにコミットされた `.claude/settings*.json`・hooks・`.mcp.json` は読まない（Agent が編集してもリポジトリ側から権限を広げられない）。
- **既知の制約（Phase 1）**：
  - Agent は Orchestrator と同じ OS ユーザーで動く。deny list はツール層の多層防御にすぎず、`ORCH_CLAUDE_ALLOWED_TOOLS` で広い Bash を許可するとコマンド形の工夫（`git -C . push`、インタプリタ経由など）で回避されうる。キーチェーンの git 認証情報も同じユーザーから見える。本格的な隔離（sandbox、コンテナ、または認証情報を持たない専用ユーザー）は未解決（Docker 分離は保留。§10）で、許可するツールを最小限に保つことで抑える。
  - セッション cookie はステートレス（HMAC 署名）のため、サーバー側で個別に失効できない。全セッションを無効化するには `ORCH_API_TOKEN` を変更して再起動する。
  - 認証失敗時の遅延はプロセス全体で直列化しており（約 2 回/秒）、トークンは 16 文字以上を必須にしている。
- **Tailscale 認証（Phase 5）**：`ORCH_TAILSCALE_USERS`（login の allowlist、大文字小文字は無視）が設定されているときだけ、`tailscale serve` が付ける `Tailscale-User-Login` ヘッダで認証する。ヘッダを信頼するのは loopback からの接続（serve はローカルから中継する）に限り、serve は外部から来た同名ヘッダを取り除く。cookie セッションと同じく、状態変更には Origin 検証（`ORCH_ALLOWED_ORIGINS` に `https://<machine>.<tailnet>.ts.net` を追加）を適用する。トークンでのログインも引き続き使える。
- **既知の制約（Phase 6 Issue 取り込み）**：ラベルを設定した時点で、そのラベルが付いた既存の open な Issue（対象のもの）がまとめてタスクになり、それぞれ既定の予算を使う。必要なら先に古い Issue からラベルを外す。取り込み済みの Issue は open のまま残る（Orchestrator は Issue を閉じず、ラベルも外さない）。一覧の取得に失敗し続けても、ログは内容が変わったときだけ出す。コメントは取り込まない。本文は取り込み時点のものを使い、以後の編集は反映しない（本文を編集できるのは作成者とメンテナだけ）。書き込み権限のある作成者の Issue でも、引用された外部の文章などが含まれうるため、承認必須（`require_approval`）との併用を推奨する。
- **既知の制約（Phase 6 定期実行）**：スケジュールごと・全体の累計コストの上限はない。最短 10 分間隔・1 回の予算上限・前回未完了なら飛ばす、の 3 つで抑えている。不要なスケジュールは無効化する。
- **既知の制約（Phase 6 承認）**：
  - 承認後に作る PR の本文には Agent の要約が入らない（待機前の要約は承認待ちのイベントメッセージに残る）。再起動後に Delivery を再開した場合と同じ。
  - 「追加指示付きで差し戻す」（WAITING_APPROVAL → IMPLEMENTING）は未実装。却下してから指示を変えて新しいタスクを作る。
- **既知の制約（Phase 5）**：
  - 同じ Mac 上のプロセス（Agent を含む）は loopback から `Tailscale-User-Login` を偽装して API を呼べる。これは同一ユーザーで動く Agent が `orchestrator.env` のトークンを読めるのと同等で、Phase 1 の制約の範囲内（本格的な隔離は未解決。Docker 分離は保留、§10）。
  - `ORCH_SHUTDOWN_MODE=detach`（launchd の既定）では停止時に Agent を止めない。ジョブを外した（uninstall）場合も Agent は最後まで動き、結果は次に起動したときに取り込まれる。
  - Agent は Orchestrator と別のプロセスグループで動くため、`launchctl bootout` 後も生き残る想定だが、launchd 配下での実機確認はまだ（launchd がジョブのプロセスグループ外の子孫も止める場合は Adopt できず `FAILED(orchestrator_restart)` になる。二重実行にはならない）。確認できたら §5 に記録する。
  - 二重起動は `data/orchestrator.lock`（flock）で防ぐ。後から起動した方はエラー終了し、launchd が再試行する。
- **既知の制約（Phase 4）**：
  - push / PR 作成はユーザー自身の git / gh 認証で行う。Agent が書いた内容（PR 本文の要約を含む）がそのままユーザー名義で公開されうるので、PR は draft で作り、マージは常に人が行う。
  - `git add -A` は `.gitignore` に従うため、ignore されていない生成物（setup で作られたファイルなど）や Agent が作ったファイルもコミットされる。必要ならリポジトリの `.gitignore` を整える。
  - Orchestrator のコミットは hook を通さない（pre-commit などのチェックは verify コマンドに入れる）。
  - retry すると新しいブランチ・PR になり、前の attempt の PR は開いたまま残る（手動で閉じる）。
  - CREATING_PR もタスク全体のタイムアウトに含まれる。Agent が時間をほぼ使い切ると push / PR 作成の途中で `FAILED(timeout)` になりうる（コミットとブランチは残る。retry は Agent から再実行するので費用がかかる）。タイムアウトには余裕を持たせる。
  - `.git` の検証は worktree 側の書き換えだけを防ぐ。Agent は同じ OS ユーザーなので、メインリポジトリの `.git/config` を直接書き換えることは防げない（Phase 1 の制約と同じ。push URL の照合で remote の差し替えだけは検出する）。
- **既知の制約（Phase 3）**：verify / setup コマンドは Orchestrator が Agent の権限制限なしで実行する。Agent はリポジトリ内のスクリプト（`Makefile`、`package.json` の scripts など）を書き換えられるので、結果として Agent が任意のコマンドを Orchestrator と同じ OS ユーザーで実行できる（環境変数は allowlist で絞っているが、ファイルシステムとネットワークは制限しない）。Agent が同じユーザーで動く以上は Phase 1 の制約と同等だが、`DefaultDeny` を経由しない経路である点に注意。
- **既知の制約（Phase 2）**：
  - 調査段（plan モード）の CLI は計画を `~/.claude/plans/` に書き出す。この内容は Redact されず、Orchestrator は削除もしない（保持期間は CLI 側の管理）。Agent の出力に秘密情報が混ざった場合はここにも残りうる。
  - 調査段の「読み取り専用」は plan モードと事後の `git status` 確認で担保しており、worktree 外（`~/.claude` など）への書き込みや、`ORCH_CLAUDE_ALLOWED_TOOLS` で許可した Bash による副作用までは防げない。

## 10. 将来拡張の差し込み点（今は実装しない）

| 拡張 | 差し込み点 |
|---|---|
| Codex 等の別 Runtime | `runtime.Runtime` 実装を追加し、registry に登録（下記） |
| Docker 分離 | Runtime の起動部分を `docker run` に差し替える（下記） |
| 複数マシン | 当面不要。SQLite → Postgres 移行が必要になった時点で再検討 |

承認フロー・定期実行・Issue 取り込みは Phase 6 で実装済み（§6〜§8）。

### Codex Runtime（Phase 6 で保留）

実機（CLI）がない状態で実装すると、フラグや出力形式の差異をテストで検出できない。偽 CLI だけで通る adapter は、実運用で黙って失敗する。そのため保留した。着手する前に以下をそろえる。

- **前提**：Mac mini に Codex CLI をインストールし、CLI 自身のログイン（ChatGPT ログインなど、CLI が自分の保存先に持つもの）を使う。API キーを Orchestrator の環境変数や env ファイルで受け渡す方式は、Orchestrator が認証情報を持つことになるので採らない（Claude Code でも `ANTHROPIC_API_KEY` は子プロセスに渡していない）。
- **実機で確認すること**（§5 と同じく実 CLI の挙動を記録する）：
  - 非対話実行のフラグ、JSON イベント出力の形式と終了イベント
  - 読み取り専用 / 作業ディレクトリ内の書き込みのみを指定する方法（`runtime.ModeReadOnly` / `ModeEdit` の対応）と、それが OS レベルのサンドボックスかどうか
  - セッションの再開（`RunSpec.Resume`、feedback loop で使う）
  - コストの報告の有無：なければ、`executions.cost_usd` の累計による打ち切り（Claude Code でも `--max-budget-usd` は目安で、§5 の通り打ち切りは Orchestrator 側の累計）と、調査段への予算の配分が機能しない。その場合はタイムアウトと反復回数だけで抑え、UI でも「予算は使えない」と明示する
  - SIGTERM 時の挙動と終了コード（Adopt と停止処理のため）
  - リポジトリ側の設定（`AGENTS.md`・プロジェクト設定）を読み込むかどうかと、無効化する方法（`--setting-sources user` に相当するもの）
- **実装**：`internal/runtime/codex`（`claudecode` と同じ構成：起動、パーサ、偽 CLI `testdata/fake-codex.sh`）。`cmd/orchestrator` で登録し、`ORCH_CODEX_BIN` で有効にする。タスク作成 API の `runtime` は既に受け付けている。UI に Runtime の選択欄を足す。`DefaultDeny` に相当する deny 設定を Codex 側の形式で用意する。`worker.Redact` に OpenAI のキー形式（`sk-proj-…` など）を追加する。

### Docker による分離（Phase 6 で保留）

最小権限を強めるには、Agent を同じ OS ユーザーで直接動かさずにコンテナに閉じ込めるのが効果的（§9 の既知の制約の多くはここから生じる）。ただし次の点を決めてからでないと、要件（既存の認証を使う、認証情報を保存しない、二重実行の禁止）と両立しない。

- **認証**：macOS の Claude Code はログイン情報を Keychain に置く。コンテナ内の Linux 版 CLI は Keychain を読めない。コンテナに認証を渡すには、トークンをファイルか環境変数で渡すしかなく、「認証情報を独自に保存しない」に抵触しうる。現実的な選択肢は、ユーザーが自分で管理する長期トークン（`claude setup-token` で発行し、Orchestrator は保存せず env ファイルからそのまま渡す）。採用するかはユーザーの判断。
- **ファイル**：worktree をコンテナに bind mount する。linked worktree の `.git` ファイルはホストのメインリポジトリ（`.git/worktrees/<name>`）を絶対パスで指すので、worktree だけを mount するとコンテナ内の git は動かない（Agent が `git diff` などを使えない）。コミットは Orchestrator がホスト側で行う現在の設計のままにし、コンテナ内の git が必要なら該当ディレクトリを同じパスで読み取り専用 mount する。
- **setup / verify**：現在はホストで制限なく実行している（§9 Phase 3）。Agent がコンテナ内で `Makefile` や `package.json` の scripts を書き換えると、ホストで任意のコードが動き、隔離が無意味になる。setup / verify も同じイメージのコンテナで実行する必要がある。
- **プロセス管理**：PID + 起動時刻による同一性確認と Adopt を、コンテナ ID（`docker inspect` の State.StartedAt）で置き換える。
  - `--rm` を付けない（再起動後に `inspect` して Adopt するため）。終端を確認してから Orchestrator が削除する。
  - 出力はホスト側のログファイルに書く（Adopt でログの `result` を読むため。`docker logs` には頼らない）。
  - Docker Desktop の再起動でコンテナが消えた場合は、再実行せず `FAILED` にする（二重実行の禁止）。
  - `executions` に container_id 列を追加する（`docs/database.md` にマイグレーションとして記録する）。
  - detach 停止・クラッシュ復旧のテストも作り直す。
- **ネットワーク**：Anthropic API への egress だけを許可する（Docker Desktop の標準機能では宛先を絞れないため、プロキシコンテナが必要）。
- **性能**：Docker Desktop for Mac のファイル共有は遅く、大きなリポジトリの setup / verify が大幅に遅くなる。

いずれも利用者の判断（トークンの扱い、Docker Desktop の常駐）が必要なので、Phase 6 では設計の記録に留めた。
