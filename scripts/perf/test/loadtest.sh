#!/usr/bin/env bash
# Hermetic test for loadtest.sh: a stub `aws` and a stub `go` log their argv. Nothing reaches AWS.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export ADMIN_PROFILE=stub AWS_REGION=ap-southeast-1 CALLS="$tmp/calls" LOGS_SETTLE_SECONDS=0
unset AWS_ACCESS_KEY_ID

cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo " $*" >>"$CALLS"
[ -z "${ADMIN_KEY:-}" ] || echo "aws saw ADMIN_KEY" >>"$CALLS"
args=" $* "
case "$args" in
  *" lambda wait "*)
    if [ "${WAIT_FAIL_FIRST:-}" = 1 ] && [ ! -e "$CALLS.waited" ]; then touch "$CALLS.waited"; exit 255; fi ;;&
  *" cloudformation describe-stacks "*) echo "https://example.invalid/" ;;
  *" ssm get-parameter "*) echo "sekret-admin" ;;
  *" lambda get-function-configuration "*) echo "${CURRENT_MEMORY:-256}" ;;
  *" lambda update-function-configuration "* | *" lambda wait "*) ;;
  *" logs start-query "*) echo "query-1" ;;
  *" logs get-query-results "*)
    case "$args" in *" status "* | *status*) echo "Complete" ;; *) echo "p50 12" ;; esac ;;
  *" cloudwatch get-metric-statistics "*) echo "0" ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
exit 0
STUB
cat >"$tmp/bin/go" <<'STUB'
#!/usr/bin/env bash
echo "go $*" >>"$CALLS"
[ -z "${ADMIN_KEY:-}" ] || echo "go ADMIN_KEY set" >>"$CALLS"
exit "${GO_EXIT:-0}"
STUB
# The server's clock is this machine's plus SKEW seconds; AGE adds a CloudFront Age header.
cat >"$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
[ "${CURL_FAIL:-}" != 1 ] || exit 6
now=$(($(date -u +%s) + ${SKEW:-0}))
printf 'HTTP/2 200\r\ndate: %s\r\n' "$(date -u -d "@$now" '+%a, %d %b %Y %H:%M:%S GMT')"
[ -z "${AGE:-}" ] || printf 'age: %s\r\n' "$AGE"
printf '\r\n'
STUB
chmod +x "$tmp/bin/aws" "$tmp/bin/go" "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
bad() { echo "FAIL - $1" >&2; fail=1; }

# run <stdin> [script args]; sets rc and out, resets the call log.
run() {
  local input="$1"
  shift
  : >"$CALLS"
  rc=0
  out="$(bash "$dir/loadtest.sh" "$@" <<<"$input" 2>&1)" || rc=$?
}

# Why: a real run against prod would bill and disturb real users.
STAGE=prod run "loadtest prod"
if [ "$rc" -ne 0 ] && grep -q "refuses stage prod" <<<"$out" && [ ! -s "$CALLS" ]; then ok prod_refused; else bad prod_refused; fi

# Why: a stray keystroke must not start traffic or touch the function.
run "nope" --memory 1024
if [ "$rc" -eq 1 ] && grep -q "no change" <<<"$out" \
  && ! grep -q "update-function-configuration" "$CALLS" && ! grep -q "^go " "$CALLS"; then ok no_confirmation_no_change; else bad no_confirmation_no_change; fi

# Why: a failed run must not leave the verify function at the swept memory size.
GO_EXIT=1 CURRENT_MEMORY=256 run "loadtest stg" --memory 1024
mems="$(grep -o -- '--memory-size [0-9]*' "$CALLS" | tr '\n' ' ')"
if [ "$rc" -ne 0 ] && [ "$mems" = "--memory-size 1024 --memory-size 256 " ]; then ok memory_restored_on_failure; else bad "memory_restored_on_failure ($mems)"; fi

# Why: an interrupt mid-update leaves the update in progress; restore must wait before it updates.
rm -f "$CALLS.waited"
WAIT_FAIL_FIRST=1 run "loadtest stg" --memory 1024
seq="$(grep -E 'lambda (wait|update-function-configuration)' "$CALLS" | sed -E 's/.*lambda (wait|update-function-configuration).*(--memory-size [0-9]+)?.*/\1/' | tr '\n' ' ')"
upd="$(grep -o -- '--memory-size [0-9]*' "$CALLS" | tr '\n' ' ')"
if [ "$rc" -ne 0 ] && [ "$seq" = "update-function-configuration wait wait update-function-configuration wait " ] \
  && [ "$upd" = "--memory-size 1024 --memory-size 256 " ]; then ok restore_waits_first; else bad "restore_waits_first ($seq | $upd)"; fi
rm -f "$CALLS.waited"

# Why: only --i-know lifts the caps and only the stack's BaseUrl is the target.
for f in "-max-rate 1000" "--max-rate=1000" "-base-url https://x.invalid" "-cleanup"; do
  # shellcheck disable=SC2086
  run "loadtest stg" --memory 1024 -- $f
  if [ "$rc" -ne 0 ] && ! grep -q "update-function-configuration" "$CALLS" && ! grep -q "^go " "$CALLS"; then ok "rejects $f"; else bad "accepted $f"; fi
done

# Why: the admin key must reach only the child process.
run "loadtest stg"
if [ "$rc" -eq 0 ] && ! grep -q "sekret-admin" <<<"$out" && grep -q "go ADMIN_KEY set" "$CALLS" \
  && ! grep -q "aws saw ADMIN_KEY" "$CALLS"; then ok key_never_printed; else bad key_never_printed; fi

# Why: the guard rails are the default; only --i-know lifts them.
run "loadtest stg" --i-know
if grep -q -- "-max-rate 1000" "$CALLS"; then ok i_know_lifts_caps; else bad i_know_lifts_caps; fi
run "loadtest stg"
if ! grep -q -- "-max-rate" "$CALLS"; then ok caps_default; else bad caps_default; fi

# Why: the windows use this machine's clock; on 2026-12-07 a clock 1 min behind put the 256 MB
# pass's tail into the 1024 MB numbers. A skewed clock must stop the run before it asks or spends.
SKEW=60 run "loadtest stg" --memory 1024
if [ "$rc" -ne 0 ] && grep -q "s behind the server" <<<"$out" && ! grep -q 'Type "loadtest' <<<"$out" \
  && ! grep -q "update-function-configuration" "$CALLS" && ! grep -q "^go " "$CALLS"; then ok clock_skew_refused; else bad clock_skew_refused; fi

# Why: a response from CloudFront's cache carries an old Date; its Age is not skew.
SKEW=-120 AGE=120 run "loadtest stg"
if [ "$rc" -eq 0 ] && grep -q "^go " "$CALLS"; then ok cached_date_uses_age; else bad cached_date_uses_age; fi

# Why: without the server's time the windows cannot be trusted.
CURL_FAIL=1 run "loadtest stg"
if [ "$rc" -ne 0 ] && grep -q "cannot read the server time" <<<"$out" && ! grep -q "^go " "$CALLS"; then ok no_server_time_refused; else bad no_server_time_refused; fi

# Why: the whole-pass numbers mix every rate; the target is read per minute at one rate.
run "loadtest stg"
if grep -q "verify route by minute" <<<"$out" && grep -q "bin(1m)" "$CALLS"; then ok per_minute_printed; else bad per_minute_printed; fi

# Why: the owner must see the planned count before paying: 5x180 + 10x180 + 20x180 = 6300 verifications.
run "nope" -- -ramp
if grep -q "6300" <<<"$out" && grep -q "ramp: up to the cap" <<<"$out"; then ok estimate_printed; else bad estimate_printed; fi

exit "$fail"
