#!/usr/bin/env bash
# Deploy stack auth-gate-ops-prod: the alarm topic, its email subscription, two metric filters on
# verify's log, and the 10 alarms (infra/ops.yaml). Prod only. The address is read from SSM
# $PARAM_PREFIX/alarm-email. The first deploy sends a confirmation email: click it once.
#   STAGE=prod ./deploy.sh
set -euo pipefail
# shellcheck source=../setup-and-deploy/lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/../setup-and-deploy/lib.sh"

# The reverse of refuse_prod: only prod has alarms. Dies before any AWS call.
[ "$STAGE" = prod ] || die "ops deploy is for STAGE=prod only (STAGE=$STAGE)"

OPS_STACK="auth-gate-ops-$STAGE"
email="$(aws ssm get-parameter --region "$REGION" --name "$PARAM_PREFIX/alarm-email" \
  --query Parameter.Value --output text)"
if [ -z "$email" ] || [ "$email" = None ]; then die "$PARAM_PREFIX/alarm-email is empty"; fi

# The SAM bucket is shared by every project in the account; the ops policy allows writes only
# under the stack's own prefix in it.
sam deploy --template-file "$ROOT/infra/ops.yaml" \
  --stack-name "$OPS_STACK" --region "$REGION" \
  --resolve-s3 --s3-prefix "$OPS_STACK" \
  --no-confirm-changeset --no-fail-on-empty-changeset \
  --tags "app=auth-gate" "stage=$STAGE" \
  --parameter-overrides "Stage=$STAGE" "AlarmEmail=$email"
echo "Deployed $OPS_STACK. If this is the first deploy, confirm the subscription email."
