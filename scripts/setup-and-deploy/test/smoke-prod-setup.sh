#!/usr/bin/env bash
# Hermetic test for 05-smoke-prod-setup.sh and the prod branch of 04-smoke.sh: stub `aws`, `curl`
# and `go` first in PATH record every call. Nothing reaches AWS or the network, and ~/.aws is
# never read.
# Why: the prod smoke runs on the live table with a long-lived key, so setup must refuse every
# other stage, must not create a second client when it already ran, and must never put the key
# or the PIN on an argv.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls" CAPTURE="$tmp/capture"
unset AWS_ACCESS_KEY_ID
ADMIN_SECRET="admin-secret-xyz"
CLIENT_SECRET="client-secret-abc"
export ADMIN_SECRET CLIENT_SECRET

# Env: EXIST_KEY, EXIST_PIN (1 when that parameter already exists).
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
args=" $* "
notfound() { echo "An error occurred (ParameterNotFound) when calling the GetParameter operation" >&2; exit 254; }
case "$args" in
  *" ssm put-parameter "*)
    file="${args#*file://}"; file="${file%% *}"
    cp "$file" "$CAPTURE.$(jq -r '.Name | split("/") | last' "$file")" ;;
  *" ssm get-parameter "*)
    case "$args" in
      *"/prod/domain "*) echo authgatehq.com ;;
      *"/prod/certificate-arn "*) echo arn:aws:acm:us-east-1:111122223333:certificate/abc ;;
      *"/prod/admin-key "*) echo "$ADMIN_SECRET" ;;
      *"/prod/smoke-key "*) if [ "$EXIST_KEY" = 1 ]; then echo "/credo/auth-gate/prod/smoke-key"; else notfound; fi ;;
      *"/prod/smoke-pin "*) if [ "$EXIST_PIN" = 1 ]; then echo "/credo/auth-gate/prod/smoke-pin"; else notfound; fi ;;
      *) echo "stub: unexpected parameter: $args" >&2; exit 255 ;;
    esac ;;
  *" acm describe-certificate "*) echo ISSUED ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
cat >"$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
url=""
while [ $# -gt 0 ]; do
  case "$1" in
    --data-binary) cp "${2#@}" "$CAPTURE.body.$$"; shift ;;
    -H) case "$2" in @*) cp "${2#@}" "$CAPTURE.hdr.$$" ;; esac; shift ;;
    -o) out="$2"; shift ;;
    http*) url="$1" ;;
  esac
  shift
done
case "$url" in
  */api/clients) printf '{"clientId":"new-client-id","accessKey":"%s"}' "$CLIENT_SECRET" >"$out"; printf 201 ;;
  */api/factors/pin) cp "$CAPTURE.body.$$" "$CAPTURE.pinbody"; cp "$CAPTURE.hdr.$$" "$CAPTURE.pinhdr"; echo '{}' >"$out"; printf 201 ;;
  *) echo "stub: unexpected url $url" >&2; exit 255 ;;
esac
STUB
cat >"$tmp/bin/go" <<'STUB'
#!/usr/bin/env bash
echo "go $*" >>"$CALLS"
echo "SMOKE_KEY=${SMOKE_KEY:-} SMOKE_PIN=${SMOKE_PIN:-}" >"$CAPTURE.goenv"
STUB
chmod +x "$tmp/bin/aws" "$tmp/bin/curl" "$tmp/bin/go"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
nok() { echo "not ok - $1"; fail=1; }

# run_setup STAGE: sets rc; calls in $CALLS, output in $tmp/out.
run_setup() {
  : >"$CALLS"
  rm -f "$CAPTURE".*
  rc=0
  STAGE="$1" bash "$root/scripts/setup-and-deploy/05-smoke-prod-setup.sh" >"$tmp/out" 2>&1 || rc=$?
}
creates() { grep -c '^curl ' "$CALLS" || true; }

export EXIST_KEY=0 EXIST_PIN=0
run_setup stg
if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ] && grep -q "STAGE=prod only" "$tmp/out"; then
  ok "setup_refuses_stg: stops before the first AWS call"
else nok "setup_refuses_stg (rc=$rc)"; cat "$tmp/out"; fi

export EXIST_KEY=1 EXIST_PIN=1
run_setup prod
if [ "$rc" -eq 0 ] && [ "$(creates)" -eq 0 ] && ! grep -q 'put-parameter' "$CALLS" && grep -q "already exist" "$tmp/out"; then
  ok "setup_idempotent: both parameters exist, no create and no put"
else nok "setup_idempotent (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi

export EXIST_KEY=1 EXIST_PIN=0
run_setup prod
if [ "$rc" -ne 0 ] && [ "$(creates)" -eq 0 ] && grep -q "only one of" "$tmp/out"; then
  ok "setup_half_state: one parameter left over refuses, no create"
else nok "setup_half_state (rc=$rc)"; cat "$tmp/out"; fi

export EXIST_KEY=0 EXIST_PIN=0
run_setup prod
pin="$(jq -r '.pin' "$CAPTURE.pinbody" 2>/dev/null || true)"
if [ "$rc" -eq 0 ] \
  && [ "$(grep -c '^curl ' "$CALLS")" -eq 2 ] \
  && [ "$(jq -r .Value "$CAPTURE.smoke-key")" = "$CLIENT_SECRET" ] \
  && [ "$(jq -r .Type "$CAPTURE.smoke-key")" = SecureString ] \
  && [ "$(jq -r .Value "$CAPTURE.smoke-pin")" = "$pin" ] \
  && [[ "$pin" =~ ^[0-9]{6}$ ]] \
  && [ "$(jq -r .subjectId "$CAPTURE.pinbody")" = smoke-prod-subject ] \
  && grep -q "$CLIENT_SECRET" "$CAPTURE.pinhdr" \
  && grep -q 'api.authgatehq.com/api/clients' "$CALLS"; then
  ok "setup creates one client, enrols the PIN under the client key, stores both SecureStrings"
else nok "setup happy path (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi

# Why: a PIN the client's policy rejects would fail enrolment on prod, after the client exists.
bad=0
for _ in $(seq 1 30); do
  run_setup prod
  p="$(jq -r '.pin' "$CAPTURE.pinbody")"
  [[ "$p" =~ ^[0-9]{6}$ ]] || bad=1
  [[ "$p" =~ ^(.)\1{5}$ || "$p" == 012345 || "$p" == 123456 || "$p" == 234567 || "$p" == 345678 || "$p" == 456789 \
    || "$p" == 987654 || "$p" == 876543 || "$p" == 765432 || "$p" == 654321 || "$p" == 543210 ]] && bad=1
done
if [ "$bad" -eq 0 ]; then ok "setup_pin_passes_policy: 30 draws are six digits, not repeated, not a run"
else nok "setup_pin_passes_policy ($p)"; fi

run_setup prod
pin="$(jq -r '.pin' "$CAPTURE.pinbody")"
if [ "$rc" -eq 0 ] && ! grep -qF -e "$ADMIN_SECRET" -e "$CLIENT_SECRET" -e "$pin" "$CALLS" \
  && ! grep -qF -e "$ADMIN_SECRET" -e "$CLIENT_SECRET" -e "$pin" "$tmp/out"; then
  ok "setup_no_secret_on_argv: the argv log and the output never hold a key or the PIN"
else nok "setup_no_secret_on_argv"; cat "$CALLS" "$tmp/out"; fi

# 04-smoke.sh on prod: reads the two parameters, runs cmd/smoke-prod, no Bruno.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
args=" $* "
case "$args" in
  *"/prod/domain "*) echo authgatehq.com ;;
  *"/prod/certificate-arn "*) echo arn:aws:acm:us-east-1:111122223333:certificate/abc ;;
  *" acm describe-certificate "*) echo ISSUED ;;
  *"/prod/smoke-key "*) echo "smoke-key-value" ;;
  *"/prod/smoke-pin "*) echo "smoke-pin-value" ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
: >"$CALLS"
rc=0
STAGE=prod bash "$root/scripts/setup-and-deploy/04-smoke.sh" >"$tmp/out" 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && grep -q '^go run ./cmd/smoke-prod -base-url https://api.authgatehq.com' "$CALLS" \
  && grep -q '^SMOKE_KEY=smoke-key-value SMOKE_PIN=smoke-pin-value$' "$CAPTURE.goenv" \
  && ! grep -q 'smoke-key-value\|smoke-pin-value' "$CALLS" \
  && ! grep -q 'cloudformation' "$CALLS"; then
  ok "04-smoke on prod: runs cmd/smoke-prod with the secrets in the environment, not argv"
else nok "04-smoke on prod (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi

exit "$fail"
