#!/usr/bin/env bash
# End-to-end check of the orchestrator binary against its HTTP API.
#
#   scripts/e2e.sh              # fake agent CLI: free, deterministic, runs in CI
#   E2E_RUNTIME=real scripts/e2e.sh
#                               # real `claude` CLI: costs money (~$0.2 with sonnet),
#                               # runs only the "complete" scenario
#
# Scenarios (fake): complete, fail, cancel, crash-recovery.
# Each one asserts on task state, worktree isolation and process cleanup.
# Requires: go, git, curl, jq.
set -euo pipefail

RUNTIME=${E2E_RUNTIME:-fake}
case "$RUNTIME" in fake | real) ;; *)
  echo "E2E_RUNTIME must be 'fake' or 'real' (got '$RUNTIME')" >&2
  exit 2
  ;;
esac
PORT=${E2E_PORT:-18181}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/orch-e2e.XXXXXX")" && pwd -P) # resolve /var -> /private/var on macOS
TOKEN="e2e-$(openssl rand -hex 16)"
BASE="http://127.0.0.1:$PORT/api"
SERVER_PID=""

log() { printf '\033[1m==> %s\033[0m\n' "$*"; }
fail() {
  printf '\033[31mFAIL: %s\033[0m\n' "$*" >&2
  echo "--- server log (tail) ---" >&2
  tail -n 40 "$WORK/server.log" >&2 || true
  exit 1
}

cleanup() {
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [ "${E2E_KEEP:-}" = 1 ]; then echo "kept: $WORK"; else rm -rf -- "$WORK"; fi
}
trap cleanup EXIT

for cmd in go git curl jq openssl; do
  command -v "$cmd" >/dev/null || fail "$cmd is required"
done
if curl -sf "$BASE/healthz" >/dev/null 2>&1; then
  fail "port $PORT is already in use (set E2E_PORT)"
fi

log "build"
(cd "$ROOT" && go build -o "$WORK/orchestrator" ./cmd/orchestrator)

log "demo repository"
mkdir -p "$WORK/src/demo"
git -C "$WORK/src/demo" init -q -b main
printf 'def add(a, b):\n    return a - b\n' >"$WORK/src/demo/calc.py"
git -C "$WORK/src/demo" add .
git -C "$WORK/src/demo" -c user.email=e2e@example.invalid -c user.name=e2e commit -qm init
# A local bare repository stands in for GitHub (pushes go here; the fake gh records PRs next to it).
git init -q --bare -b main "$WORK/origin.git"
git -C "$WORK/src/demo" remote add origin "$WORK/origin.git"
git -C "$WORK/src/demo" push -q origin main

export ORCH_HOME="$WORK/home" ORCH_API_TOKEN="$TOKEN" ORCH_LISTEN="127.0.0.1:$PORT"
export ORCH_ALLOWED_REPO_ROOTS="$WORK/src" ORCH_COOKIE_SECURE=false
if [ "$RUNTIME" = fake ]; then
  export ORCH_CLAUDE_BIN="$ROOT/internal/runtime/claudecode/testdata/fake-claude.sh"
  export ORCH_GH_BIN="$ROOT/internal/github/testdata/fake-gh.sh"
else
  export ORCH_CLAUDE_MODEL="${ORCH_CLAUDE_MODEL:-sonnet}" ORCH_DEFAULT_BUDGET_USD="${ORCH_DEFAULT_BUDGET_USD:-1}"
fi

start_server() {
  "$WORK/orchestrator" >>"$WORK/server.log" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 120); do
    curl -sf "$BASE/healthz" >/dev/null 2>&1 && return 0
    kill -0 "$SERVER_PID" 2>/dev/null || fail "server exited during startup"
    sleep 0.25
  done
  fail "server did not become healthy"
}

api() { curl -sf -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$@"; }

create_task() { # title instruction [research=true|false]
  api -d "$(jq -n --arg r "$REPO" --arg t "$1" --arg i "$2" --argjson rs "${3:-true}" \
    '{repository_id:$r, title:$t, instruction:$i, timeout_sec:600, research:$rs}')" "$BASE/tasks" | jq -r .id
}

field() { api "$BASE/tasks/$1" | jq -r "$2"; }

wait_for() { # task-id jq-condition timeout-seconds
  local deadline=$((SECONDS + $3))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(api "$BASE/tasks/$1" | jq -r "$2")" = true ] && return 0
    sleep 0.5
  done
  fail "task $1: timed out waiting for $2 (state=$(field "$1" .state))"
}

agent_pid() { # task-id -> pid of the latest execution, once recorded
  local pid=""
  for _ in $(seq 60); do
    pid=$(api "$BASE/tasks/$1/executions" | jq -r '.executions[-1].pid // empty')
    [ -n "$pid" ] && { echo "$pid"; return 0; }
    sleep 0.25
  done
  fail "task $1: agent pid was never recorded"
}

expect() { # task-id jq-filter expected
  local got
  got=$(field "$1" "$2")
  [ "$got" = "$3" ] || fail "task $1: $2 = '$got', want '$3'"
}

alive() { kill -0 "$1" 2>/dev/null; }

# A killed process may linger briefly (e.g. as a zombie until reaped).
gone() {
  for _ in $(seq 40); do
    alive "$1" || return 0
    sleep 0.25
  done
  return 1
}

assert_original_clean() {
  [ -z "$(git -C "$WORK/src/demo" status --porcelain)" ] || fail "original checkout was modified"
}

start_server
REPO=$(api -d "$(jq -n --arg p "$WORK/src/demo" '{local_path:$p}')" "$BASE/repositories" | jq -r .id)
[ -n "$REPO" ] && [ "$REPO" != null ] || fail "repository registration failed"

# --- complete -----------------------------------------------------------------
log "scenario: complete (research -> implement)"
if [ "$RUNTIME" = fake ]; then
  T=$(create_task "complete" "FAKE_MODE=ok")
else
  T=$(create_task "Fix add" "calc.py の add 関数が引き算になっているので足し算に直してください。テストは不要です。")
fi
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED" or .state == "CANCELLED"' 600
expect "$T" .state COMPLETED
WT=$(field "$T" .worktree_path)
case "$WT" in "$ORCH_HOME"/worktrees/*) ;; *) fail "worktree outside ORCH_HOME: $WT" ;; esac
# The orchestrator commits what the agent left (PRs are off: the worktree stays).
[ -z "$(git -C "$WT" status --porcelain)" ] || fail "delivery left the worktree dirty"
[ "$(git -C "$WT" rev-list --count origin/main..HEAD)" -ge 1 ] || fail "agent change was not committed"
[ "$(field "$T" .commit_sha)" = "$(git -C "$WT" rev-parse HEAD)" ] || fail "commit_sha does not match the branch head"
assert_original_clean
[ "$(api "$BASE/tasks/$T/logs" | jq '[.logs[] | select(.kind == "result")] | length')" -ge 2 ] || fail "expected a result line per phase"
[ -n "$(field "$T" .plan)" ] || fail "research plan was not stored"
PHASES=$(api "$BASE/tasks/$T/executions" | jq -r '[.executions[] | select(.kind == "agent") | "\(.phase):\(.status)"] | join(",")')
[ "$PHASES" = "RESEARCHING:succeeded,IMPLEMENTING:succeeded" ] || fail "executions: $PHASES"
STATES=$(api "$BASE/tasks/$T/events" | jq -r '[.events[] | .to_state // empty] | join(",")')
[ "$STATES" = "PENDING,RESEARCHING,IMPLEMENTING,CREATING_PR,COMPLETED" ] || fail "transitions: $STATES"
if [ "$RUNTIME" = real ]; then
  grep -q 'a + b' "$WT/calc.py" || fail "real agent did not fix calc.py"
  log "real run cost: \$$(field "$T" .cost_usd)"
  log "PASS (real)"
  exit 0
fi

# --- fail ---------------------------------------------------------------------
log "scenario: agent error"
T=$(create_task "fail" "FAKE_MODE=fail" false)
wait_for "$T" '.state == "FAILED"' 60
expect "$T" .error.code agent_error
T_FAIL=$T

# --- cancel -------------------------------------------------------------------
log "scenario: cancel a running task"
T=$(create_task "cancel" "FAKE_MODE=hang" false)
PID=$(agent_pid "$T")
alive "$PID" || fail "agent not running"
api -X POST "$BASE/tasks/$T/cancel" >/dev/null
wait_for "$T" '.state == "CANCELLED"' 60
gone "$PID" || fail "agent $PID survived cancel"

# --- crash recovery -----------------------------------------------------------
log "scenario: orchestrator crash while a task runs (agent is adopted)"
FAILED_T=$T_FAIL
crash_server() {
  kill -9 "$SERVER_PID"
  wait "$SERVER_PID" 2>/dev/null || true
  SERVER_PID=""
}
T=$(create_task "crash-live" "FAKE_MODE=slow" false)
PID=$(agent_pid "$T")
crash_server
alive "$PID" || fail "agent should outlive a crashed orchestrator"
start_server
grep -Eq 'adopted agent from previous run.*alive("?:|=)true' "$WORK/server.log" || fail "live agent was not adopted"
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED"' 60
expect "$T" .state COMPLETED
EXECS=$(api "$BASE/tasks/$T/executions" | jq -r '[.executions[] | select(.kind == "agent") | "\(.pid):\(.status)"] | join(",")')
[ "$EXECS" = "$PID:succeeded" ] || fail "expected the original agent to be adopted, not re-run: $EXECS"

log "scenario: agent finishes while the orchestrator is down"
T=$(create_task "crash-done" "FAKE_MODE=slow" false)
PID=$(agent_pid "$T")
crash_server
for _ in $(seq 60); do alive "$PID" || break; sleep 0.25; done
alive "$PID" && fail "agent $PID did not finish"
start_server
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED"' 30
expect "$T" .state COMPLETED
[ "$(api "$BASE/tasks/$T/executions" | jq '[.executions[] | select(.kind == "agent")] | length')" = 1 ] || fail "task was re-run automatically"
[ "$(api "$BASE/tasks/$T/logs" | jq '[.logs[] | select(.kind == "result")] | length')" = 1 ] || fail "result from the log was not applied exactly once"

log "scenario: retry a failed task"
api -X POST "$BASE/tasks/$FAILED_T/retry" >/dev/null
wait_for "$FAILED_T" '.attempt == 2 and .state != "PENDING"' 30
wait_for "$FAILED_T" '.state == "FAILED"' 60

log "scenario: verify feedback loop"
set_verify() {
  api -X PATCH -d "$(jq -n --arg v "$1" '{verify_command:$v}')" "$BASE/repositories/$REPO" >/dev/null || fail "could not set verify_command"
}
set_verify 'test -f fixed.txt || { echo "fixed.txt missing"; exit 1; }'
T=$(create_task "feedback" "FAKE_MODE=ok FAKE_FIX=2" false)
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED"' 60
expect "$T" .state COMPLETED
expect "$T" .iteration 1
KINDS=$(api "$BASE/tasks/$T/executions" | jq -r '[.executions[] | select(.kind != "git") | "\(.kind):\(.status)"] | join(",")')
[ "$KINDS" = "agent:succeeded,verify:failed,agent:succeeded,verify:succeeded" ] || fail "feedback executions: $KINDS"
api "$BASE/tasks/$T/logs" | jq -e '[.logs[] | select(.kind == "verify" and .content == "fixed.txt missing")] | length == 1' >/dev/null \
  || fail "verify output not in the task log"
set_verify ''

log "scenario: push and draft PR"
set_create_pr() {
  api -X PATCH -d "{\"create_pr\":$1}" "$BASE/repositories/$REPO" >/dev/null || fail "could not set create_pr"
}
set_create_pr true
T=$(create_task "deliver" "FAKE_MODE=ok" false)
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED"' 60
expect "$T" .state COMPLETED
case "$(field "$T" .pr_url)" in https://github.com/o/r/pull/*) ;; *) fail "no PR url: $(field "$T" .pr_url)" ;; esac
[ "$(git --git-dir="$WORK/origin.git" rev-parse "refs/heads/$(field "$T" .branch)")" = "$(field "$T" .commit_sha)" ] \
  || fail "pushed branch does not match commit_sha"
[ "$(field "$T" .worktree_removed_at)" != null ] || fail "worktree was not removed after the PR"
[ ! -e "$(field "$T" .worktree_path)" ] || fail "worktree directory still exists"
STATES=$(api "$BASE/tasks/$T/events" | jq -r '[.events[] | .to_state // empty] | join(",")')
[ "$STATES" = "PENDING,IMPLEMENTING,CREATING_PR,COMPLETED" ] || fail "transitions: $STATES"

log "scenario: approval before delivery"
api -X PATCH -d '{"require_approval":true}' "$BASE/repositories/$REPO" >/dev/null || fail "could not set require_approval"
T=$(create_task "approve" "FAKE_MODE=ok" false)
wait_for "$T" '.state == "WAITING_APPROVAL" or .state == "FAILED"' 60
expect "$T" .state WAITING_APPROVAL
BR=$(field "$T" .branch)
git --git-dir="$WORK/origin.git" rev-parse --verify --quiet "refs/heads/$BR" >/dev/null && fail "pushed before approval"
REVIEWED=$(api "$BASE/tasks/$T/diff" | jq -er 'select(.diff | length > 0) | .commit_sha') || fail "no diff to review"
api -X POST -d "{\"comment\":\"ok\",\"commit_sha\":\"$REVIEWED\"}" "$BASE/tasks/$T/approve" >/dev/null || fail "approve failed"
wait_for "$T" '.state == "COMPLETED" or .state == "FAILED"' 60
expect "$T" .state COMPLETED
[ "$(git --git-dir="$WORK/origin.git" rev-parse "refs/heads/$BR")" = "$(field "$T" .commit_sha)" ] || fail "approved commit not pushed"
R=$(create_task "reject" "FAKE_MODE=ok" false)
wait_for "$R" '.state == "WAITING_APPROVAL" or .state == "FAILED"' 60
api -X POST -d '{}' "$BASE/tasks/$R/reject" >/dev/null || fail "reject failed"
expect "$R" .error.code rejected
api -X PATCH -d '{"require_approval":false}' "$BASE/repositories/$REPO" >/dev/null
set_create_pr false
assert_original_clean

log "scenario: worktree cleanup refuses a dirty worktree"
CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $TOKEN" "$BASE/tasks/$FAILED_T/cleanup")
[ "$CODE" = 409 ] || fail "cleanup of a dirty worktree returned $CODE"

log "scenario: execution history across tasks"
TOTAL=$(api "$BASE/executions?limit=200" | jq '.executions | length')
[ "$TOTAL" -ge 7 ] || fail "expected the executions of every scenario, got $TOTAL"
api "$BASE/executions?status=failed" | jq -e '.executions | length > 0 and all(.status == "failed" and .task_title != "")' >/dev/null \
  || fail "status filter or task title missing"

log "PASS (fake)"
