#!/usr/bin/env bash
# Hermetic test for `register-client.sh stg|prod [--replace]` of the Console and the Portal: stub
# `aws` and `curl` first in PATH, scripts copied into a scratch tree. Nothing reaches AWS, and
# ~/.aws is never read. Calls are recorded; secrets must never appear in any argv.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home" "$tmp/tree/scripts/domain"
mkdir -p "$tmp/tree/scripts/lib"
cp "$root/scripts/lib/prod-guards.sh" "$tmp/tree/scripts/lib/"
cp "$root/scripts/domain/lib.sh" "$tmp/tree/scripts/domain/"
for app in console portal; do
  mkdir -p "$tmp/tree/scripts/$app"
  cp "$root/scripts/$app/lib.sh" "$root/scripts/$app/register-client.sh" "$tmp/tree/scripts/$app/"
done
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub AWS_REGION=ap-southeast-1
ADMIN_SECRET="admin-secret-xyz"
CLIENT_SECRET="client-secret-abc"

# Env: HOST (the app stack's BaseUrl host), STORED (1/0), DOMAINSET (1/0).
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
args=" $* "
notfound() { echo "An error occurred (ParameterNotFound) when calling the GetParameter operation" >&2; exit 254; }
case "$args" in
  *" sts "*) echo '{}' ;;
  *" ssm get-parameter "*)
    case "$args" in
      *"/credo/auth-gate/"*"/domain "*) [ "$DOMAINSET" = 1 ] && echo authgatehq.com || notfound ;;
      *"/credo/auth-gate/"*"/certificate-arn "*) echo arn:aws:acm:us-east-1:111122223333:certificate/abc ;;
      *"/credo/auth-gate/"*"/admin-key "*) echo "$ADMIN_SECRET" ;;
      *authgate-client-key*) [ "$STORED" = 1 ] && echo '{}' || notfound ;;
      *) echo "stub: unexpected parameter: $args" >&2; exit 255 ;;
    esac ;;
  *" acm describe-certificate "*) echo ISSUED ;;
  *" ssm put-parameter "*) ;;
  *" cloudformation describe-stacks "*)
    case "$args" in
      *"--stack-name auth-gate-stg "* | *"--stack-name auth-gate-prod "*) echo "https://api.example" ;;
      *AuthGateClientId*) echo "old-client-id" ;;
      *) echo "https://$HOST" ;;
    esac ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
cat >"$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
body=""
method=GET
while [ $# -gt 0 ]; do
  case "$1" in
    --data-binary) body="${2#@}"; shift ;;
    -o) out="$2"; shift ;;
    -X) method="$2"; shift ;;
  esac
  shift
done
if [ "$method" = PATCH ]; then
  cp "$body" "$PATCH_COPY"
  echo '{"error":"nope"}' >"$out"
  printf '%s' "${PATCH_STATUS:-200}"
  exit 0
fi
cp "$body" "$BODY_COPY"
printf '{"clientId":"new-client-id","accessKey":"%s"}' "$CLIENT_SECRET" >"$out"
printf 201
STUB
chmod +x "$tmp/bin/aws" "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH" ADMIN_SECRET CLIENT_SECRET CALLS="$tmp/calls" BODY_COPY="$tmp/body" PATCH_COPY="$tmp/patch"

fail=0
ok() { echo "ok - $1"; }
nok() { echo "not ok - $1"; fail=1; }

# run APP ANSWER ARGS...: ANSWER is fed on stdin; calls, output and exit code are kept.
run() {
  local app="$1" answer="$2"
  shift 2
  : >"$CALLS"
  rm -f "$BODY_COPY" "$PATCH_COPY"
  rc=0
  printf '%s\n' "$answer" | bash "$tmp/tree/scripts/$app/register-client.sh" "$@" >"$tmp/out" 2>&1 || rc=$?
}
posts() { grep -c '^curl .*-X POST' "$CALLS" || true; }
patches() { grep -c '^curl .*-X PATCH' "$CALLS" || true; }
puts() { grep -c 'ssm put-parameter' "$CALLS" || true; }

for app in console portal; do
  case "$app" in console) host="admin" ;; portal) host="portal" ;; esac
  stack="auth-gate-$app-stg"
  export DOMAINSET=1 STORED=1 HOST="$host-stg.authgatehq.com"

  run "$app" "" stg
  if [ "$rc" -ne 0 ] && [ "$(posts)" -eq 0 ] && [ "$(puts)" -eq 0 ] && grep -q -e "--replace" "$tmp/out"; then
    ok "$app: stored key without --replace refuses, no POST"
  else nok "$app: stored key without --replace (rc=$rc)"; cat "$tmp/out"; fi

  run "$app" "yes" stg --replace
  if [ "$rc" -ne 0 ] && [ "$(posts)" -eq 0 ] && [ "$(puts)" -eq 0 ]; then
    ok "$app: --replace with a wrong answer changes nothing"
  else nok "$app: wrong answer (rc=$rc)"; cat "$tmp/out"; fi

  run "$app" "replace $stack" stg --replace
  if [ "$rc" -eq 0 ] && [ "$(posts)" -eq 1 ] && [ "$(puts)" -eq 1 ] \
    && grep -q -e '--overwrite' <<<"$(grep 'ssm put-parameter' "$CALLS")" \
    && [ "$(jq -r .rpId "$BODY_COPY")" = "$host-stg.authgatehq.com" ] \
    && [ "$(jq -r '.origins[0]' "$BODY_COPY")" = "https://$host-stg.authgatehq.com" ] \
    && [ "$(patches)" -eq 1 ] && [ "$(jq -c . "$PATCH_COPY")" = '{"rateLimit":{"burst":1000,"perSecond":500}}' ] \
    && [ "$(grep -n -e '-X POST' "$CALLS" | cut -d: -f1)" -lt "$(grep -n -e '-X PATCH' "$CALLS" | cut -d: -f1)" ] \
    && grep -q -e 'api/clients/new-client-id' "$CALLS" \
    && [ "$(jq 'has("rateLimit")' "$BODY_COPY")" = false ] \
    && grep -q "disable the old client old-client-id in the Console" "$tmp/out" \
    && grep -q "AUTHGATE_CLIENT_ID=new-client-id" "$tmp/out"; then
    ok "$app: --replace with the exact answer: one POST (right rpId, origin), one overwrite, old id printed"
  else nok "$app: exact answer (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi
  if ! grep -q -e "$ADMIN_SECRET" -e "$CLIENT_SECRET" "$CALLS" "$tmp/out"; then
    ok "$app: neither key appears in any argv or in the output"
  else nok "$app: a secret leaked"; cat "$CALLS"; fi

  PATCH_STATUS=500 run "$app" "replace $stack" stg --replace
  if [ "$rc" -ne 0 ] && [ "$(posts)" -eq 1 ] && [ "$(puts)" -eq 1 ] && grep -q "raise-app-limits.sh" "$tmp/out" \
    && grep -q "the client exists" "$tmp/out"; then
    ok "$app: a failed PATCH exits non-zero after the key is stored and names raise-app-limits.sh"
  else nok "$app: failed PATCH (rc=$rc)"; cat "$tmp/out"; fi

  export HOST="d111.cloudfront.net"
  run "$app" "replace $stack" stg --replace
  if [ "$rc" -ne 0 ] && [ "$(posts)" -eq 0 ] && [ "$(puts)" -eq 0 ] && grep -q "deploy with the domain first" "$tmp/out"; then
    ok "$app: --replace while BaseUrl is still cloudfront.net dies before any POST"
  else nok "$app: cloudfront host not refused (rc=$rc)"; cat "$tmp/out"; fi

  export DOMAINSET=0
  run "$app" "replace $stack" stg --replace
  if [ "$rc" -eq 0 ] && [ "$(posts)" -eq 1 ] && [ "$(jq -r .rpId "$BODY_COPY")" = "d111.cloudfront.net" ]; then
    ok "$app: no domain configured: --replace works without the host check"
  else nok "$app: no-domain replace (rc=$rc)"; cat "$tmp/out"; fi

  export STORED=0 DOMAINSET=1 HOST="$host-stg.authgatehq.com"
  run "$app" "" stg --replace
  if [ "$rc" -eq 0 ] && [ "$(posts)" -eq 1 ] && ! grep -q "Type 'replace" "$tmp/out"; then
    ok "$app: --replace with no stored key registers without a prompt"
  else nok "$app: replace without stored key (rc=$rc)"; cat "$tmp/out"; fi

  run "$app" "" local --replace
  if [ "$rc" -eq 2 ] && [ "$(posts)" -eq 0 ]; then
    ok "$app: local --replace is a usage error (exit 2)"
  else nok "$app: local --replace (rc=$rc)"; fi

  # Why: --replace overwrites the live client key with --overwrite. Prod's names never change, so
  # it must be refused before any AWS call, even with a stored key and the right confirmation.
  export STORED=1
  run "$app" "replace auth-gate-$app-prod" prod --replace
  if [ "$rc" -eq 2 ] && [ ! -s "$CALLS" ] && grep -q "refuses prod --replace" "$tmp/out"; then
    ok "$app: prod --replace is refused before any AWS call"
  else nok "$app: prod --replace (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi

  # Why: the prod rollout registers both apps on prod. Before, the target was fixed to stg, so
  # `register-client.sh prod` was a usage error and the runbook had no command that worked.
  export STORED=0 DOMAINSET=1 HOST="$host.authgatehq.com"
  run "$app" "" prod
  if [ "$rc" -eq 0 ] && [ "$(posts)" -eq 1 ] \
    && [ "$(jq -r .rpId "$BODY_COPY")" = "$host.authgatehq.com" ] \
    && grep -q "/credo/auth-gate-$app/prod/authgate-client-key" "$tmp/out" \
    && grep -q "/credo/auth-gate/prod/admin-key" "$CALLS" \
    && ! grep -q "/credo/auth-gate/stg/" "$CALLS"; then
    ok "$app: prod registers on the bare host, reads prod's admin key, writes prod's SSM path"
  else nok "$app: prod target (rc=$rc)"; cat "$CALLS" "$tmp/out"; fi
done

exit "$fail"
