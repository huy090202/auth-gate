#!/usr/bin/env bash
# shellcheck disable=SC2016 # the probe bodies expand inside the child shell
# Hermetic test for scripts/domain/lib.sh: a stub `aws` first in PATH answers from $SCENARIO.
# Nothing reaches AWS, and ~/.aws is never read.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_PROFILE=stub STAGE=t AWS_REGION=ap-southeast-1

# Scenarios: absent, no-arn, pending, issued, denied.
cat >"$tmp/bin/aws" <<'STUB'
#!/usr/bin/env bash
args=" $* "
notfound() { echo "An error occurred (ParameterNotFound) when calling the GetParameter operation" >&2; exit 254; }
case "$args" in
  *" ssm get-parameter "*)
    [ "$SCENARIO" = denied ] && { echo "An error occurred (AccessDeniedException) when calling the GetParameter operation" >&2; exit 254; }
    case "$args" in
      *"/credo/auth-gate/t/domain "*) [ "$SCENARIO" = absent ] && notfound; echo example.com ;;
      *"/credo/auth-gate/t/certificate-arn "*) [ "$SCENARIO" = no-arn ] && notfound; echo arn:cert ;;
      *) echo "stub: unexpected parameter: $args" >&2; exit 255 ;;
    esac ;;
  *" acm describe-certificate "*)
    case "$args" in
      *" --region us-east-1 "*) ;;
      *) echo "stub: acm call without --region us-east-1: $args" >&2; exit 255 ;;
    esac
    [ "$SCENARIO" = pending ] && echo PENDING_VALIDATION || echo ISSUED ;;
  *) echo "stub: unexpected call: $args" >&2; exit 255 ;;
esac
STUB
chmod +x "$tmp/bin/aws"
export PATH="$tmp/bin:$PATH"

fail=0
ok() { echo "ok - $1"; }
nok() { echo "not ok - $1"; fail=1; }

# Each case runs in a fresh shell, as a deploy script would source the libs.
probe() {
  export SCENARIO="$1"
  bash -c '
    set -euo pipefail
    . "$1/scripts/setup-and-deploy/lib.sh"
    . "$1/scripts/domain/lib.sh"
    '"$2"'
  ' _ "$root" >"$tmp/out" 2>&1
}

# The caller's options must not matter: no set -e, and domain_config under if.
probe_noe() {
  export SCENARIO="$1"
  bash -c '
    . "$1/scripts/setup-and-deploy/lib.sh"
    . "$1/scripts/domain/lib.sh"
    if domain_config; then echo "continued: [$DOMAIN]"; fi
    echo "continued after domain_config"
  ' _ "$root" >"$tmp/out" 2>&1
}
for sc in denied no-arn pending; do
  if probe_noe "$sc"; then nok "no set -e, under if, $sc: stops the script"; elif grep -q continued "$tmp/out"; then nok "no set -e, under if, $sc: stops the script"; else ok "no set -e, under if, $sc: stops the script"; fi
done

if probe absent 'domain_config; echo "[$DOMAIN][$CERT_ARN]"' && [ "$(cat "$tmp/out")" = "[][]" ]; then ok "domain absent: both empty, exit 0"; else nok "domain absent: both empty, exit 0"; fi

if probe no-arn 'domain_config'; then nok "domain without arn: dies"; else
  if grep -q 00-cert.sh "$tmp/out"; then ok "domain without arn: dies naming 00-cert.sh"; else nok "domain without arn: dies naming 00-cert.sh"; fi
fi

if probe pending 'domain_config'; then nok "pending certificate: dies"; else
  if grep -q 00-cert.sh "$tmp/out"; then ok "pending certificate: dies naming 00-cert.sh"; else nok "pending certificate: dies naming 00-cert.sh"; fi
fi

if probe issued 'domain_config; echo "[$DOMAIN][$CERT_ARN]"' && [ "$(cat "$tmp/out")" = "[example.com][arn:cert]" ]; then ok "issued: both set"; else nok "issued: both set"; fi

if probe denied 'domain_config'; then nok "SSM AccessDenied: dies"; else
  if grep -q AccessDenied "$tmp/out"; then ok "SSM AccessDenied: dies, error shown"; else nok "SSM AccessDenied: dies, error shown"; fi
fi

# Why: prod owns the bare names; every other stage carries its name so two stages never claim one host.
probe issued 'STAGE=prod; DOMAIN=authgatehq.com; echo "$(app_host api) $(app_host admin) $(app_host "")"' || true
if [ "$(cat "$tmp/out")" = "api.authgatehq.com admin.authgatehq.com authgatehq.com" ]; then ok app_host_prod; else nok app_host_prod; fi
probe issued 'STAGE=stg; DOMAIN=authgatehq.com; echo "$(app_host api) $(app_host portal) $(app_host "")"' || true
if [ "$(cat "$tmp/out")" = "api-stg.authgatehq.com portal-stg.authgatehq.com authgatehq.com" ]; then ok app_host_stg; else nok app_host_stg; fi
probe issued 'STAGE=dev; DOMAIN=authgatehq.com; app_host api' || true
if [ "$(cat "$tmp/out")" = "api-dev.authgatehq.com" ]; then ok app_host_other_stage; else nok app_host_other_stage; fi

# Why: raise-app-limits.sh refuses prod, so a failed PATCH on prod must print a manual command that
# works, never one that refuses, and it must not put the key or a client id on screen.
cat >"$tmp/bin/curl" <<'CURLSTUB'
#!/usr/bin/env bash
printf '500'
CURLSTUB
chmod +x "$tmp/bin/curl"
probe issued 'STAGE=prod; d="$(mktemp -d)"; echo "k: s3cret" >"$d/h"; set_app_rate_limit https://api.authgatehq.com real-client-id "$d/h" "$d"' || true
if grep -q "curl -sS -X PATCH" "$tmp/out" && grep -q "<client-id>" "$tmp/out" && grep -q -- '-H @"' "$tmp/out" \
  && ! grep -q "ADMIN_PROFILE=default STAGE=prod scripts/perf/raise-app-limits.sh" "$tmp/out" \
  && ! grep -q -e real-client-id -e s3cret "$tmp/out"; then ok "set_app_rate_limit on prod prints the manual PATCH"; else nok "set_app_rate_limit on prod prints the manual PATCH"; cat "$tmp/out"; fi
probe issued 'STAGE=stg; d="$(mktemp -d)"; echo "k: s3cret" >"$d/h"; set_app_rate_limit https://x real-client-id "$d/h" "$d"' || true
if grep -q "scripts/perf/raise-app-limits.sh" "$tmp/out"; then ok "set_app_rate_limit on stg still names raise-app-limits.sh"; else nok "set_app_rate_limit on stg still names raise-app-limits.sh"; fi

exit "$fail"
