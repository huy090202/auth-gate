#!/usr/bin/env bash
# One-off, owner-only: give the Portal's and the Console's AuthGate clients burst 1000 and 500 a
# second (the default is 100 and 50), so one app under load does not throttle all of its users.
# New stages get the setting from register-client.sh; this is for stages that already exist.
# Reads the two client ids from the AuthGateClientId outputs of the Portal and Console stacks, then
# PATCHes /api/clients/{id} with the admin key from SSM. Safe to run again; works for any stage.
#   ADMIN_PROFILE=default STAGE=stg scripts/perf/raise-app-limits.sh
set -euo pipefail
# shellcheck source=../console/lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/../console/lib.sh"
refuse_prod "$(basename "$0")"

command -v jq >/dev/null || die "jq is required"
export AWS_PROFILE="${ADMIN_PROFILE:-default}"

# Read everything before the first PATCH: a missing output stops the run with nothing changed.
portal_id="$(output "$PORTAL_STACK" AuthGateClientId)" || die "cannot read $PORTAL_STACK"
console_id="$(output "$STACK" AuthGateClientId)" || die "cannot read $STACK"
[[ -n "$portal_id" ]] || die "stack $PORTAL_STACK has no AuthGateClientId output"
[[ -n "$console_id" ]] || die "stack $STACK has no AuthGateClientId output"
base="$(output "$AUTHGATE_STACK" BaseUrl)" || die "cannot read $AUTHGATE_STACK"
[[ -n "$base" ]] || die "stack $AUTHGATE_STACK has no BaseUrl output"
base="${base%/}"
admin_key="$(aws ssm get-parameter --region "$REGION" --name "/credo/auth-gate/$STAGE/admin-key" \
  --with-decryption --query Parameter.Value --output text)" || die "cannot read the admin key"
[[ -n "$admin_key" ]] || die "/credo/auth-gate/$STAGE/admin-key is empty"

# The key goes through a 0600 temp file, never argv.
tmpdir="$(mktemp -d)"
chmod 700 "$tmpdir"
trap 'rm -rf "$tmpdir"' EXIT
printf 'x-internal-access-key: %s\n' "$admin_key" >"$tmpdir/headers"
printf '%s' '{"rateLimit":{"burst":1000,"perSecond":500}}' >"$tmpdir/body"

for pair in "Portal:$portal_id" "Console:$console_id"; do
  app="${pair%%:*}"
  id="${pair#*:}"
  status="$(curl -sS --connect-timeout 5 --max-time 30 -o "$tmpdir/resp" -w '%{http_code}' -X PATCH "$base/api/clients/$id" \
    -H @"$tmpdir/headers" -H 'content-type: application/json' \
    --data-binary @"$tmpdir/body")" || die "PATCH for the $app client: network error"
  # Status and error code only: the body is not echoed.
  [[ "$status" == 200 ]] || die "PATCH for the $app client -> $status $(jq -r '.error // empty' "$tmpdir/resp" 2>/dev/null || true)"
  echo "$app client: burst 1000, 500 a second"
done
