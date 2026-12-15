# Agent Orchestrator — 開発ガイド（Claude Code 向け）

Mac mini 上で Claude Code CLI を Agent として起動・管理するセルフホスト型オーケストレータ。
Go（API / Worker / Scheduler）+ Next.js（UI のみ）+ SQLite。設計は `docs/` が正。

## まず読むもの

- 変更対象に関係する設計：`docs/architecture.md`（§9 セキュリティと既知の制約は必読）、`docs/state-machine.md`、`docs/database.md`、`docs/api.md`
- 常駐運用（launchd・Tailscale・バックアップ）：`docs/operations.md`
- 何をどの Phase でやるか：`docs/roadmap.md`。現在の Phase の範囲を超える機能は入れない
- Web を触るとき：`web/AGENTS.md`（Next.js 16 は学習データと API が違う。`web/node_modules/next/dist/docs/` を先に読む）

## コマンド

| 目的 | コマンド |
|---|---|
| テスト | `make test`（`go test -race`） |
| Lint | `make lint`（CI と同じ golangci-lint v2.16.0 を `go run`。ローカルの古い binary は go1.27 を扱えない） |
| Web | `make web-check`（lint + typecheck）、`cd web && pnpm build` |
| E2E | `make e2e-fake`（偽 CLI。無料・約 30 秒。完了 / 失敗 / キャンセル / クラッシュ復旧を検証） |
| 実 CLI E2E | `make e2e-real`（**課金あり**。sonnet で約 $0.2。ユーザーの了承なしに実行しない） |
| PR 前の一式 | `make check` |

Go / Node は Rosetta 下の x86 版。`next` の Rosetta 警告は無視してよい。

## 不変条件（破らないこと）

- **二重実行の禁止**：再起動時に実行中だったタスクを自動で再実行しない（生存プロセスやログの `result` を Adopt で引き継ぐのは可。新しく起動し直すのは不可）。プロセスへのシグナルは PID + 起動時刻で同一性を確認できたときだけ（`procutil.KillGroup`）
- **状態遷移は `store.TransitionTask` 経由のみ**（期待状態を WHERE に含む楽観ロック + `task_events` を同一トランザクションで記録）。遷移表は `internal/task` にデータとして定義し、テストを更新する
- **task の更新は必ず `version` を上げる**（SSE と UI は version で新旧を判定する）
- **認証情報を保存・ログ出力しない**：Agent 由来の文字列は保存前に `worker.Redact`。子プロセスの環境変数は allowlist（`procutil.FilterEnv`）、git には `ORCH_*` を渡さない
- **Agent の権限は最小限**：`claudecode.DefaultDeny` を緩めない。リポジトリ側の設定は読ませない（`--setting-sources user --strict-mcp-config`）。push / PR 作成 / マージは Orchestrator 側の責務で、マージは自動化しない
- **実行ディレクトリの制限**：Agent の cwd は `ORCH_HOME/worktrees/` 配下の専用 worktree。登録できるのは `ORCH_ALLOWED_REPO_ROOTS` 配下のメインワークツリーのみ
- **外部公開しない**：listen は loopback 既定。外部到達は `tailscale serve` 経由のみ
- SQLite のみ（Redis 等を足さない）。CGO なし（`modernc.org/sqlite`）。書き込みは単一コネクション
- Next.js はフロントエンドのみ。API ロジックを Route Handler に書かない

## テストの書き方

- Agent を伴うテストは偽 CLI `internal/runtime/claudecode/testdata/fake-claude.sh` を使う（プロンプト中の `FAKE_MODE=ok|fail|budget|hang|noresult|okthenterm` で挙動を切り替え）。新しい CLI 挙動に対応したら偽 CLI にもモードを足す
- worker のテストは実 SQLite + 実 git リポジトリ + 偽 CLI の結合テスト。時間系は `Config.StopGrace` など設定で短縮し、グローバル変数を書き換えない（`-race` で落ちる）
- 実 CLI で分かった挙動は `docs/architecture.md` §5 に記録する

## 開発フロー

1. `main` から `feat/…` / `fix/…` / `chore/…` ブランチを切る（`main` へ直接 push しない）
2. 実装 → `make check` が通る状態にする
3. コミット（Conventional Commits。末尾に `Co-Authored-By` トレーラ）→ push → PR（`.github/pull_request_template.md` に沿って、確認方法を具体的に）
4. `pr-reviewer` サブエージェントにレビューさせ、PR にインラインコメントを付けさせる
5. `[must]` / `[should]` を修正し、対応内容を PR にコメントで返す。見送るものは理由と、必要なら docs の「既知の制約」に記録
6. CI がすべて green になってから squash マージ（merge commit は無効）。ユーザーがマージを任せていない場合はマージしない
   - `main` はブランチ保護済み（PR 必須・必須チェック全通過・ブランチが最新であること・管理者も例外なし・線形履歴）。PR ブランチの更新は rebase + force push ではなく `main` のマージで行う

`.claude/settings.json` の deny ルールはコマンド文字列の前方一致によるガードレールで、書き方を変えれば回避できる。`main` への push や `--admin` マージを避けるのは、ルールの有無にかかわらず守ること。

## 実装メモ

- エラーは `fmt.Errorf("...: %w", err)` でラップし、比較は `errors.Is/As`
- `//nolint` には必ず理由を書く
- コメント・識別子は英語、docs と PR は日本語
