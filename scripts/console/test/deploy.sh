#!/usr/bin/env bash
# Hermetic test for the reserved concurrency scripts/console/deploy.sh passes to sam.
# Stub `aws`, `make`, `pnpm` and `sam` first in PATH, the scripts copied into a scratch tree.
# Nothing reaches AWS, and ~/.aws is never read.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home" "$tmp/tree/scripts/console" "$tmp/tree/scripts/domain" "$tmp/tree/scripts/waf" \
  "$tmp/tree/console-web/dist" "$tmp/tree/infra"
cp "$root/scripts/console/lib.sh" "$root/scripts/console/deploy.sh" "$tmp/tree/scripts/console/"
mkdir -p "$tmp/tree/scripts/lib"
cp "$root/scripts/lib/prod-guards.sh" "$tmp/tree/scripts/lib/"
cp "$root/scripts/domain/lib.sh" "$tmp/tree/scripts/domain/"
cp "$root/scripts/waf/lib.sh" "$tmp/tree/scripts/waf/"
: >"$tmp/tree/console-web/dist/index.html"
: >"$tmp/tree/infra/console.yaml"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub AWS_REGION=ap-southeast-1

# No domain and no web ACL; every parameter exists and every stack output is a URL.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
args=" $* "
case "$args" in
  *" ssm get-parameter "*)
    case "$args" in
      */domain" "*|*/waf-acl-arn" "*) echo "An error occurred (ParameterNotFound) when calling the GetParameter operation" >&2; exit 254 ;;
      *) echo stub ;;
    esac ;;
  *" cloudformation describe-stacks "*) echo "https://out.example" ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
for tool in make pnpm; do printf '#!/usr/bin/env bash\nexit 0\n' >"$tmp/bin/$tool"; done
cat >"$tmp/bin/sam" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$SAM_LOG"
exit 1
STUB
chmod +x "$tmp/bin/"*
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
nok() { echo "not ok - $1"; fail=1; }

run() {
  export SAM_LOG="$tmp/sam.log"
  : >"$SAM_LOG"
  bash "$tmp/tree/scripts/console/deploy.sh" >"$tmp/out" 2>&1 || true
  got="$(grep -o -e '[A-Za-z]*ReservedConcurrency=[0-9]*' "$SAM_LOG" | tr '\n' ' ' || true)"
}

# Why: prod's reservation is what stops a stg load test starving prod; stg must keep the
# unreserved pool.
for stage in prod stg dev; do
  STAGE=$stage run
  if [ "$stage" = prod ]; then want="ReservedConcurrency=10 "; else want=""; fi
  if [ -s "$SAM_LOG" ] && [ "$got" = "$want" ]; then ok "STAGE=$stage: reserved concurrency '$got'"
  else nok "STAGE=$stage: reserved concurrency '$got', want '$want'"; cat "$SAM_LOG" "$tmp/out"; fi
done

# Why: the existing override keeps working on any stage and wins over prod's value.
for stage in stg prod; do
  STAGE=$stage CONSOLE_RESERVED_CONCURRENCY=3 run
  if [ "$got" = "ReservedConcurrency=3 " ]; then ok "STAGE=$stage: CONSOLE_RESERVED_CONCURRENCY=3 wins"
  else nok "STAGE=$stage: override gave '$got'"; cat "$SAM_LOG" "$tmp/out"; fi
done

exit "$fail"
