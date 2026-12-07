#!/usr/bin/env bash
# Hermetic test for the stage-tag check in preflight.sh: a stub `aws` first in PATH answers from
# $SCENARIO and records every call. Nothing reaches AWS, and ~/.aws is never read.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/preflight.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_REGION=ap-southeast-1 CALLS="$tmp/calls"
unset AWS_ACCESS_KEY_ID AWS_PROFILE

cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$CALLS"
denied() { echo "An error occurred (AccessDenied) when calling the $1 operation" >&2; exit 254; }
stage="${STAGE:-stg}"
case "$1 $2" in
  "cloudformation describe-stacks")
    [ "$SCENARIO" = nostack ] && { echo "An error occurred (ValidationError): Stack with id x does not exist" >&2; exit 254; }
    case "$*" in *StackStatus*) echo UPDATE_COMPLETE ;; *) echo cid-1 ;; esac ;;
  "cloudformation describe-stack-resource") echo "E123$(echo "$*" | sed 's/.*--stack-name \([^ ]*\).*/\1/' | md5sum | cut -c1-4)" ;;
  "sts get-caller-identity") echo 826113468815 ;;
  "ssm get-parameter") exit 0 ;;
  "kms describe-key")
    [ "$SCENARIO" = key-denied ] && denied DescribeKey
    echo key-1 ;;
  "kms list-resource-tags")
    case "$SCENARIO" in key-untagged) echo None ;; key-wrong) echo other ;; key-tags-denied) denied ListResourceTags ;; *) echo "$stage" ;; esac ;;
  "cloudfront list-tags-for-resource")
    case "$SCENARIO" in
      dist-untagged) echo None ;;
      dist-denied) denied ListTagsForResource ;;
      dist-third-untagged) case "$*" in *"$(echo auth-gate-portal-$stage | md5sum | cut -c1-4)"*) echo None ;; *) echo "$stage" ;; esac ;;
      *) echo "$stage" ;;
    esac ;;
  *) echo "stub: unexpected call: $*" >&2; exit 255 ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

run() { : >"$tmp/calls"; SCENARIO="$1" STAGE="${2:-stg}" bash "$script" >"$tmp/out" 2>&1 && rc=0 || rc=$?; }
fail() { echo "FAIL: $1" >&2; cat "$tmp/out" >&2; exit 1; }

# Why: a rolled-back deploy removes the stage tag, and without this check CI loops on AccessDenied
# deep inside sam; a missing, wrong or unreadable tag must stop at preflight with the recovery step.
for stage in stg prod; do
  for sc in key-untagged key-wrong key-denied key-tags-denied dist-untagged dist-denied dist-third-untagged; do
    run "$sc" "$stage"
    [ "$rc" -ne 0 ] || fail "$stage/$sc: preflight passed"
    grep -q "run rollout step 1a (tag stage=$stage)" "$tmp/out" || fail "$stage/$sc: message lacks the recovery step"
  done
done

# Why: tagged resources must pass on both stages, so a healthy deploy is never blocked.
for stage in stg prod; do
  run tagged "$stage"
  [ "$rc" -eq 0 ] || fail "$stage/tagged: preflight failed"
  [ "$(grep -c 'cloudfront list-tags-for-resource' "$tmp/calls")" -eq 3 ] || fail "$stage/tagged: not three distributions"
done

# Why: a fresh stage has no stacks; preflight must keep stopping on the missing stack, before
# it reads any tag.
run nostack stg
[ "$rc" -ne 0 ] || fail "nostack: preflight passed"
! grep -q 'kms ' "$tmp/calls" || fail "nostack: read a tag before the stack check"
