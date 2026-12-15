#!/bin/sh
# Fake gh CLI for tests. Supports `pr list --head B ...` and `pr create ... --head B ...`.
# State lives next to the origin remote (a local bare repository):
#   $origin/fake-prs/<branch>       URL of the open PR for <branch>
#   $origin/fake-prs/<branch>.body  the body file of the PR
#   $origin/fake-gh-mode            optional: fail | createthenfail | listfail | hang
set -eu
origin=$(git remote get-url origin)
state="$origin/fake-prs"
mkdir -p "$state"
mode=$(cat "$origin/fake-gh-mode" 2>/dev/null || true)

[ "${1:-}" = pr ] || { echo "fake gh: unsupported command $*" >&2; exit 2; }
sub=${2:-}
shift 2
head="" body=""
while [ $# -gt 0 ]; do
  case "$1" in
    --head) head=$2; shift 2 ;;
    --head=*) head=${1#--head=}; shift ;;
    --repo=*) echo "${1#--repo=}" >"$state/last-repo"; shift ;;
    --body-file) body=$2; shift 2 ;;
    --body-file=*) body=${1#--body-file=}; shift ;;
    *) shift ;;
  esac
done
[ -n "$head" ] || { echo "fake gh: --head required" >&2; exit 2; }
key=$(printf '%s' "$head" | tr '/' '_')

case "$sub" in
  list)
    [ "$mode" = listfail ] && { echo "HTTP 401: Bad credentials" >&2; exit 1; }
    cat "$state/$key" 2>/dev/null || true
    ;;
  create)
    [ "$mode" = fail ] && { echo "GraphQL: Head sha can't be blank" >&2; exit 1; }
    [ "$mode" = hang ] && { echo "$$" >"$state/hang.pid"; sleep 30; }
    git --git-dir="$origin" rev-parse --verify --quiet "refs/heads/$head" >/dev/null \
      || { echo "pull request create failed: branch $head not pushed" >&2; exit 1; }
    [ -f "$state/$key" ] && { echo "a pull request for branch \"$head\" already exists" >&2; exit 1; }
    n=1
    for f in "$state"/*; do case "$f" in *.body|*'*') ;; *) n=$((n + 1)) ;; esac; done
    echo "https://github.com/o/r/pull/$n" >"$state/$key"
    cp "$body" "$state/$key.body"
    echo "Creating draft pull request for $head into main" >&2
    [ "$mode" = createthenfail ] && { echo "unexpected EOF" >&2; exit 1; }
    cat "$state/$key"
    ;;
  *) echo "fake gh: unsupported pr $sub" >&2; exit 2 ;;
esac
