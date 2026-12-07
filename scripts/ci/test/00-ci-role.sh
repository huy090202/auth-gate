#!/usr/bin/env bash
# Hermetic test for the stage switch in 00-ci-role.sh: a stub `aws` first in PATH records every call.
# Nothing reaches AWS, and ~/.aws is never read.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
script="$root/scripts/ci/00-ci-role.sh"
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
  "iam get-open-id-connect-provider") echo '{"ClientIDList":["sts.amazonaws.com"]}' ;;
  "iam get-role")
    [ "${ROLE:-new}" = new ] && { echo "An error occurred (NoSuchEntity) when calling the GetRole operation" >&2; exit 254; } ;;
  "iam list-attached-role-policies")
    [ "${LIST_FAIL:-}" ] && { echo "An error occurred (ExpiredToken)" >&2; exit 254; }
    [ "${STALE:-}" ] && echo "arn:aws:iam::826113468815:policy/$STALE" ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

run() { : >"$tmp/calls"; bash "$script" >"$tmp/out" 2>&1 && rc=0 || rc=$?; }
fail() { echo "FAIL: $*" >&2; exit 1; }
attached() { grep -o 'attach-role-policy.*--policy-arn [^ ]*' "$tmp/calls" | grep -v detach | sed 's/.*policy\///' | sort | tr '\n' ' '; }

# Why: the prod role must never trust a push to main, so its trust file, role name and policies
# must all be prod's, and none of stg's may appear next to them.
STAGE=prod run
[ "$rc" -eq 0 ] || fail "prod: script stopped ($(cat "$tmp/out"))"
grep -q "create-role.*--role-name ci-auth-gate-deploy-prod .*ci-trust-prod.json" "$tmp/calls" || fail "prod: role or trust file wrong"
[ "$(attached)" = "auth-gate-deployer-edge-policy-prod auth-gate-deployer-policy-prod auth-gate-ops-policy-prod " ] || fail "prod: attached [$(attached)]"
! grep -q "ci-trust.json" "$tmp/calls" || fail "prod: stg trust file used"
! grep -q "role-name ci-auth-gate-deploy " "$tmp/calls" || fail "prod: stg role touched"
! grep -E "policy/auth-gate-deployer(-edge)?-policy( |$)" "$tmp/calls" || fail "prod: unsuffixed policy used"
jq -e '[.Statement[].Condition | keys[]] == ["StringEquals"]
  and .Statement[0].Condition.StringEquals["token.actions.githubusercontent.com:sub"]
    == "repo:huy090202@100850219/auth-gate@1423990644:environment:prod"
  and .Statement[0].Condition.StringEquals["token.actions.githubusercontent.com:aud"] == "sts.amazonaws.com"' \
  "$root/infra/ci-trust-prod.json" >/dev/null || fail "prod trust is not an exact match on the prod environment"

# Why: the stg role must keep today's name, trust and two policies, and never hold prod's rights.
# The default stage (no STAGE) must stay stg.
for s in stg ""; do
  STAGE="$s" run
  [ "$rc" -eq 0 ] || fail "stg($s): script stopped ($(cat "$tmp/out"))"
  grep -q "create-role.*--role-name ci-auth-gate-deploy .*infra/ci-trust.json" "$tmp/calls" || fail "stg($s): role or trust file wrong"
  [ "$(attached)" = "auth-gate-deployer-edge-policy auth-gate-deployer-policy " ] || fail "stg($s): attached [$(attached)]"
  ! grep -E "policy-prod|deploy-prod|trust-prod" "$tmp/calls" || fail "stg($s): a prod name appeared"
done

# Why: a typo such as dev must not create a role with stg's or prod's rights.
STAGE=dev run
[ "$rc" -ne 0 ] || fail "dev: script did not stop"
! grep -qE "iam (create|update|attach|detach)" "$tmp/calls" || fail "dev: an IAM write happened"

# Why: a role from an earlier run that still holds a policy off its list (an old stg attachment on
# the prod role above all) would keep rights the stage must not have, so it must be detached.
STAGE=prod ROLE=exists STALE=auth-gate-deployer-policy run
[ "$rc" -eq 0 ] || fail "stale: script stopped ($(cat "$tmp/out"))"
grep -q "detach-role-policy.*--role-name ci-auth-gate-deploy-prod .*policy/auth-gate-deployer-policy$" "$tmp/calls" || fail "stale: not detached"
STAGE=prod ROLE=exists STALE=auth-gate-ops-policy-prod run
! grep -q "detach-role-policy" "$tmp/calls" || fail "listed policy was detached"

# Why: a failed listing that skipped the cleanup would print success with a stale policy still on
# the role, so it must stop the script.
LIST_FAIL=1 STAGE=prod ROLE=exists run
[ "$rc" -ne 0 ] || fail "list failure: script did not stop"
grep -q "cannot list the policies" "$tmp/out" || fail "list failure: message missing ($(cat "$tmp/out"))"
