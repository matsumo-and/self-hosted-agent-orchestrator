# self-hosted-agent-orchestrator

Mac mini 上で 24 時間稼働する、個人用 AI 開発エージェント基盤。
ブラウザからタスクを投入すると、Go の Orchestrator が専用 Git worktree 内で Claude Code CLI を起動し、
調査・実装・検証・Pull Request 作成までを自律実行する（マージは人間が行う）。

> **Status:** Phase 1（最小 Task Runner）。API と Web UI（タスク投入・一覧・ライブログ・キャンセル/リトライ・リポジトリ登録）が動作。

## 構成

```
Browser ──(Tailscale)──▶ Next.js (web/)        UI のみ
                    └──▶ Go Orchestrator (/api) Task Manager / State Machine / Scheduler /
                                               Worker Manager / Agent Runtime Adapter /
                                               Git Worktree Manager / GitHub / SQLite
                                                   │
                                                   ▼
                                            Claude Code CLI ──▶ Target repository (worktree)
```

## ドキュメント

| ドキュメント | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 環境調査結果、全体構成、技術選定、責務分離、Runtime Adapter、復旧設計、セキュリティ |
| [docs/state-machine.md](docs/state-machine.md) | タスク状態と遷移表 |
| [docs/database.md](docs/database.md) | SQLite スキーマ |
| [docs/api.md](docs/api.md) | HTTP API / SSE 仕様 |
| [docs/roadmap.md](docs/roadmap.md) | ディレクトリ構成、Phase 1 の範囲と完了条件、Phase 2〜6 |

## 開発

前提：Go 1.27+, Node.js 24 (LTS) + pnpm 10, Claude Code CLI（ログイン済み）, gh, git

```sh
cp .env.example .env            # ORCH_API_TOKEN を設定
set -a; . ./.env; set +a
make run        # Go API  : http://127.0.0.1:8080/api/healthz
make web-dev    # Next.js : http://127.0.0.1:3000  (/api は Go にプロキシ)
make check      # lint + test + web + E2E（偽 Agent）
make e2e-real   # 実 Claude Code CLI での E2E（課金あり・約 $0.2）
```

開発サーバーは loopback（127.0.0.1）だけで待ち受ける。別の端末から試すときは `http://<ホスト名>:3000` に直接アクセスせず、`scripts/tailscale-serve.sh` で HTTPS の tailnet URL を作り、そのオリジンを `ORCH_ALLOWED_ORIGINS` に、自分のログインを `ORCH_TAILSCALE_USERS` に追加する（許可していないオリジンからの操作は API が 403 で拒否する）。dev サーバーを tailnet の URL で開くときは、`ORCH_DEV_ALLOWED_HOSTS=<tailnet のホスト名> make web-dev` で起動する（Next.js は既定で localhost 以外からの HMR などの開発用リクエストを拒否する）。

API の簡単な使い方（CLI からは Bearer トークン）：

```sh
H="Authorization: Bearer $ORCH_API_TOKEN"
curl -H "$H" -d '{"local_path":"'$HOME'/src/myrepo"}' localhost:8080/api/repositories
curl -H "$H" -d '{"repository_id":"<id>","title":"Fix typo","instruction":"README の誤字を直して"}' localhost:8080/api/tasks
curl -N -H "$H" localhost:8080/api/tasks/<task-id>/stream   # ログを SSE で追う
```

ローカルの plain HTTP でブラウザから使う場合は `ORCH_COOKIE_SECURE=false` が必要。

## リポジトリの自動チェック

- **CI**：golangci-lint, `go test -race`, govulncheck, ESLint, tsc, `next build`, actionlint
- **Security**：Trivy（脆弱性・秘密情報・設定ミス、HIGH/CRITICAL で fail、週次実行）、
  CodeQL・Dependency Review（public リポジトリまたは GHAS 有効時）
- **Dependabot**：Go modules / npm / GitHub Actions を週次でグループ更新
- GitHub Actions はすべてコミット SHA で固定（Dependabot が更新）
