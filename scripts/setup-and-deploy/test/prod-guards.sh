#!/usr/bin/env bash
# Hermetic test for the prod guards (scripts/lib/prod-guards.sh): stub `aws` and `curl` first in
# PATH record every call. Nothing reaches AWS, and ~/.aws is never read.
# Why: these scripts delete data, and prod holds real users' factors. A refusal must happen before
# the first AWS call, and a purge must need both --prod and the words "purge prod".
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls"
unset AWS_ACCESS_KEY_ID
for tool in aws curl; do
  # shellcheck disable=SC2016
  printf '#!/usr/bin/env bash\necho "%s $*" >>"$CALLS"\nexit 0\n' "$tool" >"$tmp/bin/$tool"
  chmod +x "$tmp/bin/$tool"
done
export PATH="$tmp/bin:$PATH"

refusers=(
  setup-and-deploy/06-prune-clients.sh
  setup-and-deploy/07-prune-factors.sh
  setup-and-deploy/08-reset-data.sh
  perf/raise-app-limits.sh
)
purges=(setup-and-deploy/99-purge.sh console/purge.sh portal/purge.sh)

fail=0
# run <stage> <answer> <script> [args...]: sets rc and out; the call log is $CALLS.
run() {
  local stage="$1" answer="$2" script="$3"
  shift 3
  : >"$CALLS"
  rc=0
  out="$(printf '%s\n' "$answer" | STAGE="$stage" bash "$root/scripts/$script" "$@" 2>&1)" || rc=$?
}
check() { # check <name> <ok>
  if [ "$2" = 1 ]; then echo "ok   $1"; else echo "FAIL $1: rc=$rc out=$out calls=$(cat "$CALLS")"; fail=1; fi
}
refused() { [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; }

for s in "${refusers[@]}"; do
  run prod "" "$s"
  ok=0
  { refused && [[ "$out" == *"refuses stage prod"* ]]; } && ok=1
  check "refuses_prod $s" "$ok"
done
for s in "${purges[@]}"; do
  run prod "purge prod" "$s"
  ok=0
  { refused && [[ "$out" == *"needs --prod"* ]]; } && ok=1
  check "purge_prod_needs_flag $s" "$ok"

  run stg "auth-gate-stg" "$s" --prod
  ok=0
  { refused && [[ "$out" == *"STAGE=prod only"* ]]; } && ok=1
  check "purge_flag_needs_prod $s" "$ok"

  run prod "auth-gate-prod" "$s" --prod
  ok=0
  { refused && [[ "$out" == *"confirmation did not match"* ]]; } && ok=1
  check "purge_prod_wrong_words $s" "$ok"

  # Why: an empty answer or a closed stdin (a pipe, CI) must never count as consent on prod.
  run prod "" "$s" --prod
  ok=0
  { refused && [[ "$out" == *"confirmation did not match"* ]]; } && ok=1
  check "purge_prod_empty $s" "$ok"

  : >"$CALLS"
  rc=0
  out="$(STAGE=prod bash "$root/scripts/$s" --prod </dev/null 2>&1)" || rc=$?
  ok=0
  { refused && [[ "$out" == *"confirmation did not match"* ]]; } && ok=1
  check "purge_prod_eof $s" "$ok"

  run prod "purge prod" "$s" --prod
  ok=0
  { [ "$rc" -eq 0 ] && grep -q '^aws ' "$CALLS"; } && ok=1
  check "purge_prod_ok $s" "$ok"
done

exit "$fail"
