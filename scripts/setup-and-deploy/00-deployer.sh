#!/usr/bin/env bash
# Create the IAM user auth-gate-deployer with the stg rendering of infra/deployer-policy.json and
# infra/deployer-policy-edge.json (and the prod policies, attached to nobody), the permissions boundaries auth-gate-boundary and
# auth-gate-boundary-prod from infra/role-boundary.json, and a local AWS profile of the same name, which the other scripts use by default. Rerun it after changing either JSON.
# Run with an admin profile: ADMIN_PROFILE=default ./00-deployer.sh
# The secret access key goes straight into ~/.aws/credentials; it is never printed.
set -euo pipefail
# shellcheck source=lib.sh
# shellcheck source-path=SCRIPTDIR
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

command -v jq >/dev/null || die "jq is required"

USER_NAME=auth-gate-deployer
BOUNDARY_NAME=auth-gate-boundary
admin=(--profile "${ADMIN_PROFILE:-default}")

if aws iam get-user "${admin[@]}" --user-name "$USER_NAME" >/dev/null 2>&1; then
  echo "user $USER_NAME exists; updating its policy only"
else
  aws iam create-user "${admin[@]}" --user-name "$USER_NAME" >/dev/null
  echo "created user $USER_NAME"
fi

account="$(aws sts get-caller-identity "${admin[@]}" --query Account --output text)"

# The ceiling on every auth-gate-* role. One per stage: infra/role-boundary.json is a template
# like the deployer ones, so a role under stg's boundary cannot reach prod's table, parameters or
# key. stg keeps the name auth-gate-boundary; prod is auth-gate-boundary-prod. They come before
# the deployer policies, which only let the deployer make roles under its own stage's boundary,
# and before the early exit on an existing access key.
# ensure_boundary <name> <stage>: create the policy, or add a version if the rendered JSON differs.
ensure_boundary() {
  local name="$1" stage="$2" arn doc default_version current count oldest new_version
  arn="arn:aws:iam::$account:policy/$name"
  doc="$("$ROOT/scripts/setup-and-deploy/render-policy.sh" "$stage" "$ROOT/infra/role-boundary.json")" \
    || die "could not render role-boundary.json for $stage"
  if default_version="$(aws iam get-policy "${admin[@]}" --policy-arn "$arn" \
    --query Policy.DefaultVersionId --output text 2>/dev/null)"; then
    current="$(aws iam get-policy-version "${admin[@]}" --policy-arn "$arn" --version-id "$default_version" \
      --query PolicyVersion.Document --output json | jq -Sc .)"
    if [ "$current" = "$(jq -Sc . <<<"$doc")" ]; then
      echo "boundary $name unchanged ($default_version)"
    else
      # IAM keeps at most 5 versions, and never lets the default one go.
      count="$(aws iam list-policy-versions "${admin[@]}" --policy-arn "$arn" \
        --query 'length(Versions)' --output text)"
      if [ "$count" -ge 5 ]; then
        oldest="$(aws iam list-policy-versions "${admin[@]}" --policy-arn "$arn" \
          --query 'sort_by(Versions[?!IsDefaultVersion], &CreateDate)[0].VersionId' --output text)"
        aws iam delete-policy-version "${admin[@]}" --policy-arn "$arn" --version-id "$oldest"
        echo "removed boundary version $oldest"
      fi
      new_version="$(aws iam create-policy-version "${admin[@]}" --policy-arn "$arn" \
        --policy-document "$doc" --set-as-default --query PolicyVersion.VersionId --output text)"
      echo "boundary $name updated to $new_version (was $default_version)"
    fi
  else
    aws iam create-policy "${admin[@]}" --policy-name "$name" --policy-document "$doc" >/dev/null
    echo "created boundary $name"
  fi
}
tmp_err="$(mktemp)"
# stg's narrowed boundary allows kms:Sign only on a key tagged stage=stg, and the narrowed deployer
# policies let stg's CI change only distributions tagged stage=stg. Applied before those tags
# exist, they would deny stg's own functions and CI, so refuse. A fresh account has no alias and no
# stack yet; only a not-found answer skips the check. Any other error (expired login, AccessDenied,
# network) stops here, so nothing narrows on a resource nobody looked at.
if stg_key="$(aws kms describe-key "${admin[@]}" --key-id alias/auth-gate-stg \
  --query KeyMetadata.KeyId --output text 2>"$tmp_err")"; then
  stg_tag="$(aws kms list-resource-tags "${admin[@]}" --key-id "$stg_key" \
    --query "Tags[?TagKey=='stage'].TagValue | [0]" --output text)" \
    || die "cannot read the tags of stg's signing key; check the admin login and rerun"
  [ "$stg_tag" = stg ] || die "stg's signing key (alias/auth-gate-stg) lacks the tag stage=stg. Tag the stg key and all three stg distributions first (spec section 8, step 1), then rerun"
elif ! grep -q NotFoundException "$tmp_err"; then
  die "cannot look up stg's signing key (alias/auth-gate-stg): $(head -c 300 "$tmp_err")"
fi
for stg_stack in auth-gate-stg auth-gate-console-stg auth-gate-portal-stg; do
  if stg_dist="$(aws cloudformation describe-stack-resource "${admin[@]}" --stack-name "$stg_stack" \
    --logical-resource-id Distribution --query StackResourceDetail.PhysicalResourceId --output text 2>"$tmp_err")"; then
    stg_tag="$(aws cloudfront list-tags-for-resource "${admin[@]}" \
      --resource "arn:aws:cloudfront::$account:distribution/$stg_dist" \
      --query "Tags.Items[?Key=='stage'].Value | [0]" --output text)" \
      || die "cannot read the tags of the distribution of $stg_stack; check the admin login and rerun"
    [ "$stg_tag" = stg ] || die "the distribution of $stg_stack lacks the tag stage=stg. Tag the stg key and all three stg distributions first (spec section 8, step 1), then rerun"
  elif ! grep -q 'does not exist' "$tmp_err"; then
    die "cannot look up the distribution of $stg_stack: $(head -c 300 "$tmp_err")"
  fi
done
rm -f "$tmp_err"
ensure_boundary "$BOUNDARY_NAME" stg
ensure_boundary "$BOUNDARY_NAME-prod" prod

# Managed policies, not inline: inline user policies are capped at 2 KB, and one managed policy
# at 6144 non-whitespace characters, so the rights are split in files. The two infra/deployer-*
# files together make up a stage's deployer: the distribution and edge functions go in the second.
# Each is a template with ${STAGE}; render-policy.sh fills it in, so a policy names only its own
# stage's resources. stg keeps the original unsuffixed names, which stay attached to the user.
# prod gets -prod names that are attached to no user: the prod CI role uses them, and no long-lived
# prod key exists. infra/ops-policy.json (backups, alarms, SNS, metric filters) is prod only.
# ensure_policy <name> <stage> <file> [attach]: create the policy or add a version, then, if
# "attach" is given, attach it to the user. The document is passed inline: no temp file, no trap.
ensure_policy() {
  local name="$1" stage="$2" file="$3" attach="${4:-}" doc arn oldest
  doc="$("$ROOT/scripts/setup-and-deploy/render-policy.sh" "$stage" "$ROOT/infra/$file")" \
    || die "could not render $file for $stage"
  arn="arn:aws:iam::$account:policy/$name"
  if aws iam get-policy "${admin[@]}" --policy-arn "$arn" >/dev/null 2>&1; then
    # IAM keeps at most 5 versions; drop the oldest non-default one before adding a new one.
    oldest="$(aws iam list-policy-versions "${admin[@]}" --policy-arn "$arn" \
      --query 'reverse(Versions[?!IsDefaultVersion])[0].VersionId' --output text)"
    if [ "$oldest" != "None" ]; then
      aws iam delete-policy-version "${admin[@]}" --policy-arn "$arn" --version-id "$oldest"
    fi
    aws iam create-policy-version "${admin[@]}" --policy-arn "$arn" \
      --policy-document "$doc" --set-as-default >/dev/null
    echo "updated policy $name"
  else
    aws iam create-policy "${admin[@]}" --policy-name "$name" --policy-document "$doc" >/dev/null
    echo "created policy $name"
  fi
  if [ -n "$attach" ]; then
    aws iam attach-user-policy "${admin[@]}" --user-name "$USER_NAME" --policy-arn "$arn"
  fi
}
# The edge policy first: a rerun that stops after the first call must not leave the deployer without CloudFront rights.
ensure_policy "$USER_NAME-edge-policy" stg deployer-policy-edge.json attach
ensure_policy "$USER_NAME-policy" stg deployer-policy.json attach
# prod: not attached to the user.
ensure_policy "$USER_NAME-edge-policy-prod" prod deployer-policy-edge.json
ensure_policy "$USER_NAME-policy-prod" prod deployer-policy.json
ensure_policy "auth-gate-ops-policy-prod" prod ops-policy.json

if aws configure get aws_access_key_id --profile "$USER_NAME" >/dev/null 2>&1; then
  echo "profile $USER_NAME already configured; not creating another access key"
  exit 0
fi

# IAM returns the secret only once, so everything that can fail first goes before create-access-key.
# lib.sh and this script set no other EXIT trap, so this one overwrites nothing.
csv="$(mktemp)"
trap 'rm -f "$csv"' EXIT
aws configure set region "$REGION" --profile "$USER_NAME"
aws configure set output json --profile "$USER_NAME"

read -r key_id secret < <(aws iam create-access-key "${admin[@]}" --user-name "$USER_NAME" \
  --query 'AccessKey.[AccessKeyId,SecretAccessKey]' --output text)
# Imported from a file because aws configure set would put the secret on argv. printf is a builtin,
# mktemp makes the file 0600, and import names the profile after the User Name column.
if ! { printf 'User Name,Access key ID,Secret access key\n%s,%s,%s\n' "$USER_NAME" "$key_id" "$secret" >"$csv" \
  && aws configure import --csv "file://$csv" >/dev/null; }; then
  die "access key $key_id exists in IAM but its secret was not saved and is lost. Delete the key, then rerun this script: aws iam delete-access-key ${admin[*]} --user-name $USER_NAME --access-key-id $key_id"
fi
echo "configured profile $USER_NAME (key $key_id)"
