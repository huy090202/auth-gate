#!/usr/bin/env bash
# Hermetic test for render-policy.sh and the policy templates it renders. No AWS call is made.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
render="$root/scripts/setup-and-deploy/render-policy.sh"
fail=0
bad() { echo "FAIL: $*" >&2; fail=1; }

# render <stage> <file>: the rendered policy, or a FAIL line if the renderer did not exit 0.
check_one() {
  local stage="$1" other="$2" file="$3" rendered strings
  rendered="$("$render" "$stage" "$root/infra/$file")" || { bad "$stage $file: render failed"; return; }
  strings="$(jq -r '[.. | strings] | .[]' <<<"$rendered")"

  # Why: one stray wildcard lets stg's CI change prod. Every auth-gate name must carry its own
  # stage and never the other one. The tag value "auth-gate" and the shared boundary are the only
  # names that carry no stage by design.
  while IFS= read -r s; do
    case "$s" in *auth-gate*) ;; *) continue ;; esac
    [ "$s" = auth-gate ] && continue
    case "$s" in */auth-gate-boundary) continue ;; esac
    case "$s" in *"$stage"*) ;; *) bad "$stage $file: no stage in: $s" ;; esac
    case "$s" in *"$other"*) bad "$stage $file: foreign stage in: $s" ;; esac
  done <<<"$strings"

  # Why: the old patterns matched every stage. A bare wildcard right after the prefix is that bug.
  if grep -E 'auth-gate-\*|/credo/auth-gate/\*|auth-gate-(console|portal|waf)-\*' <<<"$strings" >/dev/null; then
    bad "$stage $file: bare wildcard"
  fi

  # Why: IAM refuses a policy of 6144 characters or more, and the deploy would fail late.
  [ "${#rendered}" -lt 6144 ] || bad "$stage $file: ${#rendered} characters"

  # Why: a key or distribution right that checks only app=auth-gate reaches the other stage's.
  # jq prints the tag kind of every app condition that has no matching stage sibling.
  local bare
  bare="$(jq -r --arg st "$stage" '
    .Statement[] | select(.Condition) | .Condition[] as $c
    | ["aws:ResourceTag", "aws:RequestTag"][] as $p
    | select($c | has($p + "/app"))
    | select(($c[$p + "/stage"] // "") != $st) | $p' <<<"$rendered")"
  [ -z "$bare" ] || bad "$stage $file: app tag without stage=$stage ($bare)"
}

for pair in "stg prod" "prod stg"; do
  read -r stage other <<<"$pair"
  check_one "$stage" "$other" deployer-policy.json
  check_one "$stage" "$other" deployer-policy-edge.json
done
check_one prod stg ops-policy.json

# Why: a typo like ${STAG} must stop the script, or it would ship a policy with a literal placeholder.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
# shellcheck disable=SC2016 # literal placeholder
echo '{"Resource":"arn:x/${OTHER}"}' >"$tmp/unknown.json"
echo '{"Resource":' >"$tmp/broken.json"
if "$render" stg "$tmp/unknown.json" >/dev/null 2>&1; then bad "unknown placeholder accepted"; fi
if "$render" stg "$tmp/broken.json" >/dev/null 2>&1; then bad "invalid JSON accepted"; fi

exit "$fail"
