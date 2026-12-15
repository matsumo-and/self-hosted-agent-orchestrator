#!/usr/bin/env bash
# Publishes the UI and API to your tailnet (HTTPS, tailnet members only; never
# Funnel). / goes to the Next.js UI and /api to the Go server. Then add the
# printed origin to ORCH_ALLOWED_ORIGINS and your login to ORCH_TAILSCALE_USERS
# in $ORCH_HOME/orchestrator.env and run scripts/install.sh again.
#
#   scripts/tailscale-serve.sh        configure
#   scripts/tailscale-serve.sh off    remove the configuration
set -euo pipefail
command -v tailscale >/dev/null || { echo "tailscale is not installed" >&2; exit 1; }
WEB_PORT=${WEB_PORT:-3000}
API_PORT=${API_PORT:-8080}

if [ "${1:-}" = off ]; then
  tailscale serve --https=443 --set-path=/api off || true
  tailscale serve --https=443 off || true
  exit 0
fi
tailscale serve --bg --https=443 "http://127.0.0.1:$WEB_PORT"
# The Go server accepts /api/... whether or not serve strips the mount point.
tailscale serve --bg --https=443 --set-path=/api "http://127.0.0.1:$API_PORT"
tailscale serve status
dns=$(tailscale status --json | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>process.stdout.write(JSON.parse(s).Self.DNSName.replace(/\.$/,"")))')
echo
echo "origin: https://$dns"
echo "check:  curl -sf https://$dns/api/healthz"
