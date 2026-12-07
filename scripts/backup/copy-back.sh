#!/usr/bin/env bash
# Copy items from a restored table into a live table. Dry run unless --apply. Run by hand with the
# admin profile; STAGE (default stg) says which stage's tables are live.
#   ADMIN_PROFILE=default STAGE=prod scripts/backup/copy-back.sh --from RESTORED --to LIVE [--pk-prefix P] [--apply]
# The tables key on pk (HASH) and sk (RANGE). --pk-prefix keeps items whose pk begins with P.
# Item data never reaches argv: it travels in mode-600 temp files that are removed on exit.
set -euo pipefail
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
export AWS_PROFILE="${ADMIN_PROFILE:-default}"

from="" to="" prefix="" apply=0
while [ $# -gt 0 ]; do
  case "$1" in
    --from) [ $# -ge 2 ] || die "--from needs a value"; from="$2"; shift 2 ;;
    --to) [ $# -ge 2 ] || die "--to needs a value"; to="$2"; shift 2 ;;
    --pk-prefix) [ $# -ge 2 ] || die "--pk-prefix needs a value"; prefix="$2"; shift 2 ;;
    --apply) apply=1; shift ;;
    *) die "unknown argument: $1" ;;
  esac
done
[ -n "$from" ] && [ -n "$to" ] || die "--from and --to are required"
is_live_table "$to" || die "--to $to is not a live table of stage $STAGE"
# The source must be a restore, never a live table of either stage.
for s in stg prod; do
  for t in auth-gate-$s auth-gate-console-$s auth-gate-portal-$s; do
    [ "$t" != "$from" ] || die "--from $from is a live table"
  done
done
[[ "$from" =~ ^$to-restore-[0-9]{8}T[0-9]{6}$ ]] || die "--from must be a restore of $to (named $to-restore-<stamp>)"

umask 077
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
items="$tmp/items.json"

scan=(aws dynamodb scan --region "$REGION" --table-name "$from" --output json)
if [ -n "$prefix" ]; then
  jq -n --arg p "$prefix" '{":p": {"S": $p}}' >"$tmp/values.json"
  scan+=(--filter-expression 'begins_with(pk, :p)' --expression-attribute-values "file://$tmp/values.json")
fi
# The CLI follows LastEvaluatedKey itself and merges the pages.
"${scan[@]}" | jq '[.Items[]?]' >"$items" || die "scan of $from failed"
n="$(jq 'length' "$items")"

if [ "$n" -eq 0 ]; then
  echo "nothing to copy: no items match"
  exit 0
fi
if [ "$apply" != 1 ]; then
  echo "would copy $n items"
  exit 0
fi

want="copy $n items to $to"
printf "Type '%s' to write: " "$want" >&2
read -r answer || answer=""
[ "$answer" = "$want" ] || die "confirmation did not match; nothing written"

max_retries=6
base="${RETRY_SLEEP_BASE:-0.2}"
i=0
while [ "$i" -lt "$n" ]; do
  jq -c --arg t "$to" --argjson i "$i" '{($t): [.[$i:$i+25][] | {PutRequest: {Item: .}}]}' "$items" >"$tmp/req.json"
  attempt=0
  while :; do
    aws dynamodb batch-write-item --region "$REGION" --request-items "file://$tmp/req.json" --output json >"$tmp/resp.json" \
      || die "batch-write-item failed at item $i; the live table may be partly written"
    jq -c '.UnprocessedItems // {} | if length == 0 then empty else . end' "$tmp/resp.json" >"$tmp/req.next"
    [ -s "$tmp/req.next" ] || break
    [ "$attempt" -lt "$max_retries" ] || die "items still unprocessed after $max_retries retries at item $i; the live table is partly written"
    mv "$tmp/req.next" "$tmp/req.json"
    sleep "$(awk -v b="$base" -v a="$attempt" 'BEGIN { print b * 2 ^ a }')"
    attempt=$((attempt + 1))
  done
  i=$((i + 25))
done
echo "copied $n items to $to"
