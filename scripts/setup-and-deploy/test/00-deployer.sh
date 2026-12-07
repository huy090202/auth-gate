#!/usr/bin/env bash
# Hermetic test for the stage-tag guard in 00-deployer.sh: a stub `aws` first in PATH answers from
# $SCENARIO and records every call. Nothing reaches AWS, and ~/.aws is never read.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/00-deployer.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls"
unset AWS_ACCESS_KEY_ID

cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$CALLS"
case "$1 $2" in
  "sts get-caller-identity") echo 826113468815 ;;
  "kms describe-key")
    [ "$SCENARIO" = fresh ] && { echo "An error occurred (NotFoundException) when calling the DescribeKey operation" >&2; exit 254; }
    [ "$SCENARIO" = denied ] && { echo "An error occurred (AccessDeniedException) when calling the DescribeKey operation" >&2; exit 254; }
    echo key-1 ;;
  "kms list-resource-tags")
    case "$SCENARIO" in untagged) echo None ;; wrongtag) echo prod ;; *) echo stg ;; esac ;;
  "cloudformation describe-stack-resource")
    [ "$SCENARIO" = fresh ] && { echo "An error occurred (ValidationError) when calling the DescribeStackResource operation: Stack 'x' does not exist" >&2; exit 254; }
    [ "$SCENARIO" = dist-lookup-denied ] && { echo "An error occurred (AccessDenied) when calling the DescribeStackResource operation" >&2; exit 254; }
    echo E1234 ;;
  "cloudfront list-tags-for-resource")
    case "$SCENARIO" in dist-untagged) echo None ;; dist-wrongtag) echo prod ;; *) echo stg ;; esac ;;
  "iam get-policy") exit 254 ;;
  "configure get") echo configured ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

run() { SCENARIO="$1" bash "$script" >"$tmp/out" 2>&1 && rc=0 || rc=$?; }

# Why: applying the narrowed stg boundary before the key is tagged denies stg's verify and jwks at
# run time, so an untagged or wrongly tagged key must stop the script before any policy is written.
for sc in untagged wrongtag; do
  run "$sc"
  [ "$rc" -ne 0 ] || { echo "FAIL: $sc: script did not stop" >&2; exit 1; }
  grep -q "stage=stg" "$tmp/out" || { echo "FAIL: $sc: message does not name the tag" >&2; exit 1; }
  ! grep -q "iam create-policy" "$tmp/calls" || { echo "FAIL: $sc: a policy was created" >&2; exit 1; }
  : >"$tmp/calls"
done

# Why: only a missing alias may skip the tag check; an expired login or AccessDenied that skipped it
# would narrow stg's boundary on a key nobody looked at.
run denied
[ "$rc" -ne 0 ] || { echo "FAIL: denied: script did not stop" >&2; exit 1; }
grep -q "AccessDenied" "$tmp/out" || { echo "FAIL: denied: message does not show the error" >&2; exit 1; }
! grep -q "iam create-policy" "$tmp/calls" || { echo "FAIL: denied: a policy was created" >&2; exit 1; }
: >"$tmp/calls"

# Why: a tagged key, and a fresh account with no alias at all, must both go through.
for sc in tagged fresh; do
  run "$sc"
  [ "$rc" -eq 0 ] || { echo "FAIL: $sc: script stopped ($(cat "$tmp/out"))" >&2; exit 1; }
  grep -q "iam create-policy.*auth-gate-boundary-prod\|create-policy --policy-name auth-gate-boundary-prod" "$tmp/calls" \
    || { echo "FAIL: $sc: prod boundary not created" >&2; exit 1; }
  : >"$tmp/calls"
done

# Why: stg's narrowed deployer policy lets CI change only distributions tagged stage=stg, so an
# untagged or wrongly tagged stg distribution must stop the script before any policy is written.
for sc in dist-untagged dist-wrongtag; do
  run "$sc"
  [ "$rc" -ne 0 ] || { echo "FAIL: $sc: script did not stop" >&2; exit 1; }
  grep -q "distribution of auth-gate-stg lacks the tag stage=stg" "$tmp/out" || { echo "FAIL: $sc: message does not name the distribution" >&2; exit 1; }
  ! grep -q "iam create-policy" "$tmp/calls" || { echo "FAIL: $sc: a policy was created" >&2; exit 1; }
  : >"$tmp/calls"
done

# Why: as for the key, only a missing stack may skip the distribution check; AccessDenied that
# skipped it would narrow stg's CI on distributions nobody looked at.
run dist-lookup-denied
[ "$rc" -ne 0 ] || { echo "FAIL: dist-lookup-denied: script did not stop" >&2; exit 1; }
grep -q "AccessDenied" "$tmp/out" || { echo "FAIL: dist-lookup-denied: message does not show the error" >&2; exit 1; }
! grep -q "iam create-policy" "$tmp/calls" || { echo "FAIL: dist-lookup-denied: a policy was created" >&2; exit 1; }
