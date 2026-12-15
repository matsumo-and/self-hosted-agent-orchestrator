#!/bin/sh
# Fake `gh api` for tests. Records its arguments in $FAKE_DIR/args and prints
# $FAKE_DIR/page-N for issue listings (N from page=N) or $FAKE_DIR/perm-LOGIN
# for permission lookups.
printf '%s\n' "$@" >>"$FAKE_DIR/args"
[ -n "${FAKE_FAIL:-}" ] && { echo "HTTP 404: Not Found" >&2; exit 1; }
for a in "$@"; do
  case "$a" in
    repos/*/collaborators/*/permission) login=${a%/permission}; login=${login##*/}; cat "$FAKE_DIR/perm-$login"; exit ;;
    page=*) page=${a#page=} ;;
  esac
done
cat "$FAKE_DIR/page-${page:-1}" 2>/dev/null || echo '[]'
