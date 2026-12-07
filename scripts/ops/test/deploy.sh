#!/usr/bin/env bash
# Hermetic test for scripts/ops/deploy.sh: a stub `aws` and a stub `sam` first in PATH, HOME and
# the AWS config files pointing at throwaway paths. Nothing reaches AWS.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls"

cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
case " $* " in
  *" ssm get-parameter "*"/credo/auth-gate/prod/alarm-email "*) echo stub-alarms@example.test ;;
  *) echo "stub: unexpected call: $*" >&2; exit 255 ;;
esac
STUB
cat >"$tmp/bin/sam" <<'STUB'
#!/usr/bin/env bash
echo "sam $*" >>"$CALLS"
STUB
chmod +x "$tmp/bin/"*
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
nok() { echo "not ok - $1"; fail=1; }

# Why: only prod has alarms (and a topic to pay attention to); any other stage must stop before
# it touches AWS, so a stray STAGE=stg run cannot create an ops stack.
: >"$tmp/calls"
rc=0
STAGE=stg bash "$root/scripts/ops/deploy.sh" >/dev/null 2>"$tmp/err" || rc=$?
if [ "$rc" -ne 0 ] && grep -q "STAGE=prod only" "$tmp/err" && [ ! -s "$tmp/calls" ]; then
  ok "ops_refuses_stg"
else
  nok "ops_refuses_stg (rc=$rc, calls: $(cat "$tmp/calls"))"
fi

# Why: the address is an operator setting kept in SSM; the deploy must pass exactly that value,
# and tag the stack the way the ops policy expects (app, stage) under the stack's own S3 prefix.
: >"$tmp/calls"
rc=0
STAGE=prod bash "$root/scripts/ops/deploy.sh" >/dev/null 2>"$tmp/err" || rc=$?
sam_line="$(grep '^sam deploy' "$tmp/calls" || true)"
if [ "$rc" -eq 0 ] \
  && [[ "$sam_line" == *"--parameter-overrides Stage=prod AlarmEmail=stub-alarms@example.test"* ]] \
  && [[ "$sam_line" == *"--stack-name auth-gate-ops-prod"* ]] \
  && [[ "$sam_line" == *"--s3-prefix auth-gate-ops-prod"* ]] \
  && [[ "$sam_line" == *"--tags app=auth-gate stage=prod"* ]]; then
  ok "ops_reads_email_from_ssm"
else
  nok "ops_reads_email_from_ssm (rc=$rc, sam: $sam_line; $(cat "$tmp/err"))"
fi

exit "$fail"
