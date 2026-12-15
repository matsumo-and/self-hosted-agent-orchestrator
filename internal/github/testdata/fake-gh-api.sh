#!/bin/sh
# Fake `gh api` for ListIssues tests: records its arguments and prints $FAKE_ISSUES.
printf '%s\n' "$@" >"$FAKE_ARGS"
[ -n "${FAKE_FAIL:-}" ] && { echo "HTTP 404: Not Found" >&2; exit 1; }
cat "$FAKE_ISSUES"
