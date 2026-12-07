#!/usr/bin/env bash
# Hermetic test for copy-back.sh: a stub `aws` serves a scan result and logs its argv. Nothing
# reaches AWS.
# Why: copy-back writes into live tables; each guard is the line between a recovery and a second outage.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls" RETRY_SLEEP_BASE=0 TMPDIR="$tmp"
unset AWS_ACCESS_KEY_ID

# scan returns ITEMS items (pk "c#<n>"); with a begins_with filter only MATCH of them.
# batch-write-item copies the request to WRITES; UNPROCESSED=n leaves the first item of the first n
# calls unprocessed, "always" leaves it unprocessed every time.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo " $*" >>"$CALLS"
args=" $* "
case "$args" in
  *" dynamodb scan "*)
    n="${ITEMS:-3}"
    case "$args" in *begins_with*) n="${MATCH:-0}" ;; esac
    jq -n --argjson n "$n" '{Items: [range($n) | {pk: {S: "c#\(.)"}, sk: {S: "x"}, secret: {S: "sekret-item-data"}}]}' ;;
  *" dynamodb batch-write-item "*)
    f="${args#*--request-items file://}"; f="${f%% *}"
    stat -c %a "$f" >>"$CALLS.modes"
    cp "$f" "$CALLS.write.$(wc -l <"$CALLS.modes")"
    calls="$(wc -l <"$CALLS.modes")"
    if [ "${UNPROCESSED:-0}" = always ] || [ "$calls" -le "${UNPROCESSED:-0}" ]; then
      jq -c '{UnprocessedItems: (to_entries | map({key, value: .value[:1]}) | from_entries)}' "$f"
    else echo '{"UnprocessedItems":{}}'; fi ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
exit 0
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
bad() { echo "FAIL - $1" >&2; fail=1; }
# run <stdin> [script args]; sets rc and out, resets the logs.
run() {
  local input="$1"
  shift
  : >"$CALLS"; : >"$CALLS.modes"; rm -f "$CALLS".write.*
  rc=0
  out="$(bash "$dir/copy-back.sh" "$@" <<<"$input" 2>&1)" || rc=$?
}
writes() { grep -c 'batch-write-item' "$CALLS" || true; }
base=(--from auth-gate-stg-restore-20261207T010101 --to auth-gate-stg)

# Why: the default must be a look, not a write.
ITEMS=3 run "" "${base[@]}"
if [ "$rc" -eq 0 ] && grep -q "would copy 3 items" <<<"$out" && [ "$(writes)" = 0 ]; then ok copyback_dry_run_writes_nothing; else bad "copyback_dry_run_writes_nothing ($out)"; fi

# Why: a wrong, empty or missing answer must never write.
ITEMS=3 run "copy 3 items" "${base[@]}" --apply
if [ "$rc" -ne 0 ] && [ "$(writes)" = 0 ]; then ok copyback_apply_needs_words; else bad "copyback_apply_needs_words ($out)"; fi
ITEMS=3 run "" "${base[@]}" --apply
if [ "$rc" -ne 0 ] && [ "$(writes)" = 0 ]; then ok copyback_empty_answer_is_no; else bad copyback_empty_answer_is_no; fi
: >"$CALLS"; rc=0
out="$(ITEMS=3 bash "$dir/copy-back.sh" "${base[@]}" --apply </dev/null 2>&1)" || rc=$?
if [ "$rc" -ne 0 ] && [ "$(writes)" = 0 ]; then ok copyback_eof_is_no; else bad copyback_eof_is_no; fi

# Why: a restore copied over a live table, or a copy into a table that is not live, is the outage itself.
run "" --from auth-gate-stg --to auth-gate-stg
if [ "$rc" -ne 0 ] && grep -q "is a live table" <<<"$out" && [ ! -s "$CALLS" ]; then ok copyback_refuses_live_source; else bad copyback_refuses_live_source; fi
run "" --from auth-gate-prod --to auth-gate-stg
if [ "$rc" -ne 0 ] && [ ! -s "$CALLS" ]; then ok copyback_refuses_other_stage_live_source; else bad copyback_refuses_other_stage_live_source; fi
run "" --from auth-gate-stg-restore-20261207T010101 --to auth-gate-stg-restore-20261207T020202
if [ "$rc" -ne 0 ] && grep -q "not a live table" <<<"$out" && [ ! -s "$CALLS" ]; then ok copyback_refuses_non_live_target; else bad copyback_refuses_non_live_target; fi

# Why: the portal's restore copied into the AuthGate table would mix two data sets.
run "" --from auth-gate-portal-stg-restore-20261207T010101 --to auth-gate-stg
if [ "$rc" -ne 0 ] && grep -q "must be a restore of" <<<"$out" && [ ! -s "$CALLS" ]; then ok copyback_refuses_foreign_restore; else bad copyback_refuses_foreign_restore; fi

# Why: an empty match is not an error and must not ask for a confirmation or write.
MATCH=0 run "" "${base[@]}" --pk-prefix zzz --apply
if [ "$rc" -eq 0 ] && [ "$(writes)" = 0 ]; then ok copyback_empty_prefix_match; else bad "copyback_empty_prefix_match ($out)"; fi

# Why: the prefix filter must be applied to the key attribute the tables use (pk).
MATCH=2 run "copy 2 items to auth-gate-stg" "${base[@]}" --pk-prefix c# --apply
if [ "$rc" -eq 0 ] && grep -q "begins_with(pk, :p)" "$CALLS" && [ "$(writes)" = 1 ]; then ok copyback_prefix_filter; else bad "copyback_prefix_filter ($out)"; fi

# Why: 60 items must go out as 25, 25, 10 (the BatchWriteItem limit), into the --to table only.
ITEMS=60 run "copy 60 items to auth-gate-stg" "${base[@]}" --apply
sizes="$(for f in "$CALLS".write.*; do jq '.["auth-gate-stg"] | length' "$f"; done | tr '\n' ' ')"
if [ "$rc" -eq 0 ] && [ "$sizes" = "25 25 10 " ]; then ok copyback_batches_of_25; else bad "copyback_batches_of_25 ($sizes)"; fi

# Why: DynamoDB returns throttled items as UnprocessedItems; they must be retried, not dropped.
ITEMS=3 UNPROCESSED=2 run "copy 3 items to auth-gate-stg" "${base[@]}" --apply
if [ "$rc" -eq 0 ] && [ "$(writes)" = 3 ]; then ok copyback_retries_unprocessed; else bad "copyback_retries_unprocessed ($(writes) $out)"; fi

# Why: a throttled table must end the run with an error, not retry forever or report success.
ITEMS=3 UNPROCESSED=always run "copy 3 items to auth-gate-stg" "${base[@]}" --apply
if [ "$rc" -ne 0 ] && grep -q "still unprocessed" <<<"$out" && [ "$(writes)" = 7 ]; then ok copyback_bounded_retries; else bad "copyback_bounded_retries ($(writes) $out)"; fi

# Why: item data must never reach argv (ps, logs) or the terminal, and its temp files must be private and gone.
ITEMS=3 run "copy 3 items to auth-gate-stg" "${base[@]}" --apply
if [ "$rc" -eq 0 ] && ! grep -q "sekret-item-data" "$CALLS" && ! grep -q "sekret-item-data" <<<"$out" \
  && [ "$(sort -u "$CALLS.modes")" = 600 ] && ! compgen -G "$tmp/tmp.*" >/dev/null; then ok copyback_item_data_private; else bad "copyback_item_data_private ($(cat "$CALLS.modes"))"; fi

exit "$fail"
