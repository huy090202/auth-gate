#!/usr/bin/env bash
# Hermetic test for raise-app-limits.sh: stub `aws` and `curl` first in PATH. Nothing reaches AWS.
# Calls are recorded; the admin key must never appear in any argv.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls" BODIES="$tmp/bodies"
unset AWS_ACCESS_KEY_ID
ADMIN_SECRET="admin-secret-xyz"
export ADMIN_SECRET

# Env: PORTAL_ID, CONSOLE_ID (stack outputs; empty means the output is absent), PATCH_STATUS.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
args=" $* "
case "$args" in
  *" cloudformation describe-stacks "*)
    case "$args" in
      *"--stack-name auth-gate-portal-"*) echo "${PORTAL_ID:-None}" ;;
      *"--stack-name auth-gate-console-"*) echo "${CONSOLE_ID:-None}" ;;
      *"--stack-name auth-gate-"*) echo "https://api.example/" ;;
    esac ;;
  *" ssm get-parameter "*"/admin-key "*) echo "$ADMIN_SECRET" ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
cat >"$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
body=""
hdr=""
out=/dev/null
while [ $# -gt 0 ]; do
  case "$1" in
    --data-binary) body="${2#@}"; shift ;;
    -H) case "$2" in @*) hdr="${2#@}" ;; esac; shift ;;
    -o) out="$2"; shift ;;
  esac
  shift
done
{ cat "$body"; echo; } >>"$BODIES"
grep -q "x-internal-access-key: $ADMIN_SECRET" "$hdr" || echo "missing key header" >>"$BODIES"
echo '{}' >"$out"
printf '%s' "${PATCH_STATUS:-200}"
STUB
chmod +x "$tmp/bin/aws" "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
bad() { echo "FAIL - $1" >&2; fail=1; }

# run [env assignments]: sets rc and out, resets the logs.
run() {
  : >"$CALLS"
  : >"$BODIES"
  rc=0
  env "$@" bash "$dir/raise-app-limits.sh" >"$tmp/out" 2>&1 || rc=$?
}
patches() { grep -c '^curl .*-X PATCH' "$CALLS" || true; }

# prod is refused by raise-app-limits.sh now (task 5); prod-guards.sh covers that.
# shellcheck disable=SC2043
for stage in stg; do
  run STAGE=$stage PORTAL_ID=portal-id-1 CONSOLE_ID=console-id-2
  want='{"rateLimit":{"burst":1000,"perSecond":500}}'
  if [ "$rc" -eq 0 ] && [ "$(patches)" -eq 2 ] \
    && [ "$(grep -c -x -F "$want" <(jq -c . "$BODIES" 2>/dev/null))" -eq 2 ] \
    && grep -q 'api/clients/portal-id-1 ' <(grep '^curl ' "$CALLS") \
    && grep -q 'api/clients/console-id-2 ' <(grep '^curl ' "$CALLS") \
    && grep -q -F 'https://api.example/api/clients/' "$CALLS" \
    && grep -q -e '--data-binary' "$CALLS" && ! grep -q 'missing key header' "$BODIES"; then
    ok "$stage: two PATCHes, one per client, with burst 1000 and perSecond 500"
  else bad "$stage: patches (rc=$rc)"; cat "$CALLS" "$BODIES" "$tmp/out"; fi
  if ! grep -q -e "$ADMIN_SECRET" "$CALLS" "$tmp/out"; then
    ok "$stage: the admin key appears in no argv and not in the output"
  else bad "$stage: the admin key leaked"; cat "$CALLS"; fi
done

run STAGE=stg PORTAL_ID=portal-id-1 CONSOLE_ID=
if [ "$rc" -ne 0 ] && [ "$(patches)" -eq 0 ] && grep -q 'auth-gate-console-stg' "$tmp/out"; then
  ok "a missing client id stops before any PATCH"
else bad "missing id (rc=$rc)"; cat "$tmp/out"; fi

run STAGE=stg PORTAL_ID=portal-id-1 CONSOLE_ID=console-id-2 PATCH_STATUS=404
if [ "$rc" -ne 0 ] && grep -q '404' "$tmp/out"; then
  ok "a refused PATCH fails with its status"
else bad "refused PATCH (rc=$rc)"; cat "$tmp/out"; fi

exit "$fail"
