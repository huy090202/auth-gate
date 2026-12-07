#!/usr/bin/env bash
# Hermetic test for backup.sh: a stub `aws` keeps a per-table list of backups and logs its argv.
# Nothing reaches AWS.
# Why: these scripts delete backups; each guard is the line between a recovery and a second outage.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home" "$tmp/state"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_REGION=ap-southeast-1 CALLS="$tmp/calls" STATE="$tmp/state" DEPLOY_SHA=abcdef0123456789 GITHUB_SHA=1111111aaaaaaaa
unset AWS_ACCESS_KEY_ID

# list-backups serves STATE/<table> ("name arn" lines, already including the new backup) in pages of 5.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo " $*" >>"$CALLS"
args=" $* "
arg() { local k="$1" i; shift; for ((i = 1; i < $#; i++)); do [ "${!i}" != "$k" ] || { echo "${@:i+1:1}"; return; }; done; }
case "$args" in
  *" dynamodb create-backup "*)
    [ "${CREATE_FAIL:-}" != 1 ] || { echo "boom" >&2; exit 254; } ;;
  *" dynamodb list-backups "*)
    [ "${LIST_FAIL:-}" != 1 ] || { echo "AccessDenied" >&2; exit 254; }
    t="$(arg --table-name "$@")"; start="$(arg --exclusive-start-backup-arn "$@")"
    f="$STATE/$t"; [ -f "$f" ] || : >"$f"
    from=1
    [ -z "$start" ] || from=$(($(grep -n " $start\$" "$f" | cut -d: -f1) + 1))
    page="$(tail -n +"$from" "$f" | head -n 5)"; more="$(tail -n +$((from + 5)) "$f" | wc -l)"
    jq -Rn --argjson more "$more" '[inputs | select(length > 0) | split(" ")] as $p
      | {BackupSummaries: ($p | map({BackupName: .[0], BackupArn: .[1]}))}
      + (if $more > 0 then {LastEvaluatedBackupArn: $p[-1][1]} else {} end)' <<<"$page" ;;
  *" dynamodb delete-backup "*) ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
bad() { echo "FAIL - $1" >&2; fail=1; }

# seed TABLE NAME...: set the table's backups (arn is arn:NAME).
seed() { local t="$1"; shift; : >"$STATE/$t"; local n; for n in "$@"; do echo "$n arn:$n" >>"$STATE/$t"; done; }
# script_names TABLE COUNT: COUNT script-shaped names, day 01 the oldest.
script_names() { local i; for ((i = 1; i <= $2; i++)); do printf '%s-202612%02dT010101-1234567\n' "$1" "$i"; done; }
run() { : >"$CALLS"; rc=0; out="$(bash "$dir/backup.sh" "$@" 2>&1)" || rc=$?; }
deleted() { grep -o 'delete-backup --region [^ ]* --backup-arn [^ ]*' "$CALLS" | sed 's/.*arn://' | sort | tr '\n' ' '; }

# Why: restore and audit read the commit from the name; a wrong shape is also never pruned.
rm -f "${STATE:?}"/*
run stg
if [ "$rc" -eq 0 ] && grep -qE -- '--backup-name auth-gate-stg-[0-9]{8}T[0-9]{6}-abcdef0( |$)' "$CALLS" \
  && [ "$(grep -c create-backup "$CALLS")" = 3 ]; then ok name_has_sha; else bad "name_has_sha ($out)"; fi

# Why: Actions pins GITHUB_SHA to the head of main on a dispatch, so a rollback's backups must
# take the commit from DEPLOY_SHA, and must never read GITHUB_SHA.
rm -f "${STATE:?}"/*
run stg
if grep -qE -- '-abcdef0( |$)' "$CALLS" && ! grep -q -- '-1111111' "$CALLS"; then ok deploy_sha_wins_over_head_and_github_sha; else bad "deploy_sha_wins ($out)"; fi
rm -f "${STATE:?}"/*
head7="$(git -C "$dir/../.." rev-parse HEAD | cut -c1-7)"
out="$(: >"$CALLS"; env -u DEPLOY_SHA bash "$dir/backup.sh" stg 2>&1)" || true
if grep -qE -- "-$head7( |$)" "$CALLS" && ! grep -q -- '-1111111' "$CALLS"; then ok github_sha_is_ignored; else bad "github_sha_is_ignored ($out)"; fi

# Why: the keep count is the whole retention policy; one off means lost history or a full account.
rm -f "${STATE:?}"/*; t=auth-gate-stg
mapfile -t names < <(script_names "$t" 12); seed "$t" "${names[@]}"
run stg
want="${names[0]} ${names[1]} "
if [ "$rc" -eq 0 ] && [ "$(deleted)" = "$want" ]; then ok prune_keeps_ten; else bad "prune_keeps_ten ($(deleted))"; fi

# Why: fewer than the keep count must never delete the only copies there are.
rm -f "${STATE:?}"/*; mapfile -t names < <(script_names "$t" 4); seed "$t" "${names[@]}"
run stg
if [ "$rc" -eq 0 ] && [ -z "$(deleted)" ]; then ok prune_fewer_than_ten; else bad "prune_fewer_than_ten ($(deleted))"; fi

# Why: manual backups and look-alikes belong to people; only the script's own shape is deleted.
rm -f "${STATE:?}"/*; mapfile -t names < <(script_names "$t" 12)
seed "$t" "manual-before-migration" "$t-20261201T010101-1234567x" "$t-2026-12-01" "${names[@]}"
run stg
if [ "$rc" -eq 0 ] && [ "$(deleted)" = "${names[0]} ${names[1]} " ]; then ok prune_ignores_foreign; else bad "prune_ignores_foreign ($(deleted))"; fi

# Why: a failed backup followed by a prune would shrink the safety net exactly when it is needed.
rm -f "${STATE:?}"/*; mapfile -t names < <(script_names "$t" 12); seed "$t" "${names[@]}"
CREATE_FAIL=1 run stg
if [ "$rc" -ne 0 ] && ! grep -q "delete-backup" "$CALLS"; then ok create_failure_exits; else bad create_failure_exits; fi

# Why: a list that fails must fail the job; a swallowed error would make a broken prune look like a pass.
rm -f "${STATE:?}"/*; mapfile -t names < <(script_names "$t" 12); seed "$t" "${names[@]}"
LIST_FAIL=1 run stg
if [ "$rc" -ne 0 ] && ! grep -q "delete-backup" "$CALLS"; then ok list_failure_exits; else bad "list_failure_exits ($rc)"; fi

# Why: STAGE=prod must back up prod's tables; lib.sh defaults STAGE to stg, which would back up the wrong ones.
rm -f "${STATE:?}"/*
run prod
tables="$(grep -o -- '--table-name [^ ]*' "$CALLS" | sort -u | tr '\n' ' ')"
if [ "$rc" -eq 0 ] && [ "$(grep -c create-backup "$CALLS")" = 3 ] \
  && [ "$tables" = "--table-name auth-gate-console-prod --table-name auth-gate-portal-prod --table-name auth-gate-prod " ]; then ok prod_backs_up_prod_only; else bad "prod_backs_up_prod_only ($tables)"; fi

# Why: STAGE in the environment must not override the argument, and a missing or unknown stage must stop before any call.
STAGE=stg run prod
if grep -q 'table-name auth-gate-prod' "$CALLS" && ! grep -q 'table-name auth-gate-stg' "$CALLS"; then ok argument_beats_env; else bad argument_beats_env; fi
run
if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; then ok missing_stage_dies; else bad missing_stage_dies; fi
run qa
if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; then ok unknown_stage_dies; else bad unknown_stage_dies; fi

exit "$fail"
