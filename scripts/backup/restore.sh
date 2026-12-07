#!/usr/bin/env bash
# Restore a live table into a NEW table named <table>-restore-<UTC stamp>. Never touches the live
# table. Run by hand with the admin profile; STAGE (default stg) says which stage's tables are valid.
#   ADMIN_PROFILE=default STAGE=prod scripts/backup/restore.sh --table NAME (--to-time ISO8601 | --backup ARN)
set -euo pipefail
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
export AWS_PROFILE="${ADMIN_PROFILE:-default}"

table="" to_time="" backup_arn=""
while [ $# -gt 0 ]; do
  case "$1" in
    --table) [ $# -ge 2 ] || die "--table needs a value"; table="$2"; shift 2 ;;
    --to-time) [ $# -ge 2 ] || die "--to-time needs a value"; to_time="$2"; shift 2 ;;
    --backup) [ $# -ge 2 ] || die "--backup needs a value"; backup_arn="$2"; shift 2 ;;
    *) die "unknown argument: $1" ;;
  esac
done
[ -n "$table" ] || die "--table is required"
[ -n "$to_time$backup_arn" ] || die "give --to-time or --backup"
[ -z "$to_time" ] || [ -z "$backup_arn" ] || die "give --to-time or --backup, not both"
[ -z "$to_time" ] || [[ "$to_time" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] \
  || die "--to-time must be UTC like 2026-12-07T01:00:00Z"
[ -z "$backup_arn" ] || [[ "$backup_arn" == *":table/$table/backup/"* ]] || die "--backup is not a backup of $table"
is_live_table "$table" || die "$table is not a live table of stage $STAGE"

target="$table-restore-$(date -u +%Y%m%dT%H%M%S)"
is_live_table "$target" && die "restore target $target is a live table"

err="$(aws dynamodb describe-table --region "$REGION" --table-name "$target" 2>&1 >/dev/null)" && die "restore target $target already exists"
case "$err" in *ResourceNotFoundException*) ;; *) die "cannot tell whether $target exists" ;; esac

if [ -n "$to_time" ]; then
  aws dynamodb restore-table-to-point-in-time --region "$REGION" --source-table-name "$table" \
    --target-table-name "$target" --restore-date-time "$to_time" >/dev/null || die "restore failed"
else
  aws dynamodb restore-table-from-backup --region "$REGION" --target-table-name "$target" \
    --backup-arn "$backup_arn" >/dev/null || die "restore failed"
fi
echo "restoring into $target"
aws dynamodb wait table-exists --region "$REGION" --table-name "$target" || die "$target did not become ACTIVE"
n="$(aws dynamodb scan --region "$REGION" --table-name "$target" --select COUNT --query 'Count' --output text)" \
  || die "cannot count items in $target"
echo "table $target"
echo "items $n"
