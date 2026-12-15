#!/bin/sh
# Minimal stand-in for the Claude Code CLI used in tests. Behaviour is driven by
# FAKE_MODE in the prompt (last argument): ok | okthenterm | fail | budget | hang | noresult.
for last; do :; done
sid=""
while [ $# -gt 0 ]; do
  case "$1" in --session-id|--resume) sid="$2"; shift ;; esac
  shift
done
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'","model":"fake","claude_code_version":"0.0.0","cwd":"'"$PWD"'"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"working on it"},{"type":"tool_use","name":"Edit","input":{"file_path":"a.txt"}}]}}'
echo "changed" > a.txt
echo '{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"ok"}]}]}}'
echo "note on stderr" >&2
case "$last" in
  *FAKE_MODE=fail*) echo '{"type":"result","subtype":"error_during_execution","is_error":true,"total_cost_usd":0.2,"session_id":"'"$sid"'","result":null,"errors":["boom"],"num_turns":2}'; exit 1 ;;
  *FAKE_MODE=budget*) echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.5,"session_id":"'"$sid"'","result":null,"errors":["Reached maximum budget"],"num_turns":1}'; exit 1 ;;
  *FAKE_MODE=hang*) trap '' TERM; sleep 30 ;;
  *FAKE_MODE=noresult*) exit 2 ;;
  *FAKE_MODE=okthenterm*) echo '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.1,"session_id":"'"$sid"'","result":"done","num_turns":1}'; exit 143 ;;
  *) echo '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.1234,"session_id":"'"$sid"'","result":"done!","num_turns":3}' ;;
esac
