# 運用（Phase 5：常駐化）

Mac mini で Orchestrator を launchd のユーザーエージェントとして常駐させ、Tailscale の tailnet 内からだけ使えるようにする手順。

## 構成

| ジョブ | 中身 | listen |
|---|---|---|
| `com.agent-orchestrator.api` | `$ORCH_HOME/app/bin/orchestrator`（Go） | `127.0.0.1:8080` |
| `com.agent-orchestrator.web` | `node $ORCH_HOME/app/web/server.js`（Next.js standalone） | `127.0.0.1:3000` |

- どちらも `KeepAlive`（落ちたら再起動）、`ThrottleInterval` 10 秒、ログは `$ORCH_HOME/logs/{api,web}.log`。
- この Mac 上では `http://127.0.0.1:3000` で使える（Next が `/api` を Go に中継する）。外部からは `tailscale serve`（HTTPS、tailnet 内のみ。Funnel は使わない）経由：`/` → UI、`/api` → Go。
- 設定は `$ORCH_HOME/orchestrator.env`（mode 600。600 でなければ起動を拒否）。plist に秘密情報は入れない。`KEY=value` 形式で、値の後ろの ` # コメント` は無視する。Agent からは読めない（deny ルール `Read(**/orchestrator.env)`）。
- 同じ `ORCH_HOME` で 2 つ起動しないよう `data/orchestrator.lock` を取る（`make run` を launchd のジョブと同時に動かすと、後から起動した方がエラー終了する）。
- `ORCH_SHUTDOWN_MODE=detach`：再起動（アップグレード・クラッシュ）しても実行中の Agent は止めず、次の起動で引き継ぐ（Adopt）。

## インストール・アップグレード

```sh
make install        # = scripts/install.sh
```

1. Go バイナリと Next.js（standalone）をビルドし、`$ORCH_HOME/app` に入れ替える
2. 初回のみ `orchestrator.env` を作る（ランダムな API トークン、`claude` / `gh` の絶対パス、許可オリジン）
3. 動いているジョブを止め（終了を待つ。Agent は止めない）、アプリを入れ替える
4. `~/Library/LaunchAgents` に plist を生成（launchd の PATH に node / git / claude / gh のディレクトリを含める）し、`launchctl bootstrap` で読み込む
5. `/api/healthz` が応答するまで待つ

設定を変えたら `orchestrator.env` を編集して `make install` を再実行する（ビルドし直してジョブを再起動）。`--no-load` でビルドと plist 生成だけ行える。

前提：Go、Node.js、pnpm、git、Claude Code CLI（ログイン済み）、PR を作るなら gh（`gh auth login` 済み）。

## Tailscale

1. Tailscale をインストールしてログインする
2. `scripts/tailscale-serve.sh` を実行する（`/` と `/api` の serve 設定。表示された origin を控える）
3. `orchestrator.env` に以下を追加して `make install`
   ```sh
   ORCH_ALLOWED_ORIGINS=http://localhost:3000,http://127.0.0.1:3000,https://<machine>.<tailnet>.ts.net
   ORCH_TAILSCALE_USERS=you@example.com
   ORCH_COOKIE_SECURE=true
   ```
4. tailnet 内の端末から `https://<machine>.<tailnet>.ts.net` を開く。allowlist のユーザーはトークン入力なしで使える（それ以外はトークンでログイン）

`scripts/tailscale-serve.sh off` で serve 設定を外す。serve が `/api` のマウントパスを取り除くかどうかに関わらず、Go 側は `/api/...` と `/...` の両方を受け付ける。

## 同時実行数

- 初期値は `ORCH_MAX_WORKERS`（1〜16。範囲外は起動エラー）。UI（タスク一覧の Worker セレクタ）で変更すると DB の `settings.max_workers` に保存され、以後は env より優先される（起動時に `using the concurrency limit set from the UI` をログに出す）。
- env の値に戻すには、ジョブを止めて `sqlite3 "$ORCH_HOME/data/orchestrator.db" "DELETE FROM settings WHERE key='max_workers'"` を実行してから起動する（または UI で同じ値にする）。
- リポジトリごとの上限はリポジトリ画面の「同時実行数の上限」（0 は全体の上限のみ）。

## バックアップ

- 起動時と以後 1 時間ごとに確認し、最新のスナップショットが 24 時間より古ければ `VACUUM INTO` で `$ORCH_HOME/backups/orchestrator-<UTC 時刻>.db`（mode 600）を作る。`ORCH_BACKUP_KEEP`（既定 7、0 で無効）個を超えた古いものから削除する。
- 復元：ジョブを止めて（`make uninstall` または `launchctl bootout gui/$(id -u)/com.agent-orchestrator.api`）、`$ORCH_HOME/data/orchestrator.db`（と `-wal` / `-shm`）をスナップショットで置き換え、`make install`。
- ログファイル（`data/logs`）と worktree はバックアップに含まれない。

## ログ

- `$ORCH_HOME/logs/api.log`（JSON）、`web.log`。launchd はローテーションしないので、必要なら `newsyslog`（`/etc/newsyslog.d/`、要 sudo）で回す。
- タスクの実行ログは DB と `data/logs/`（`ORCH_LOG_RETENTION_DAYS` で削除）。

## アンインストール

```sh
make uninstall      # ジョブと plist を削除。$ORCH_HOME のデータは残す
```

実行中の Agent は止めない（最後まで動き、次に起動したとき結果を取り込む）。止めたい場合は先に UI からキャンセルする。
