#!/usr/bin/env bash
# Owner-only: run cmd/loadtest against a stage (stg by default), optionally sweeping the verify
# function's memory size, and print the server-side numbers for each value. Costs money: the
# estimate is printed and a typed confirmation is required. Never prints a key.
#   ADMIN_PROFILE=default scripts/perf/loadtest.sh [--memory 256,1024,1769] [--i-know] [-- <cmd/loadtest flags>]
# Stage prod is always refused. --i-know lifts the load test caps; it does not lift the prod refusal.
set -euo pipefail
# shellcheck source=../setup-and-deploy/lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/../setup-and-deploy/lib.sh"

[ "$STAGE" != prod ] || die "loadtest refuses stage prod"

# The verify function's memory is changed here, which the deployer role may not do.
export AWS_PROFILE="${ADMIN_PROFILE:-default}"
cd "$ROOT"

memory=""
i_know=0
extra=()
while [ $# -gt 0 ]; do
  case "$1" in
    --memory) [ $# -ge 2 ] || die "--memory needs a value"; memory="$2"; shift 2 ;;
    --i-know) i_know=1; shift ;;
    --) shift; extra=("$@"); break ;;
    *) die "unknown argument: $1" ;;
  esac
done
# Only --i-know lifts the caps, and the target is the stage's own BaseUrl.
for a in "${extra[@]}"; do
  case "$a" in
    -max-rate | -max-rate=* | --max-rate | --max-rate=* | -max-step | -max-step=* | --max-step | --max-step=* \
      | -max-requests | -max-requests=* | --max-requests | --max-requests=* | -base-url | -base-url=* | --base-url | --base-url=* \
      | -out | -out=* | --out | --out=* | -cleanup | -cleanup=* | --cleanup | --cleanup=*)
      die "flag ${a%%=*} is set by this script; use --i-know to lift the caps" ;;
  esac
done
if [ -n "$memory" ]; then
  [[ "$memory" =~ ^[0-9]+(,[0-9]+)*$ ]] || die "--memory takes a comma-separated list of sizes in MB"
fi

# Rates and step as cmd/loadtest will see them (its defaults unless the extra flags override them).
rates="5,10,20"
step="3m"
ramp=0
for ((i = 0; i < ${#extra[@]}; i++)); do
  case "${extra[i]}" in
    -rates | --rates) rates="${extra[i + 1]:-}" ;;
    -rates=* | --rates=*) rates="${extra[i]#*=}" ;;
    -step | --step) step="${extra[i + 1]:-}" ;;
    -step=* | --step=*) step="${extra[i]#*=}" ;;
    -ramp | --ramp | -ramp=true | --ramp=true) ramp=1 ;;
  esac
done

step_seconds() {
  local s="$1" total=0 num unit
  [[ "$s" =~ ^([0-9]+[hms])+$ ]] || die "cannot read -step '$s' (use forms such as 3m, 90s, 1h30m)"
  while [[ "$s" =~ ^([0-9]+)([hms])(.*)$ ]]; do
    num="${BASH_REMATCH[1]}" unit="${BASH_REMATCH[2]}" s="${BASH_REMATCH[3]}"
    case "$unit" in h) total=$((total + num * 3600)) ;; m) total=$((total + num * 60)) ;; s) total=$((total + num)) ;; esac
  done
  echo "$total"
}
secs="$(step_seconds "$step")"
planned=0
IFS=',' read -ra rate_list <<<"$rates"
for r in "${rate_list[@]}"; do
  [[ "$r" =~ ^[0-9]+$ ]] || die "cannot read -rates '$rates'"
  planned=$((planned + r * secs))
done

# Cost: 0.00005 USD per verification (verify Lambda, KMS Sign, DynamoDB writes), per memory value, rounded up to the cent.
passes=1
[ -z "$memory" ] || { IFS=',' read -ra mem_list <<<"$memory"; passes=${#mem_list[@]}; }
total_verifications=$((planned * passes))
cents=$(((total_verifications * 50 + 9999) / 10000)) # 0.00005 USD = 50 / 1,000,000 USD; cents = n*50/10000
cost="$((cents / 100)).$(printf '%02d' $((cents % 100)))"

output() {
  aws cloudformation describe-stacks --region "$REGION" --stack-name "$STACK" \
    --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text
}
base_url="$(output BaseUrl)"
[ -n "$base_url" ] && [ "$base_url" != "None" ] || die "stack $STACK has no BaseUrl output; run 03-deploy.sh"
base_url="${base_url%/}"

admin_key="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/admin-key" \
  --with-decryption --query Parameter.Value --output text)"
[ -n "$admin_key" ] || die "$PARAM_PREFIX/admin-key is empty"

# The server-side windows below come from this machine's clock. A clock that is off (WSL drifts
# after a sleep) moves each window onto the neighbouring memory value's requests, so refuse more
# than 5 s of skew against the server's Date header. A response served from CloudFront's cache
# carries the origin's Date, so its Age is added back.
headers="$(curl -sS -o /dev/null -D - --max-time 15 "$base_url/.well-known/jwks.json" | tr -d '\r')" || headers=""
server_date="$(sed -n 's/^[Dd]ate: //p' <<<"$headers" | head -n 1)"
age="$(sed -n 's/^[Aa]ge: //p' <<<"$headers" | head -n 1)"
[ -n "$server_date" ] || die "cannot read the server time from $base_url; check the network and run again"
server_now="$(date -u -d "$server_date" +%s 2>/dev/null)" || die "cannot read the server's Date header '$server_date'"
[[ "$age" =~ ^[0-9]+$ ]] || age=0
skew=$(($(date -u +%s) - server_now - age))
if [ "${skew#-}" -gt 5 ]; then
  if [ "$skew" -lt 0 ]; then way="behind"; else way="ahead of"; fi
  die "this machine's clock is ${skew#-} s $way the server; fix it (on WSL: wsl --shutdown) and run again"
fi

fn="auth-gate-$STAGE-verify"
cat <<TXT
Plan for stage $STAGE ($base_url):
  rates (verifications per second): $rates
  step per rate: $step
  memory values: ${memory:-unchanged (no sweep)}
  fixed-rate verifications per pass: $planned, passes: $passes, total: $total_verifications
$([ "$ramp" = 1 ] && echo "  ramp: up to the cap")
Estimate: about $cost USD at 0.00005 USD per verification$([ "$ramp" = 1 ] && echo " (fixed rates only; the ramp adds more, bounded by -max-requests)").
TXT
echo "Type \"loadtest $STAGE\" to run:"
read -r answer || answer=""
if [ "$answer" != "loadtest $STAGE" ]; then
  echo "no change" >&2
  exit 1
fi

scratch="$(mktemp -d)"
echo "Results are written to $scratch"

caps=()
[ "$i_know" = 0 ] || caps=(-max-rate 1000 -max-step 60m -max-requests 10000000)

original=""
restore() {
  local rc=$?
  # Restore runs once and must not be cut short by a second Ctrl-C.
  trap - EXIT
  trap '' INT TERM
  if [ -n "$original" ]; then
    echo "Restoring $fn to $original MB"
    # An interrupted update can still be in progress, and Lambda refuses a second one until it ends.
    if ! { aws lambda wait function-updated-v2 --region "$REGION" --function-name "$fn" \
      && aws lambda update-function-configuration --region "$REGION" --function-name "$fn" --memory-size "$original" >/dev/null \
      && aws lambda wait function-updated-v2 --region "$REGION" --function-name "$fn"; }; then
      echo "ERROR: could not restore $fn. Fix it by hand NOW:" >&2
      echo "  aws lambda update-function-configuration --region $REGION --function-name $fn --memory-size $original" >&2
      rc=1
    fi
  fi
  exit "$rc"
}

# Logs Insights over one window; prints the result rows as field/value pairs, or with "rows" as
# the fourth argument one line per result row.
insights() {
  local start="$1" end="$2" query="$3" shape="${4:-pairs}" id status
  id="$(aws logs start-query --region "$REGION" --log-group-name "/aws/lambda/$fn" \
    --start-time "$start" --end-time "$end" --query-string "$query" --query queryId --output text)"
  for _ in $(seq 1 60); do
    status="$(aws logs get-query-results --region "$REGION" --query-id "$id" --query status --output text)"
    case "$status" in Complete) break ;; Failed | Cancelled | Timeout) echo "  query $status"; return 0 ;; esac
    sleep 2
  done
  if [ "$shape" = rows ]; then
    aws logs get-query-results --region "$REGION" --query-id "$id" \
      --query "results[*][*].join('=',[field,value])" --output text | sed 's/^/  /'
  else
    aws logs get-query-results --region "$REGION" --query-id "$id" \
      --query 'results[][].[field,value]' --output text | sed 's/^/  /'
  fi
}

metric() {
  local name="$1" stat="$2" start="$3" end="$4" window="$5"
  echo "$name ($stat): $(aws cloudwatch get-metric-statistics --region "$REGION" --namespace AWS/Lambda \
    --metric-name "$name" --dimensions "Name=FunctionName,Value=$fn" \
    --start-time "$(date -u -d "@$start" +%Y-%m-%dT%H:%M:%SZ)" --end-time "$(date -u -d "@$end" +%Y-%m-%dT%H:%M:%SZ)" \
    --period "$window" --statistics "$stat" --query "Datapoints[].$stat" --output text)"
}

server_side() {
  local start="$1" end="$2" window=$(($2 - $1))
  window=$(((window + 59) / 60 * 60))
  echo "Server-side, Lambda REPORT lines:"
  insights "$start" "$end" 'filter @type="REPORT" | stats pct(@duration,50) as p50, pct(@duration,95) as p95, pct(@duration,99) as p99, count(@initDuration) as coldStarts'
  echo "Server-side, access line by route:"
  insights "$start" "$end" 'filter ispresent(route) | stats pct(ms,50), pct(ms,95), pct(ms,99), count(*) by route'
  # The window holds every rate of the pass; per minute, n / 60 tells which rate a row belongs to.
  echo "Server-side, verify route by minute (UTC; n / 60 is the rate):"
  insights "$start" "$end" 'filter route="POST /api/challenges/{challengeId}/verify" | stats count(*) as n, pct(ms,50) as p50, pct(ms,99) as p99, max(ms) as max by bin(1m) as minute | sort minute asc' rows
  metric ConcurrentExecutions Maximum "$start" "$end" "$window"
  metric Throttles Sum "$start" "$end" "$window"
}

run_one() {
  local label="$1" start end
  start="$(date +%s)"
  ADMIN_KEY="$admin_key" go run ./cmd/loadtest -base-url "$base_url" -out "$scratch/loadtest-$label.json" "${caps[@]}" "${extra[@]}"
  end="$(date +%s)"
  sleep "${LOGS_SETTLE_SECONDS:-20}" # CloudWatch Logs ingestion lags the run
  echo "== $label =="
  server_side "$start" "$((end + 60))"
}

if [ -z "$memory" ]; then
  run_one current
else
  original="$(aws lambda get-function-configuration --region "$REGION" --function-name "$fn" \
    --query MemorySize --output text)"
  [[ "$original" =~ ^[0-9]+$ ]] || die "cannot read the current MemorySize of $fn"
  trap restore EXIT INT TERM
  for v in "${mem_list[@]}"; do
    aws lambda update-function-configuration --region "$REGION" --function-name "$fn" --memory-size "$v" >/dev/null
    aws lambda wait function-updated-v2 --region "$REGION" --function-name "$fn"
    run_one "$v"
  done
fi
