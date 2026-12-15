# Task State Machine

## 状態

| 状態 | 種別 | 意味 |
|---|---|---|
| `PENDING` | 待機 | キュー登録済み、Worker 未割当 |
| `RESEARCHING` | 実行 | worktree 準備 + Agent が読み取り専用 (`plan` モード) で調査・計画 |
| `IMPLEMENTING` | 実行 | Agent が編集権限で実装 / 修正 |
| `VERIFYING` | 実行 | Orchestrator が verify コマンド（テスト・lint）を実行 |
| `CREATING_PR` | 実行 | Orchestrator がコミット・push・PR 作成 |
| `WAITING_APPROVAL` | 待機 | 人間の判断待ち（予算超過、PR 作成前承認など） |
| `COMPLETED` | 終端 | PR 作成完了（Phase 1〜3 では PR 段がないため、実装・verify 成功で完了） |
| `FAILED` | 終端* | 上限到達・異常終了・復旧不能。`retry` で `PENDING` に戻せる |
| `CANCELLED` | 終端* | ユーザーがキャンセル。`retry` で `PENDING` に戻せる |

\* retry は「新しい attempt」として扱い、`tasks.attempt` をインクリメントする。過去の execution は保持する。

## 遷移表

```
PENDING          → RESEARCHING | IMPLEMENTING | CANCELLED
RESEARCHING      → IMPLEMENTING | FAILED | CANCELLED
IMPLEMENTING     → VERIFYING | CREATING_PR | COMPLETED | FAILED | CANCELLED
VERIFYING        → CREATING_PR | IMPLEMENTING (feedback) | WAITING_APPROVAL | COMPLETED | FAILED | CANCELLED
CREATING_PR      → COMPLETED | WAITING_APPROVAL | FAILED | CANCELLED
WAITING_APPROVAL → IMPLEMENTING | CREATING_PR | FAILED | CANCELLED
FAILED           → PENDING (retry)
CANCELLED        → PENDING (retry)
COMPLETED        → (なし)
```

```mermaid
stateDiagram-v2
  [*] --> PENDING
  PENDING --> RESEARCHING
  RESEARCHING --> IMPLEMENTING
  IMPLEMENTING --> VERIFYING
  IMPLEMENTING --> CREATING_PR: verify 未設定
  VERIFYING --> CREATING_PR: pass
  VERIFYING --> IMPLEMENTING: fail & iteration < max
  VERIFYING --> WAITING_APPROVAL: fail & 上限到達(設定時)
  CREATING_PR --> COMPLETED
  CREATING_PR --> WAITING_APPROVAL: 承認必須設定
  WAITING_APPROVAL --> CREATING_PR: approve
  WAITING_APPROVAL --> IMPLEMENTING: 追加指示付き approve
  RESEARCHING --> FAILED
  IMPLEMENTING --> FAILED
  VERIFYING --> FAILED
  CREATING_PR --> FAILED
  WAITING_APPROVAL --> FAILED: reject
  FAILED --> PENDING: retry
  CANCELLED --> PENDING: retry
  COMPLETED --> [*]
```

（全ての非終端状態から `CANCELLED` へ遷移可能。図では省略）

## 実装ルール

1. 遷移表は `internal/task/statemachine.go` に **データとして** 定義し、`CanTransition(from, to)` でのみ判定する。
2. DB 更新は楽観ロック：
   ```sql
   UPDATE tasks SET state=?, version=version+1, updated_at=? WHERE id=? AND state=? AND version=?;
   ```
   影響行数 0 なら競合としてエラー（キャンセルと Worker 進行の競合を安全に処理）。
3. 同一トランザクションで `task_events` に `{type: "state_changed", from, to, reason}` を追記。
4. コミット後に `events` バスへ publish → SSE 配信。
5. 失敗理由は `tasks.error_code`（機械可読: `timeout`, `budget_exceeded`, `max_iterations`, `agent_error`, `orchestrator_restart`, `git_error`, `verify_error`, `setup_error`, `github_error`, `rejected`）と `tasks.error_message`（人間向け）に必ず残す。

## Phase ごとに使う状態

| Phase | 使う状態 |
|---|---|
| 1 | PENDING → IMPLEMENTING → COMPLETED / FAILED / CANCELLED（research と verify はスキップ） |
| 2 | + RESEARCHING（`tasks.research` が真のとき PENDING → RESEARCHING → IMPLEMENTING。偽なら Phase 1 と同じく PENDING → IMPLEMENTING）、起動時リカバリ |
| 3 | + VERIFYING とフィードバック遷移（verify_command 設定時のみ。`iteration` は VERIFYING → IMPLEMENTING で +1、`max_iterations` 回のフィードバック後も失敗なら FAILED(max_iterations)） |
| 4 | + CREATING_PR（成功したタスクは必ず通る：コミット → 有効なら push・draft PR → worktree 削除。`github_error` を追加。IMPLEMENTING → CREATING_PR を許可） |
| 6 | + WAITING_APPROVAL を伴う承認フロー（リポジトリの `require_approval` 有効時のみ。CREATING_PR でコミット後 → WAITING_APPROVAL → approve で CREATING_PR に戻り push・PR、reject で FAILED(rejected)。承認は `approvals` に commit_sha とともに記録し、そのコミットにだけ有効。VERIFYING → WAITING_APPROVAL と追加指示付き approve → IMPLEMENTING は未使用） |

遷移表自体は Phase 1 から全状態分を定義しておき（テストも書く）、pipeline 側で使う段を増やしていく。
`PENDING → IMPLEMENTING`（research 省略）、`IMPLEMENTING → COMPLETED`（verify 省略）、`VERIFYING → COMPLETED`（PR 省略）は、
前段を持たない Phase やリポジトリ設定（verify_command 未設定など）のために許可している。
