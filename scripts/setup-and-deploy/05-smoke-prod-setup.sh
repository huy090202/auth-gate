#!/usr/bin/env bash
# One-time setup of the prod smoke: register the client `smoke-prod`, enrol a random 6-digit PIN
# for `smoke-prod-subject`, and store both secrets in SSM as SecureStrings:
#   /credo/auth-gate/prod/smoke-key   the client's key (shown once by auth-gate)
#   /credo/auth-gate/prod/smoke-pin   the PIN
# 04-smoke.sh with STAGE=prod reads them. Prod only; run it once, under the admin profile:
#   STAGE=prod ADMIN_PROFILE=default ./05-smoke-prod-setup.sh
# When both parameters exist it says so and changes nothing. No secret ever reaches an argv: the
# admin and client keys go to curl as header files, the PIN and the key to SSM as input files, all
# in a 0700 temp directory that is removed on exit. Nothing prints a key or the PIN.
set -euo pipefail
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
[ "$STAGE" = prod ] || die "$(basename "$0") is for STAGE=prod only (STAGE=$STAGE)"
# shellcheck source=../domain/lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/../domain/lib.sh"

command -v jq >/dev/null || die "jq is required"
command -v curl >/dev/null || die "curl is required"
export AWS_PROFILE="${ADMIN_PROFILE:-default}"

NAME="smoke-prod"
SUBJECT="smoke-prod-subject"
KEY_PARAM="$PARAM_PREFIX/smoke-key"
PIN_PARAM="$PARAM_PREFIX/smoke-pin"

tmp="$(mktemp -d)"
chmod 700 "$tmp"
trap 'rm -rf "$tmp"' EXIT
umask 077

# param_exists NAME: 0 when the parameter exists, 1 on ParameterNotFound. Any other failure dies.
param_exists() {
  local err
  if err="$(aws ssm get-parameter --region "$REGION" --name "$1" --query Parameter.Name --output text 2>&1 >/dev/null)"; then
    return 0
  fi
  [[ "$err" == *ParameterNotFound* ]] || die "cannot read $1: $err"
  return 1
}

have_key=0 have_pin=0
param_exists "$KEY_PARAM" && have_key=1
param_exists "$PIN_PARAM" && have_pin=1
if [ "$have_key" = 1 ] && [ "$have_pin" = 1 ]; then
  echo "$KEY_PARAM and $PIN_PARAM already exist; nothing changed"
  exit 0
fi
if [ "$have_key" = 1 ] || [ "$have_pin" = 1 ]; then
  die "only one of $KEY_PARAM and $PIN_PARAM exists: delete it (and the client $NAME in the Console) and run this again"
fi

domain_config
[ -n "$DOMAIN" ] || die "no domain configured for prod ($PARAM_PREFIX/domain)"
api="https://$(app_host api)"
origin="https://$(app_host "")"

# gen_pin prints a random 6-digit PIN that passes the client's default pin policy (internal/auth/pin):
# not one repeated digit and not a strictly ascending or descending run. The randomness is the
# kernel's CSPRNG; an out-of-range draw is thrown away so every PIN is equally likely.
gen_pin() {
  local n s i d same asc desc
  while :; do
    n="$(od -An -N4 -tu4 /dev/urandom | tr -d ' ')"
    [ -n "$n" ] || die "cannot read /dev/urandom"
    [ "$n" -lt 4294000000 ] || continue
    s="$(printf '%06d' $((n % 1000000)))"
    same=1 asc=1 desc=1
    for ((i = 1; i < 6; i++)); do
      d=$((${s:i:1} - ${s:i-1:1}))
      [ "$d" -eq 0 ] || same=0
      [ "$d" -eq 1 ] || asc=0
      [ "$d" -eq -1 ] || desc=0
    done
    if [ "$same" = 0 ] && [ "$asc" = 0 ] && [ "$desc" = 0 ]; then
      printf '%s' "$s"
      return 0
    fi
  done
}

# put_secret FILE: stores the JSON parameter file as a SecureString. No --overwrite: an
# existing parameter is never replaced.
put_secret() {
  aws ssm put-parameter --region "$REGION" --cli-input-json "file://$1" >/dev/null
}

# call METHOD URL HEADERS BODY OUT: prints the HTTP status. The body is never echoed.
call() {
  curl -sS --connect-timeout 5 --max-time 30 -o "$5" -w '%{http_code}' -X "$1" "$2" \
    -H @"$3" -H 'content-type: application/json' --data-binary @"$4"
}

admin_key="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/admin-key" \
  --with-decryption --query Parameter.Value --output text)"
[ -n "$admin_key" ] || die "$PARAM_PREFIX/admin-key is empty"
printf 'x-internal-access-key: %s\n' "$admin_key" >"$tmp/admin-headers"
unset admin_key

pin="$(gen_pin)"

jq -n --arg name "$NAME" --arg rp "$DOMAIN" --arg origin "$origin" \
  '{name: $name, rpId: $rp, origins: [$origin]}' >"$tmp/client-body"
status="$(call POST "$api/api/clients" "$tmp/admin-headers" "$tmp/client-body" "$tmp/client-resp")" || die "POST $api/api/clients: network error"
[ "$status" = 201 ] || die "POST $api/api/clients -> $status $(jq -r '.error // empty' "$tmp/client-resp" 2>/dev/null || true)"
jq -e '.clientId and .accessKey' "$tmp/client-resp" >/dev/null || die "unexpected response from auth-gate"

# Store the key first: auth-gate shows it once.
jq --arg n "$KEY_PARAM" '{Name: $n, Type: "SecureString", Value: .accessKey}' "$tmp/client-resp" >"$tmp/key-param"
if ! put_secret "$tmp/key-param"; then
  {
    echo "error: registered client $NAME but could not write $KEY_PARAM."
    echo "The key is not recoverable: rotate it (POST $api/api/clients/<id>/keys with the admin key)"
    echo "and store the new accessKey in $KEY_PARAM (SecureString), then enrol the PIN by hand."
  } >&2
  exit 1
fi
echo "registered $NAME; wrote $KEY_PARAM (SecureString)"

jq -r '"x-internal-access-key: " + .accessKey' "$tmp/client-resp" >"$tmp/client-headers"
SMOKE_VAL="$pin" jq -n --arg s "$SUBJECT" '{subjectId: $s, pin: env.SMOKE_VAL}' >"$tmp/pin-body"
status="$(call POST "$api/api/factors/pin" "$tmp/client-headers" "$tmp/pin-body" "$tmp/pin-resp")" || die "enrol PIN: network error; $KEY_PARAM is stored, delete it and the client $NAME, then run this again"
[ "$status" = 201 ] || die "enrol PIN -> $status; $KEY_PARAM is stored, delete it and the client $NAME, then run this again"

SMOKE_VAL="$pin" jq -n --arg n "$PIN_PARAM" '{Name: $n, Type: "SecureString", Value: env.SMOKE_VAL}' >"$tmp/pin-param"
put_secret "$tmp/pin-param" || die "enrolled the PIN but could not write $PIN_PARAM; the PIN is lost: delete $KEY_PARAM and the client $NAME, then run this again"
echo "enrolled $SUBJECT; wrote $PIN_PARAM (SecureString)"
