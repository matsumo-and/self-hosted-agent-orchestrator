@AGENTS.md

## このプロジェクトの Web 固有ルール

- UI は Client Components から同一オリジンの `/api`（Go）を呼ぶだけ。Route Handler や Server Actions に API ロジックを書かない
- `cacheComponents` が有効なため、離れたルートは `<Activity>` で hidden のまま保持される（state と DOM が残り、effect だけ再実行される）。SSE の再接続やフォームのリセット、ログアウト時のデータ破棄はこれを前提に書く（`node_modules/next/dist/docs/app/guides/preserving-ui-state.md`）
- `useParams` / `usePathname` などのクライアントフックは Suspense 境界の内側で使う
- タスクの状態は `version` で新旧を比べる（`newerTask`）。SSE・fetch 応答・POST 応答のどれでも古い値で上書きしない
- Agent の出力は React のテキストとしてのみ描画する（`dangerouslySetInnerHTML` 禁止）。トークンを URL・localStorage・ログに出さない
- 外部フォント・CDN を使わない（外部ネットワーク不要で動くこと）
