#!/usr/bin/env bash
# Builds the orchestrator and the web UI, installs them under $ORCH_HOME/app and
# (unless --no-load) registers both as launchd user agents.
#
#   scripts/install.sh            build, install, (re)load the launchd jobs
#   scripts/install.sh --no-load  build and install only (render plists, do not load)
#
# Data (database, logs, worktrees, backups) under $ORCH_HOME is never touched.
# Settings and the API token live in $ORCH_HOME/orchestrator.env (mode 600),
# created on first install; edit it and run the script again to apply.
set -euo pipefail

LOAD=1
for a in "$@"; do
  case "$a" in
    --no-load) LOAD=0 ;;
    -h | --help) sed -n '2,10p' "$0"; exit 0 ;;
    *) echo "unknown option: $a" >&2; exit 2 ;;
  esac
done

ROOT=$(cd "$(dirname "$0")/.." && pwd)
ORCH_HOME=${ORCH_HOME:-$HOME/agent-orchestrator}
APP_DIR=$ORCH_HOME/app
ENV_FILE=$ORCH_HOME/orchestrator.env
LAUNCH_DIR=${LAUNCH_AGENTS_DIR:-$HOME/Library/LaunchAgents}
WEB_PORT=${WEB_PORT:-3000}
LABELS=(com.agent-orchestrator.api com.agent-orchestrator.web)

log() { printf '\033[1m==> %s\033[0m\n' "$*"; }
need() { command -v "$1" >/dev/null || { echo "missing required command: $1" >&2; exit 1; }; }
need go
need node
need pnpm
need git

NODE=$(command -v node)
mkdir -p "$ORCH_HOME/logs"
chmod 700 "$ORCH_HOME"

# --- build into a staging directory, then swap --------------------------------
STAGE=$(mktemp -d "$ORCH_HOME/app.new.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT
VERSION=$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)

log "build orchestrator ($VERSION)"
mkdir -p "$STAGE/bin"
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$VERSION" -o "$STAGE/bin/orchestrator" ./cmd/orchestrator)

log "build web UI"
(cd "$ROOT/web" && pnpm install --frozen-lockfile --silent && NEXT_TELEMETRY_DISABLED=1 pnpm build >/dev/null)
cp -R "$ROOT/web/.next/standalone" "$STAGE/web"
mkdir -p "$STAGE/web/.next"
cp -R "$ROOT/web/.next/static" "$STAGE/web/.next/static"
[ -d "$ROOT/web/public" ] && cp -R "$ROOT/web/public" "$STAGE/web/public"
# Standalone output copies .env files next to server.js; the UI needs none.
rm -f "$STAGE/web/.env" "$STAGE/web/.env.production"
[ -f "$STAGE/web/server.js" ] || { echo "standalone build missing server.js" >&2; exit 1; }

# Stop the jobs before replacing the files they run from. Agents keep running
# (ORCH_SHUTDOWN_MODE=detach) and are adopted when the API job starts again.
stop_job() {
  launchctl bootout "gui/$(id -u)/$1" 2>/dev/null || return 0
  for _ in $(seq 140); do # ExitTimeOut is 60s
    launchctl print "gui/$(id -u)/$1" >/dev/null 2>&1 || return 0
    sleep 0.5
  done
  echo "$1 did not stop" >&2
  exit 1
}
if [ "$LOAD" = 1 ]; then
  for label in "${LABELS[@]}"; do stop_job "$label"; done
elif launchctl print "gui/$(id -u)/${LABELS[1]}" >/dev/null 2>&1; then
  echo "note: the web job is running from the replaced files; run without --no-load to restart it" >&2
fi

rm -rf "$APP_DIR.old"
[ -d "$APP_DIR" ] && mv "$APP_DIR" "$APP_DIR.old"
mv "$STAGE" "$APP_DIR"
trap - EXIT
rm -rf "$APP_DIR.old"

# --- settings -------------------------------------------------------------------
if [ ! -f "$ENV_FILE" ]; then
  log "create $ENV_FILE"
  ts_origin=""
  if command -v tailscale >/dev/null; then
    dns=$(tailscale status --json 2>/dev/null | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{try{process.stdout.write((JSON.parse(s).Self.DNSName||"").replace(/\.$/,""))}catch{}})' || true)
    [ -n "$dns" ] && ts_origin=",https://$dns"
  fi
  (
    umask 077
    cat >"$ENV_FILE" <<ENV
# agent-orchestrator settings (see .env.example in the repository for all keys).
ORCH_API_TOKEN=$(openssl rand -hex 24)
ORCH_ALLOWED_REPO_ROOTS=$HOME/src
ORCH_ALLOWED_ORIGINS=http://localhost:$WEB_PORT,http://127.0.0.1:$WEB_PORT$ts_origin
# Plain-http access on this machine only; tailscale serve provides HTTPS.
ORCH_COOKIE_SECURE=false
ORCH_CLAUDE_BIN=$(command -v claude || echo claude)
ORCH_GH_BIN=$(command -v gh || echo gh)
# Tailscale logins allowed to sign in through tailscale serve (comma separated).
# ORCH_TAILSCALE_USERS=you@example.com
ENV
  )
  echo "   the API token is in $ENV_FILE (keep it private)"
fi
chmod 600 "$ENV_FILE"

# --- launchd ----------------------------------------------------------------------
# launchd starts jobs with a minimal PATH: include the tools the jobs run.
path_dirs=""
for bin in node git claude gh; do
  p=$(command -v "$bin" 2>/dev/null) || continue
  d=$(dirname "$p")
  case ":$path_dirs:" in *":$d:"*) ;; *) path_dirs="${path_dirs:+$path_dirs:}$d" ;; esac
done
JOB_PATH="${path_dirs:+$path_dirs:}/usr/bin:/bin:/usr/sbin:/sbin"

# esc escapes a value for XML, then for a sed replacement (& | \).
esc() {
  printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' | sed -e 's/[\\&|]/\\&/g'
}

render() { # template output
  sed -e "s|@APP_DIR@|$(esc "$APP_DIR")|g" -e "s|@ORCH_HOME@|$(esc "$ORCH_HOME")|g" \
    -e "s|@ENV_FILE@|$(esc "$ENV_FILE")|g" -e "s|@PATH@|$(esc "$JOB_PATH")|g" \
    -e "s|@NODE@|$(esc "$NODE")|g" -e "s|@WEB_PORT@|$(esc "$WEB_PORT")|g" "$1" >"$2"
  plutil -lint -s "$2"
}

mkdir -p "$LAUNCH_DIR"
for label in "${LABELS[@]}"; do
  render "$ROOT/deploy/launchd/$label.plist.tmpl" "$LAUNCH_DIR/$label.plist"
done
log "rendered launchd jobs in $LAUNCH_DIR"

if [ "$LOAD" = 1 ]; then
  for label in "${LABELS[@]}"; do
    launchctl bootstrap "gui/$(id -u)" "$LAUNCH_DIR/$label.plist"
  done
  listen=$(sed -n 's/^ORCH_LISTEN=//p' "$ENV_FILE" | tail -1)
  listen=${listen:-127.0.0.1:8080}
  log "waiting for the API on $listen"
  for _ in $(seq 60); do
    curl -sf "http://$listen/api/healthz" >/dev/null && break
    sleep 0.5
  done
  curl -sf "http://$listen/api/healthz" >/dev/null || { echo "API did not come up; see $ORCH_HOME/logs/api.log" >&2; exit 1; }
  log "running: UI http://127.0.0.1:$WEB_PORT  (logs: $ORCH_HOME/logs)"
  echo "   expose it to your tailnet with scripts/tailscale-serve.sh"
fi
