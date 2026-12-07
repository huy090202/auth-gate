# Shared by the backup scripts. Sourced, not run. The caller sets STAGE before sourcing, because
# setup-and-deploy/lib.sh defaults it to stg and would otherwise point a prod run at stg's tables.
# shellcheck shell=bash
# shellcheck source=../setup-and-deploy/lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/../setup-and-deploy/lib.sh"

case "$STAGE" in stg | prod) ;; *) die "unknown stage: $STAGE (want stg or prod)" ;; esac

# backup_tables: the live DynamoDB tables of STAGE, space separated.
backup_tables() {
  echo "auth-gate-$STAGE auth-gate-console-$STAGE auth-gate-portal-$STAGE"
}

# is_live_table NAME: true when NAME is one of this stage's live tables.
is_live_table() {
  local t
  for t in $(backup_tables); do [ "$t" != "$1" ] || return 0; done
  return 1
}
