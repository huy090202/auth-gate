# Reader for the custom-domain configuration. Sourced by the deploy scripts, not run.
# shellcheck shell=bash
#
# The caller has already sourced scripts/setup-and-deploy/lib.sh, which provides STAGE, REGION
# and die(). This file uses the ambient AWS_PROFILE or credentials (the deployer, in CI too),
# never ADMIN_PROFILE, and defines the functions below.
#
#   domain_config   sets DOMAIN and CERT_ARN from SSM. With no `domain` parameter both are
#                   empty (deploy on the CloudFront address). With one, dies unless the
#                   certificate-arn parameter exists and that ACM certificate is ISSUED.
#   app_host PREFIX echoes PREFIX.DOMAIN when STAGE is prod, PREFIX-STAGE.DOMAIN for any other
#                   stage, and DOMAIN for an empty prefix (the apex is the same in every stage).
#   reserved_concurrency FN
#                   echoes the concurrency prod reserves for FN (verify|admin|jwks|portal|console:
#                   100, 10, 10, 10, 10) when STAGE is prod, and nothing for any other stage, so
#                   a stg load test cannot starve prod. Dies on any other FN.
#   set_app_rate_limit API CLIENT_ID HEADERS_FILE TMPDIR
#                   PATCHes the app client to burst 1000 and 500 a second (create ignores the
#                   field). The admin key header comes from HEADERS_FILE, never argv. Dies when
#                   the PATCH fails; the client then exists, so the message names the retry.

# _domain_param NAME: prints the value of /credo/auth-gate/$STAGE/NAME, or nothing when the
# parameter does not exist. Any other failure dies.
_domain_param() {
  local out err rc=0
  err="$(mktemp)"
  out="$(aws ssm get-parameter --region "$REGION" --name "/credo/auth-gate/$STAGE/$1" \
    --query Parameter.Value --output text 2>"$err")" || rc=$?
  if [ "$rc" -ne 0 ]; then
    if grep -q ParameterNotFound "$err"; then
      rm -f "$err"
      return 0
    fi
    echo "error: reading /credo/auth-gate/$STAGE/$1 failed:" >&2
    cat "$err" >&2
    rm -f "$err"
    exit 1
  fi
  rm -f "$err"
  printf '%s' "$out"
}

domain_config() {
  DOMAIN="$(_domain_param domain)" || exit 1
  CERT_ARN=""
  if [ -z "$DOMAIN" ]; then
    return 0
  fi
  CERT_ARN="$(_domain_param certificate-arn)" || exit 1
  [ -n "$CERT_ARN" ] || die "domain $DOMAIN is configured but /credo/auth-gate/$STAGE/certificate-arn is not: run scripts/setup-and-deploy/00-cert.sh $DOMAIN"
  local status
  status="$(aws acm describe-certificate --region us-east-1 --certificate-arn "$CERT_ARN" \
    --query Certificate.Status --output text)" || die "cannot describe certificate $CERT_ARN"
  [ "$status" = ISSUED ] || die "certificate $CERT_ARN is $status, not ISSUED: add its validation CNAME and run scripts/setup-and-deploy/00-cert.sh $DOMAIN --wait"
  export DOMAIN CERT_ARN
}

app_host() {
  if [ -z "${1:-}" ]; then
    echo "$DOMAIN"
  elif [ "$STAGE" = prod ]; then
    echo "$1.$DOMAIN"
  else
    echo "$1-$STAGE.$DOMAIN"
  fi
}

reserved_concurrency() {
  local n
  case "$1" in
    verify) n=100 ;;
    admin | jwks | portal | console) n=10 ;;
    *) die "reserved_concurrency: unknown function '$1'" ;;
  esac
  [ "$STAGE" != prod ] || echo "$n"
}

set_app_rate_limit() {
  local api="$1" client_id="$2" headers="$3" dir="$4" status
  printf '%s' '{"rateLimit":{"burst":1000,"perSecond":500}}' >"$dir/limit-body"
  status="$(curl -sS --connect-timeout 5 --max-time 30 -o "$dir/limit-resp" -w '%{http_code}' -X PATCH "$api/api/clients/$client_id" \
    -H @"$headers" -H 'content-type: application/json' \
    --data-binary @"$dir/limit-body")" || status="network error"
  [[ "$status" == 200 ]] && return 0
  if [ "$STAGE" = prod ]; then
    # raise-app-limits.sh refuses prod, so print the PATCH by hand. The key is read by a builtin
    # printf into a mode-600 file, so it is on no argv; the client id is a placeholder.
    cat >&2 <<EOF
error: the client exists and its key is stored, but its rate limit is still the default (PATCH -> $status).
raise-app-limits.sh refuses prod. Run by hand under admin, with the client id of the app:
  umask 077; h="\$(mktemp)"
  printf 'x-internal-access-key: %s\\n' "\$(aws ssm get-parameter --profile default --region $REGION --name /credo/auth-gate/prod/admin-key --with-decryption --query Parameter.Value --output text)" >"\$h"
  curl -sS -X PATCH "$api/api/clients/<client-id>" -H @"\$h" -H 'content-type: application/json' \\
    --data '{"rateLimit":{"burst":1000,"perSecond":500}}'; rm -f "\$h"
EOF
    exit 1
  fi
  die "the client exists and its key is stored, but its rate limit is still the default (PATCH -> $status). Run: ADMIN_PROFILE=default STAGE=$STAGE scripts/perf/raise-app-limits.sh"
}
