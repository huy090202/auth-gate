#!/usr/bin/env bash
# Hermetic test for restore.sh: a stub `aws` logs its argv. Nothing reaches AWS.
# Why: restore creates tables that cost money and must never replace a live table; each guard is the
# line between a recovery and a second outage.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls"
unset AWS_ACCESS_KEY_ID

cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo " $*" >>"$CALLS"
args=" $* "
case "$args" in
  *" dynamodb describe-table "*)
    if [ "${TARGET_EXISTS:-}" = 1 ]; then echo '{"Table":{}}'; exit 0; fi
    echo "An error occurred (ResourceNotFoundException) when calling the DescribeTable operation" >&2; exit 254 ;;
  *" dynamodb restore-table-to-point-in-time "* | *" dynamodb restore-table-from-backup "*) echo '{}' ;;
  *" dynamodb wait table-exists "*) ;;
  *" dynamodb scan "*) echo 42 ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
bad() { echo "FAIL - $1" >&2; fail=1; }
run() { : >"$CALLS"; rc=0; out="$(bash "$dir/restore.sh" "$@" 2>&1)" || rc=$?; }
restored() { grep -c 'dynamodb restore-table' "$CALLS" || true; }

# Why: a live table named as the source of another stage, or a typo, must not start a restore.
run --table auth-gate-prod --to-time 2026-12-07T01:00:00Z
if [ "$rc" -ne 0 ] && [ "$(restored)" = 0 ] && grep -q "not a live table" <<<"$out"; then ok restore_refuses_live_target; else bad "restore_refuses_live_target ($out)"; fi

# Why: restoring over a table that already exists would mix two histories; stop before the restore call.
TARGET_EXISTS=1 run --table auth-gate-stg --to-time 2026-12-07T01:00:00Z
if [ "$rc" -ne 0 ] && [ "$(restored)" = 0 ] && grep -q "already exists" <<<"$out"; then ok restore_refuses_existing_target; else bad "restore_refuses_existing_target ($out)"; fi

# Why: the happy path must restore into <table>-restore-<stamp>, wait for ACTIVE and report the count.
run --table auth-gate-stg --to-time 2026-12-07T01:00:00Z
if [ "$rc" -eq 0 ] && grep -qE 'restore-table-to-point-in-time .*--target-table-name auth-gate-stg-restore-[0-9]{8}T[0-9]{6} ' "$CALLS" \
  && grep -q "wait table-exists" "$CALLS" && grep -qx "items 42" <<<"$out"; then ok restore_to_time; else bad "restore_to_time ($out)"; fi
STAGE=prod run --table auth-gate-console-prod --backup arn:aws:dynamodb:x:1:table/auth-gate-console-prod/backup/b
if [ "$rc" -eq 0 ] && grep -q 'restore-table-from-backup .*--backup-arn arn:aws:dynamodb:x:1:table/auth-gate-console-prod/backup/b' "$CALLS" \
  && grep -q -- '--target-table-name auth-gate-console-prod-restore-' "$CALLS"; then ok restore_from_backup; else bad "restore_from_backup ($out)"; fi

# Why: a restore needs exactly one point to restore to.
run --table auth-gate-stg
if [ "$rc" -ne 0 ] && [ "$(restored)" = 0 ]; then ok needs_a_source; else bad needs_a_source; fi
run --table auth-gate-stg --to-time 2026-12-07T01:00:00Z --backup arn:x
if [ "$rc" -ne 0 ] && [ "$(restored)" = 0 ]; then ok rejects_both_sources; else bad rejects_both_sources; fi

# Why: a zone-less time is read as the operator's local time and restores the wrong point.
for bad_time in 2026-12-07T01:00:00 1 2026-12-07T01:00:00+07:00; do
  run --table auth-gate-stg --to-time "$bad_time"
  if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; then ok "rejects time $bad_time"; else bad "accepted time $bad_time"; fi
done

# Why: a backup of another table would restore foreign data under this table's name.
run --table auth-gate-stg --backup arn:aws:dynamodb:x:1:table/auth-gate-portal-stg/backup/b
if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; then ok rejects_foreign_backup; else bad rejects_foreign_backup; fi

exit "$fail"
