#!/usr/bin/env bash
# Stops and removes the launchd jobs. Data under $ORCH_HOME (database, logs,
# worktrees, backups, orchestrator.env) is kept; delete it yourself if wanted.
# Agents that are running keep running until they finish (they are detached).
set -euo pipefail
LAUNCH_DIR=${LAUNCH_AGENTS_DIR:-$HOME/Library/LaunchAgents}
for label in com.agent-orchestrator.api com.agent-orchestrator.web; do
  launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
  rm -f "$LAUNCH_DIR/$label.plist"
done
echo "launchd jobs removed; data in ${ORCH_HOME:-$HOME/agent-orchestrator} is kept"
