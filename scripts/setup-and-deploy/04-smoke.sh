#!/usr/bin/env bash
# Smoke-test a deployed stage: run the Bruno collection, then the real WebAuthn
# round trip (cmd/smoke). Reads BaseUrl and RawVerifyUrl from the stack outputs
# plus admin-key and portal-key from SSM. Never prints a key.
#
# STAGE=prod runs neither: both create and delete clients. It reads smoke-key and smoke-pin
# from SSM (written once by 05-smoke-prod-setup.sh) and runs cmd/smoke-prod, one PIN round trip
# on the fixed smoke-prod client. The two values go to it through the environment, not argv.
#
# The collection needs Bruno's developer sandbox: 05-tokens/02 verifies the JWT
# with node's crypto, which the default (safe) sandbox does not provide. The
# Bruno CLI also only runs from the collection root, hence the cd.
#
# adminKey must never equal a client key. Two checks make this script fail if it
# does: the test "the client key is never the admin key" in
# bruno/02-clients/01-create.yml, and cmd/smoke's own check on the client it
# creates.
set -euo pipefail
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

if [ "$STAGE" = prod ]; then
  # shellcheck source=../domain/lib.sh
  # shellcheck source-path=SCRIPTDIR
  . "$(dirname "${BASH_SOURCE[0]}")/../domain/lib.sh"
  domain_config
  [ -n "$DOMAIN" ] || die "no domain configured for prod ($PARAM_PREFIX/domain)"
  smoke_key="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/smoke-key" \
    --with-decryption --query Parameter.Value --output text)"
  [ -n "$smoke_key" ] || die "$PARAM_PREFIX/smoke-key is empty; run 05-smoke-prod-setup.sh"
  smoke_pin="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/smoke-pin" \
    --with-decryption --query Parameter.Value --output text)"
  [ -n "$smoke_pin" ] || die "$PARAM_PREFIX/smoke-pin is empty; run 05-smoke-prod-setup.sh"
  base_url="https://$(app_host api)"
  echo "cmd/smoke-prod: $base_url"
  (cd "$ROOT" && SMOKE_KEY="$smoke_key" SMOKE_PIN="$smoke_pin" go run ./cmd/smoke-prod -base-url "$base_url")
  exit 0
fi

output() {
  aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" \
    --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text
}

base_url="$(output BaseUrl)"
raw_verify_url="$(output RawVerifyUrl)"
[ -n "$base_url" ] && [ "$base_url" != "None" ] || die "stack $STACK has no BaseUrl output; run 03-deploy.sh"
[ -n "$raw_verify_url" ] && [ "$raw_verify_url" != "None" ] || die "stack $STACK has no RawVerifyUrl output"
base_url="${base_url%/}"
raw_verify_url="${raw_verify_url%/}"

admin_key="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/admin-key" \
  --with-decryption --query Parameter.Value --output text)"
[ -n "$admin_key" ] || die "$PARAM_PREFIX/admin-key is empty"

portal_key="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/portal-key" \
  --with-decryption --query Parameter.Value --output text)"
[ -n "$portal_key" ] || die "$PARAM_PREFIX/portal-key is empty"

# A throwaway, gitignored environment file holding the admin and portal keys for this run only.
env_file="$ROOT/bruno/environments/$STAGE.yml"
[ ! -e "$env_file" ] || die "$env_file exists; move it away so this run cannot clobber it"
trap 'rm -f "$env_file"' EXIT
(
  umask 077
  cat >"$env_file" <<YAML
name: $STAGE
variables:
  - name: baseUrl
    value: "$base_url"
  - name: rawVerifyUrl
    value: "$raw_verify_url"
  - name: adminKey
    value: "$admin_key"
  - name: portalKey
    value: "$portal_key"
  - name: subjectId
    value: smoke-bruno-$(date +%s)
YAML
)

echo "bruno: $base_url"
(cd "$ROOT/bruno" && ../node_modules/.bin/bru run --env "$STAGE" --sandbox=developer)

echo "cmd/smoke: $base_url"
(cd "$ROOT" && ADMIN_KEY="$admin_key" go run ./cmd/smoke -base-url "$base_url")
