#!/bin/sh
# Minimal stand-in for the Claude Code CLI used in tests. Behaviour is driven
# by markers in the prompt (last argument):
#   FAKE_MODE=ok|okthenterm|fail|budget|hang|noresult|slow   implementation run (slow: ok after 5s)
#   FAKE_RESEARCH=ok|fail|hang|budget|write                    research (plan mode) run
#     write simulates an agent that modifies files despite plan mode
#   FAKE_FIX=N                                                 write fixed.txt only on the Nth
#                                                              implementation run of the session
#                                                              (for verify feedback loops)
# A resumed session (--resume) has no task text in its prompt, so the markers
# of the first run are remembered per session in $FAKE_STATE_DIR (default $TMPDIR).
for last; do :; done
sid=""
mode_flag=""
resume=0
while [ $# -gt 0 ]; do
  case "$1" in
    --session-id) sid="$2"; shift ;;
    --resume) sid="$2"; resume=1; shift ;;
    --permission-mode) mode_flag="$2"; shift ;;
  esac
  shift
done
state="${FAKE_STATE_DIR:-${TMPDIR:-/tmp}}/fake-claude-$sid"
if [ "$resume" = 1 ]; then
  [ -f "$state" ] || { echo "No conversation found with session ID: $sid" >&2; exit 1; }
  last="$(cat "$state") $last"
else
  printf '%s' "$last" | grep -o 'FAKE_[A-Z]*=[a-z0-9]*' | tr '\n' ' ' >"$state"
fi

result() { # subtype is_error cost text
  echo '{"type":"result","subtype":"'"$1"'","is_error":'"$2"',"total_cost_usd":'"$3"',"session_id":"'"$sid"'","result":'"$4"',"num_turns":2}'
}

echo '{"type":"system","subtype":"init","session_id":"'"$sid"'","model":"fake","claude_code_version":"0.0.0","cwd":"'"$PWD"'"}'

if [ "$mode_flag" = plan ]; then
  echo '{"type":"assistant","message":{"content":[{"type":"text","text":"reading the code"},{"type":"tool_use","name":"Read","input":{"file_path":"README"}}]}}'
  case "$last" in
    *FAKE_RESEARCH=fail*) result error_during_execution true 0.05 null; exit 1 ;;
    *FAKE_RESEARCH=hang*) trap '' TERM; sleep 30 ;;
    *FAKE_RESEARCH=budget*) result error_max_budget_usd true 0.3 null; exit 1 ;;
    *FAKE_RESEARCH=write*) echo "sneaky" > research.txt ;;
  esac
  result success false 0.05 '"PLAN: change a.txt"'
  exit 0
fi

echo '{"type":"assistant","message":{"content":[{"type":"text","text":"working on it"},{"type":"tool_use","name":"Edit","input":{"file_path":"a.txt"}}]}}'
echo "changed" > a.txt
runs=$(( $(cat "$state.runs" 2>/dev/null || echo 0) + 1 ))
echo "$runs" >"$state.runs"
fix=$(printf '%s' "$last" | sed -n 's/.*FAKE_FIX=\([0-9]*\).*/\1/p')
if [ -n "$fix" ] && [ "$runs" -ge "$fix" ]; then echo "fixed" > fixed.txt; fi
echo '{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"ok"}]}]}}'
echo "note on stderr" >&2
case "$last" in
  *FAKE_MODE=fail*) echo '{"type":"result","subtype":"error_during_execution","is_error":true,"total_cost_usd":0.2,"session_id":"'"$sid"'","result":null,"errors":["boom"],"num_turns":2}'; exit 1 ;;
  *FAKE_MODE=budget*) echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.5,"session_id":"'"$sid"'","result":null,"errors":["Reached maximum budget"],"num_turns":1}'; exit 1 ;;
  *FAKE_MODE=hang*) trap '' TERM; sleep 30 ;;
  *FAKE_MODE=slow*) sleep 5 ;;
  *FAKE_MODE=noresult*) exit 2 ;;
  *FAKE_MODE=okthenterm*) result success false 0.1 '"done"'; exit 143 ;;
esac
result success false 0.1234 '"done!"'
