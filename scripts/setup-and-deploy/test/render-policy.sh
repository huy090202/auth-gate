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
  # stage and never the other one. The tag value "auth-gate" and stg's boundary ARN are the only
  # names that carry no stage by design.
  while IFS= read -r s; do
    case "$s" in *auth-gate*) ;; *) continue ;; esac
    [ "$s" = auth-gate ] && continue
    # stg's boundary keeps its original name, so it is the one name without a stage.
    [ "$s" = "arn:aws:iam::826113468815:policy/auth-gate-boundary" ] && [ "$stage" = stg ] && continue
    case "$s" in *"$stage"*) ;; *) bad "$stage $file: no stage in: $s" ;; esac
    case "$s" in *"$other"*) bad "$stage $file: foreign stage in: $s" ;; esac
  done <<<"$strings"

  # Why: the old patterns matched every stage. A bare wildcard right after the prefix is that bug.
  if grep -E 'auth-gate-\*|/credo/auth-gate/\*|auth-gate-(console|portal|waf)-\*' <<<"$strings" >/dev/null; then
    bad "$stage $file: bare wildcard"
  fi

  # Why: IAM refuses a policy of 6144 characters or more, and the deploy would fail late.
  [ "${#rendered}" -lt 6144 ] || bad "$stage $file: ${#rendered} characters"

  # Why: a deployer that may attach a boundary of another stage could make roles that reach it.
  local boundary
  boundary="arn:aws:iam::826113468815:policy/auth-gate-boundary"
  [ "$stage" = stg ] || boundary="$boundary-$stage"
  if [ "$file" = deployer-policy.json ]; then
    jq -e --arg b "$boundary" '[.Statement[].Condition.StringEquals["iam:PermissionsBoundary"]? // empty] | length > 0 and all(. == $b)' \
      <<<"$rendered" >/dev/null || bad "$stage $file: boundary condition is not $boundary"
  fi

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

# covered <stage> <file> <arn>...: each ARN must match a Resource pattern of the render. IAM's *
# is a glob, so case does the matching.
# Why: moving to per-stage patterns once dropped ":*" from log-group ARNs and silently removed a
# right. The ARNs are the real names the templates in infra/ create.
covered() {
  local stage="$1" file="$2" rendered patterns arn p hit
  shift 2
  rendered="$("$render" "$stage" "$root/infra/$file")"
  patterns="$(jq -r '[.Statement[].Resource | strings, arrays[]] | .[] | select(. != "*")' <<<"$rendered")"
  for arn in "$@"; do
    hit=0
    while IFS= read -r p; do
      # shellcheck disable=SC2254 # the pattern is the point
      case "$arn" in $p) hit=1; break ;; esac
    done <<<"$patterns"
    [ "$hit" = 1 ] || bad "$stage $file: not covered: $arn"
  done
}

# arn <service> <rest>: an ARN in the account and region of the templates (IAM has no region).
arn() { if [ "$1" = iam ]; then echo "arn:aws:iam::826113468815:$2"; else echo "arn:aws:$1:ap-southeast-1:826113468815:$2"; fi; }

for st in stg prod; do
  covered "$st" deployer-policy.json \
    "$(arn lambda "function:auth-gate-$st-verify")" "$(arn lambda "function:auth-gate-$st-verify:live")" \
    "$(arn lambda "function:auth-gate-console-$st")" "$(arn lambda "function:auth-gate-portal-$st")" \
    "$(arn logs "log-group:/aws/lambda/auth-gate-$st-verify")" "$(arn logs "log-group:/aws/lambda/auth-gate-console-$st")" \
    "$(arn logs "log-group:/aws/lambda/auth-gate-console-$st:*")" "$(arn logs "log-group:/aws/lambda/auth-gate-portal-$st:*")" \
    "$(arn dynamodb "table/auth-gate-portal-$st")" "$(arn kms "alias/auth-gate-$st")" \
    "$(arn ssm "parameter/credo/auth-gate-console/$st/key")" "$(arn iam "role/auth-gate-console-$st-ConsoleRole-X")" \
    "$(arn cloudformation "stack/auth-gate-waf-$st/id")"
  # One real ARN per resource each role policy names in template.yaml, console.yaml and portal.yaml.
  covered "$st" role-boundary.json \
    "$(arn logs "log-group:/aws/lambda/auth-gate-$st-verify")" \
    "$(arn logs "log-group:/aws/lambda/auth-gate-console-$st")" "$(arn logs "log-group:/aws/lambda/auth-gate-console-$st:*")" \
    "$(arn logs "log-group:/aws/lambda/auth-gate-portal-$st")" "$(arn logs "log-group:/aws/lambda/auth-gate-portal-$st:*")" \
    "$(arn dynamodb "table/auth-gate-$st")" "$(arn dynamodb "table/auth-gate-console-$st")" "$(arn dynamodb "table/auth-gate-portal-$st")" \
    "$(arn ssm "parameter/credo/auth-gate/$st/key")" "$(arn ssm "parameter/credo/auth-gate-console/$st/key")" \
    "$(arn ssm "parameter/credo/auth-gate-portal/$st/key")" \
    "arn:aws:s3:::auth-gate-portal-$st-avatars-826113468815/avatars/x" "arn:aws:s3:::auth-gate-portal-$st-avatars-826113468815/pending/x" \
    "arn:aws:s3:::auth-gate-console-$st-avatars-826113468815/avatars/x" "arn:aws:s3:::auth-gate-console-$st-avatars-826113468815/pending/x"
done
covered prod ops-policy.json \
  "arn:aws:dynamodb:ap-southeast-1:826113468815:table/auth-gate-console-prod/backup/b1" \
  "arn:aws:sns:ap-southeast-1:826113468815:auth-gate-alarms-prod" "arn:aws:sns:ap-southeast-1:826113468815:auth-gate-alarms-prod:sub-id" \
  "arn:aws:cloudwatch:ap-southeast-1:826113468815:alarm:auth-gate-prod-verify-5xx" \
  "arn:aws:logs:ap-southeast-1:826113468815:log-group:/aws/lambda/auth-gate-portal-prod:*"

for pair in "stg prod" "prod stg"; do
  read -r stage other <<<"$pair"
  check_one "$stage" "$other" deployer-policy.json
  check_one "$stage" "$other" deployer-policy-edge.json
done
check_one prod stg ops-policy.json
check_one stg prod role-boundary.json
check_one prod stg role-boundary.json

# Why: a typo like ${STAG} must stop the script, or it would ship a policy with a literal placeholder.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
# shellcheck disable=SC2016 # literal placeholder
echo '{"Resource":"arn:x/${OTHER}"}' >"$tmp/unknown.json"
echo '{"Resource":' >"$tmp/broken.json"
if "$render" stg "$tmp/unknown.json" >/dev/null 2>&1; then bad "unknown placeholder accepted"; fi
if "$render" stg "$tmp/broken.json" >/dev/null 2>&1; then bad "invalid JSON accepted"; fi

exit "$fail"
