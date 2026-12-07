#!/usr/bin/env bash
# Back up the three DynamoDB tables of a stage before a deploy, then prune old script backups.
#   scripts/backup/backup.sh STAGE        (STAGE is stg or prod; there is no default)
# Backup names are <table>-<UTC yyyymmddThhmmss>-<sha7>. The newest 10 per table are kept. Only names
# of that exact shape are ever deleted, so manual backups are safe. Runs with the CI role's rights:
# CreateBackup, DescribeBackup, DeleteBackup and ListBackups, nothing more.
set -euo pipefail

# STAGE comes from $1 and is exported BEFORE lib.sh is sourced: its default is stg.
case "${1:-}" in
  stg | prod) STAGE="$1" ;;
  *) echo "error: usage: backup.sh STAGE (stg or prod)" >&2; exit 1 ;;
esac
export STAGE
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# DEPLOY_SHA names the commit being deployed (a rollback deploys an old one). GITHUB_SHA is never
# read: Actions fixes it to the head of main on a dispatch.
sha="${DEPLOY_SHA:-}"
[ -n "$sha" ] || sha="$(git -C "$ROOT" rev-parse HEAD)"
sha7="${sha:0:7}"
[[ "$sha7" =~ ^[0-9a-f]{7}$ ]] || die "cannot derive a 7-character commit hash"
stamp="$(date -u +%Y%m%dT%H%M%S)"
keep=10

# Create every backup first, so that a failure deletes nothing.
for t in $(backup_tables); do
  aws dynamodb create-backup --region "$REGION" --table-name "$t" --backup-name "$t-$stamp-$sha7" >/dev/null \
    || die "create-backup failed for $t"
  echo "backup $t-$stamp-$sha7"
done

# list_script_backups TABLE: "name arn" lines for the table's USER backups, all pages.
list_script_backups() {
  local t="$1" start=() page
  while :; do
    page="$(aws dynamodb list-backups --region "$REGION" --table-name "$t" --backup-type USER ${start[@]+"${start[@]}"} --output json)" \
      || die "list-backups failed for $t"
    jq -r '.BackupSummaries[]? | "\(.BackupName) \(.BackupArn)"' <<<"$page"
    start=()
    next="$(jq -r '.LastEvaluatedBackupArn // empty' <<<"$page")"
    [ -z "$next" ] || start=(--exclusive-start-backup-arn "$next")
    [ "${#start[@]}" -gt 0 ] || break
  done
}

for t in $(backup_tables); do
  # Newest first by the timestamp inside the name: the names of one table share a prefix, so a
  # plain reverse sort orders them by time (and the sha only breaks a same-second tie).
  all="$(list_script_backups "$t")" || die "list-backups failed for $t"
  # grep exits 1 on no match, which is fine; any other status is an error.
  matched="$(grep -E "^$t-[0-9]{8}T[0-9]{6}-[0-9a-f]{7} " <<<"$all")" || [ $? -eq 1 ] || die "filtering backups failed for $t"
  doomed="$(sort -r <<<"$matched" | tail -n +$((keep + 1)))"
  while read -r name arn; do
    [ -n "$name" ] || continue
    aws dynamodb delete-backup --region "$REGION" --backup-arn "$arn" >/dev/null || die "delete-backup failed for $name"
    echo "pruned $name"
  done <<<"$doomed"
done
