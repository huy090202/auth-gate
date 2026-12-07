# Deploy and CI

## Deploy

The deploy and smoke steps also run in CI on every merge to `main`
([Continuous deploy](#continuous-deploy)). A person runs them for first deploys, recoveries and
other stages, with AWS access. Prod deploys only from a workflow the owner starts by hand
([Prod](#prod)). They live in `scripts/setup-and-deploy/` and read `STAGE` (default `stg`), `AWS_PROFILE` (default
`auth-gate-deployer`) and `AWS_REGION` (default `ap-southeast-1`):

0. `00-deployer.sh` (once per account and after changing any of the JSON files, with an admin
   profile: `ADMIN_PROFILE=default`): create or update the two permissions boundaries from
   `infra/role-boundary.json`, `auth-gate-boundary` for stg and `auth-gate-boundary-prod` for prod,
   then the IAM user `auth-gate-deployer` with stg's two managed policies and a local AWS profile of
   the same name, and prod's three managed policies, which no user holds. Every policy file is a
   template with `${STAGE}`, which `scripts/setup-and-deploy/render-policy.sh` fills in, so a
   policy names only its own stage's resources ([Prod](#prod)). The deployer's rights are split
   over files because one managed policy holds at most 6144 characters:
   `auth-gate-deployer-policy` from `infra/deployer-policy.json` (CloudFormation, S3, Lambda, the
   IAM roles under the boundary, DynamoDB, KMS, SSM and logs) and
   `auth-gate-deployer-edge-policy` from `infra/deployer-policy-edge.json` (CloudFront
   distributions and policies, edge functions, the ACM certificate rights). Prod's are
   `auth-gate-deployer-policy-prod` and `auth-gate-deployer-edge-policy-prod`, plus
   `auth-gate-ops-policy-prod` from `infra/ops-policy.json` (backups, alarms, SNS, metric filters).
   Stg's pair is attached to the user and to the stg CI role `ci-auth-gate-deploy`; the prod
   three are attached to the prod CI role `ci-auth-gate-deploy-prod` only. The script refuses to
   run if the KMS key behind `alias/auth-gate-stg` lacks the tag `stage = stg`: tag it and the stg
   distributions first ([Deployer scope](#deployer-scope)). The deployer cannot create the stacks:
   a stage's first deploy runs under the admin profile
   ([First deploy of a stage](#first-deploy-of-a-stage)).
1. `00-cert.sh DOMAIN [--wait]` (optional): request the ACM certificate for `DOMAIN` and `*.DOMAIN` in `us-east-1`, record `domain` and `certificate-arn` in SSM, and print the DNS validation record. `03-deploy.sh` then deploys AuthGate on `api.DOMAIN` once the certificate is issued. The rollout is in [the custom-domain runbook](../runbooks/rollout-custom-domain.md).
   When a change adds a right for a Console role (the avatar bucket), the owner reruns this under the
   admin profile before merging: the boundary's avatar rule must cover `auth-gate-console-*` as well
   as `auth-gate-portal-*`.
2. `01-ssm.sh`: write the random `admin-key` and `portal-key` (SecureStrings) and
   `origin-verify` (plain String; CloudFront cannot resolve a SecureString). A parameter that
   exists is kept, and no value ever goes on an argv.
3. `02-build.sh`: cross-compile `bin/bootstrap.zip` for linux/arm64.
4. `03-deploy.sh`: deploy the SAM stack `auth-gate-<stage>` and print the one `BaseUrl`. The
   first deploy of a stage runs under the admin profile; it will fail under the deployer
   ([First deploy of a stage](#first-deploy-of-a-stage)).
   Without a custom domain the first deploy runs twice: it reads the distribution domain,
   then redeploys to set `BASE_URL`, which avoids a CloudFormation dependency cycle.
5. `04-smoke.sh`: run the Bruno collection, then `cmd/smoke`, a real WebAuthn round trip.
6. (once, after the first deploy that has client listing) `05-backfill-clients.sh`
   (`ADMIN_PROFILE=default`): write the list-index item for clients created before it
   existed. It needs `Scan`, which no Lambda role or the deployer has, so it runs under the
   operator profile. Safe to rerun; prints counts only.
7. `99-purge.sh`: tear the stage down, after a typed confirmation. AuthGate's table has
   deletion protection (it holds every client and every user's factors), so a plain
   `delete-stack` fails; `99-purge.sh` turns it off just before the delete. Rebuilding the
   stage afterwards is a first deploy, under the admin profile.

Prerequisites: AWS CLI v2 and SAM CLI. A new AWS account may refuse the distribution with
"Your account must be verified before you can add new CloudFront resources"; only AWS Support
can lift that (open an Account and billing case), so do it before the first deploy.

If a deploy fails, CloudFormation rolls back and leaves the stack in `ROLLBACK_COMPLETE`
(or `ROLLBACK_FAILED`), which cannot be updated: delete it with
`aws cloudformation delete-stack --stack-name auth-gate-<stage>` before deploying again. A
missing deployer permission goes into the file whose statements it belongs with:
`infra/deployer-policy-edge.json` for CloudFront, edge functions and the custom domain,
`infra/deployer-policy.json` for everything else; rerun `00-deployer.sh`.
Both tables have deletion protection, which blocks a plain `delete-stack`: to clear a failed
stack, run `99-purge.sh` (AuthGate) or `scripts/console/purge.sh` (the Console), which turn it
off after their typed confirmation.

### Permissions boundary

The boundary is a ceiling on what any `auth-gate-*` role can do, whatever is attached to it. It is
per stage: `infra/role-boundary.json` is a template with `${STAGE}`, rendered as
`auth-gate-boundary` for stg and `auth-gate-boundary-prod` for prod. Each one names only its own
stage's tables, SSM paths, log groups and avatar buckets, and its KMS rights require the tag
`stage = <stage>`. A deployer can create or change such a role only if the role carries its own
stage's boundary, so stg's CI cannot make a role that reaches prod's table, parameters or key. The
templates pick the boundary from their `Stage` parameter. A right added to a Lambda role must also
go into `infra/role-boundary.json`, followed by `00-deployer.sh`, or the function is denied it at
run time. If a boundary turns out too small, edit that JSON and rerun `00-deployer.sh`: the new
default version applies without CloudFormation.

When the boundary first reaches a stage whose stack already exists, one AuthGate deploy runs
under an admin profile. The deployer may change only roles that already carry the boundary, and
AuthGate's do not yet. If CloudFormation calls `PutRolePolicy` or `AttachRolePolicy` before it
sets the boundary, the deployer is refused; and if that update fails after any role has the
boundary, rollback must remove it, which the deployer may not do. So run, in this order:

1. `00-deployer.sh`, then wait one minute: IAM changes take a moment to apply everywhere.
2. `02-build.sh`, then `AWS_PROFILE=<admin> scripts/setup-and-deploy/03-deploy.sh`, from a tree
   whose template has the boundary.
3. `scripts/console/deploy.sh`, under the deployer. So is every later deploy.

If a deployer-run update stops at `UPDATE_ROLLBACK_FAILED` because it could not remove a
boundary, finish it with an admin profile, then deploy again:
`aws cloudformation continue-update-rollback --profile <admin> --region <region> --stack-name auth-gate-<stage>`.
Tearing down a stack whose roles never got the boundary needs an admin profile too.

### Deployer scope

The deployer's S3, KMS, CloudFront distribution and log rights reach only auth-gate's own
resources:

- **S3:** both deploys upload to their own prefix of the SAM bucket the account shares,
  `aws-sam-cli-managed-default-samclisourcebucket-m5yrn5zzyiu6` (`--s3-prefix
  auth-gate-<stage>`, `auth-gate-console-<stage>`). The deployer may read and write objects
  only under `auth-gate-*` in that bucket, and list only that prefix. Artifacts of deploys from
  before the prefix stay at the bucket root; the lifecycle rules of [Continuous deploy](#continuous-deploy) expire the new ones.
- **KMS:** every right on a key requires the tags `app = auth-gate` and `stage = <the policy's
  stage>`, including `PutKeyPolicy`, `TagResource` and `DescribeKey`, so tagging cannot pull another
  project's key, or another stage's, into scope. `CreateKey` requires the request to carry both.
- **CloudFront:** all three distributions of a stage carry `app = auth-gate` and
  `stage = <stage>`. Reading, changing, deleting, tagging and invalidating a distribution requires
  both tags; creating one requires them in the request. Cache, origin request, response headers and
  origin access control policies stay account-wide: CloudFront has no tag or name condition for
  them (the known gap, in [Prod](#prod)).
- **Logs:** reading log events only from `/aws/lambda/auth-gate-*`.

The tags, the prefix and AuthGate's table protection must be in AWS before the narrowed policy
is. The `stage` tag on stg's key and distributions is put there by hand, before `00-deployer.sh`
([the prod runbook](../runbooks/rollout-prod.md#1-before-the-merge-admin)); the templates keep it
afterwards. Once `00-deployer.sh` applies it, a deploy from a tree without `--s3-prefix` fails at the
upload, so the first rollout runs from `main`, and every other worktree rebases on `main` before
it deploys again:

1. Merge this change to `main`. From `main`, with the old policy still applied: `02-build.sh`,
   `03-deploy.sh`, then `scripts/console/deploy.sh`. The old policy already allows the tags, the
   new prefix and the table update. If this step fails, CloudFormation rolls the update back and
   nothing else has changed yet.
2. `ADMIN_PROFILE=default 00-deployer.sh`, then wait one minute.
3. From `main`, as the deployer: `02-build.sh`, `03-deploy.sh`, `scripts/console/deploy.sh`,
   `04-smoke.sh`, `scripts/console/smoke.sh`. Both builds zip with fresh file times, so both
   deploys upload new code under their prefix and CloudFormation reads the templates from there.
   The one tag-gated write this step exercises is the Console's `create-invalidation` on its
   tagged distribution; the KMS and CloudFront writes that a change would need (`PutKeyPolicy`,
   `TagResource`, `UpdateDistribution`) are shown only by the simulator in step 4.
4. The proofs below, read-only, under the admin profile in a subshell, so it does not leak into
   later deploys. They are for stg's identity, the user `auth-gate-deployer`, which holds the
   unsuffixed policies. The simulator does not read the resources' tags: it evaluates the policy
   against the tag value given as context. So it runs on auth-gate's own key and distribution twice,
   once with `app = auth-gate` and `stage = stg` (expect `allowed`) and once with another value
   (expect `implicitDeny`); the real tags are read at the end. The proofs across stages, stg's
   identities against prod and the prod role against stg, are check 1 of
   [the prod runbook](../runbooks/rollout-prod.md#the-seven-checks-done-condition).

```bash
(
export AWS_PROFILE=default AWS_REGION=ap-southeast-1 STAGE=stg
acct="$(aws sts get-caller-identity --query Account --output text)"
deployer="arn:aws:iam::$acct:user/auth-gate-deployer"
bucket=aws-sam-cli-managed-default-samclisourcebucket-m5yrn5zzyiu6
res() { aws cloudformation describe-stack-resource --stack-name "$1" --logical-resource-id "$2" \
  --query StackResourceDetail.PhysicalResourceId --output text; }
key="$(aws kms describe-key --key-id "$(res "auth-gate-$STAGE" SigningKey)" --query KeyMetadata.Arn --output text)"
dist="arn:aws:cloudfront::$acct:distribution/$(res "auth-gate-$STAGE" Distribution)"
sim() { aws iam simulate-principal-policy --policy-source-arn "$deployer" "$@" \
  --query 'EvaluationResults[].[EvalActionName,EvalResourceName,EvalDecision]' --output table; }
tag() { printf 'ContextKeyName=aws:ResourceTag/%s,ContextKeyValues=%s,ContextKeyType=string' "$1" "$2"; }

# Expect allowed: both tags as they really are.
sim --action-names kms:PutKeyPolicy kms:TagResource --resource-arns "$key" --context-entries "$(tag app auth-gate)" "$(tag stage "$STAGE")"
sim --action-names cloudfront:UpdateDistribution cloudfront:TagResource --resource-arns "$dist" --context-entries "$(tag app auth-gate)" "$(tag stage "$STAGE")"
sim --action-names s3:PutObject --resource-arns "arn:aws:s3:::$bucket/auth-gate-$STAGE/x"
# Expect implicitDeny: the same resources tagged for another project or another stage, and outside the prefix.
sim --action-names kms:PutKeyPolicy kms:TagResource --resource-arns "$key" --context-entries "$(tag app other-project)" "$(tag stage "$STAGE")"
sim --action-names kms:PutKeyPolicy kms:TagResource --resource-arns "$key" --context-entries "$(tag app auth-gate)" "$(tag stage prod)"
sim --action-names cloudfront:UpdateDistribution cloudfront:TagResource --resource-arns "$dist" --context-entries "$(tag app other-project)" "$(tag stage "$STAGE")"
sim --action-names cloudfront:UpdateDistribution cloudfront:TagResource --resource-arns "$dist" --context-entries "$(tag app auth-gate)" "$(tag stage prod)"
sim --action-names s3:PutObject --resource-arns "arn:aws:s3:::$bucket/other-project/x"

# The tags the allowed cases assume, and the table protection.
aws kms list-resource-tags --key-id "$key" --query Tags
aws cloudfront list-tags-for-resource --resource "$dist" --query Tags.Items
aws dynamodb describe-table --table-name "auth-gate-$STAGE" --query Table.DeletionProtectionEnabled
)
```

### First deploy of a stage

A deploy that creates the stacks runs under the admin profile: a new stage's first deploy, and
stg rebuilt after `99-purge.sh` and `scripts/console/purge.sh`. Under the deployer it will fail.
KMS authorises the `Tags` of `CreateKey` as `kms:TagResource`, which must come from an IAM
policy not restricted to particular keys, and its key-policy lockout check needs `PutKeyPolicy`
in the same way (commit `d06865b` hit that). The deployer holds both only on keys already
tagged `app = auth-gate`. The Console's first pass creates its tagged distribution the same
way, so it runs as admin too:

```bash
AWS_PROFILE=default scripts/setup-and-deploy/03-deploy.sh
AWS_PROFILE=default scripts/console/deploy.sh
```

The Portal's Lambda reads the operator key at cold start and refuses to start without it: without the
key the Portal answers 5xx. The Console also reads it and the Portal's outputs. So the order on a new
stage is one: first `AWS_PROFILE=default scripts/portal/operator-key.sh` (under the admin profile; it
creates `/credo/auth-gate-portal/<stage>/operator-key` if absent, never overwrites it, and prints
`created` or `exists`), then the Portal (both passes, [Rollout of P2](../runbooks/rollout-p2.md)),
then the Console as above.

Every later deploy, including the Console's second pass, runs as the deployer.

## Continuous deploy

Every push to `main` runs the `deploy` job in `.github/workflows/ci.yml` after `check` passes,
for stg only. It assumes the role `ci-auth-gate-deploy` through GitHub OIDC (no stored key),
runs `scripts/ci/preflight.sh`, then `02-build.sh`, `03-deploy.sh`, `04-smoke.sh`,
`scripts/portal/deploy.sh`, `scripts/portal/smoke.sh`, `scripts/console/deploy.sh` and
`scripts/console/smoke.sh`. The Portal goes before the Console because the Console reads its URL and
client id. The preflight stops the job unless all three stacks exist in
`CREATE_COMPLETE`, `UPDATE_COMPLETE` or `UPDATE_ROLLBACK_COMPLETE`, the Console's and the
Portal's `AuthGateClientId` output is set, and the SSM parameter
`/credo/auth-gate-portal/<stage>/operator-key` exists (only its existence is checked; CI never
creates or reads it): CI never creates a stack, so the Portal's first deploy
is by hand ([Rollout of P2](../runbooks/rollout-p2.md#rollout-of-p2-the-portal)). The Portal deploy reads the repository
variables `PORTAL_EMAIL_FROM` and `PORTAL_TURNSTILE_SITE_KEY` (Settings, Secrets and variables,
Actions, Variables). Deploys queue (group
`deploy-stg`, never cancelled), so a second merge waits for a running deploy. GitHub keeps one pending run, so a third merge
replaces the queued second and the newest merge wins. If a smoke fails
after a successful deploy, the new code is live: fix forward or revert the PR, whose merge
deploys too.

### Set up

Once, under an admin profile, before the first merge that carries the `deploy` job:

```bash
ADMIN_PROFILE=default scripts/ci/00-ci-role.sh
ADMIN_PROFILE=default scripts/ci/00-sam-lifecycle.sh
```

`00-ci-role.sh` creates the GitHub OIDC provider if the account has none and the role, trusted
only for `repo:huy090202@100850219/auth-gate@1423990644:ref:refs/heads/main` (`infra/ci-trust.json`), with the managed
policies `auth-gate-deployer-policy` and `auth-gate-deployer-edge-policy`. With `STAGE=prod` it
creates `ci-auth-gate-deploy-prod` instead, trusted only for the same repository's
`:environment:prod` (`infra/ci-trust-prod.json`), with the three `-prod` policies; it detaches any
other policy from that role. `00-sam-lifecycle.sh` adds two lifecycle rules,
`auth-gate-artifacts-*`, to the shared SAM bucket and keeps every rule already there. Both are
rerunnable. The proofs, read-only, under the admin profile in a subshell:

```bash
(
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
acct="$(aws sts get-caller-identity --query Account --output text)"
role=ci-auth-gate-deploy
aws iam get-role --role-name "$role" --query Role.AssumeRolePolicyDocument
aws iam list-attached-role-policies --role-name "$role" --query 'AttachedPolicies[].PolicyName'
bucket="$(aws cloudformation describe-stacks --stack-name aws-sam-cli-managed-default \
  --query 'Stacks[0].Outputs[?OutputKey==`SourceBucket`].OutputValue | [0]' --output text)"
aws s3api get-bucket-lifecycle-configuration --bucket "$bucket" --query 'Rules[].ID'
)
```

Expect the trust policy with `aud` `sts.amazonaws.com` and the `sub` above, the policies
`auth-gate-deployer-policy` and `auth-gate-deployer-edge-policy` (for the prod role, with
`role=ci-auth-gate-deploy-prod`: `:environment:prod` and the three `-prod` policies), and the six `auth-gate-artifacts-*-stg` rule IDs next to every rule that
was there before. A green first run of the `deploy` job proves the rest.

A shell that exports `AWS_ACCESS_KEY_ID` makes the scripts use those credentials instead of the
`auth-gate-deployer` profile (`lib.sh` sets the profile only when no key is in the environment).
That is how CI hands over the role's credentials; on a workstation, unset it first.

### If a deploy gets stuck

A failed update rolls back by itself. If the rollback fails too, the stack is
`UPDATE_ROLLBACK_FAILED` and the preflight refuses it. Recover by hand under the admin profile:

```bash
aws cloudformation continue-update-rollback --stack-name auth-gate-stg \
  --resources-to-skip <LogicalId>
```

Pick the `<LogicalId>` from the stack's failed events, and repeat for `auth-gate-console-stg` if
that one is stuck. Then rerun the newest failed run (rerunning an older run after newer merges
deploys older code), or push a new commit.

If a stg stack rolled back, CloudFormation also removed the `stage` tag that
[rollout step 1a](../runbooks/rollout-prod.md#1-before-the-merge-admin) added by hand to the stg key
and distributions, and CI then fails on AccessDenied. The preflight reports "run rollout step 1a";
rerun 1a, then rerun the CI run.

A deploy can also fail when stg has been idle for more than 30 days: the lifecycle rule has then
expired the previous code zip that CloudFormation still references. Fix it the same way, by
running a fresh deploy.

### What stays manual

`00-deployer.sh`, `scripts/portal/operator-key.sh`, `00-cert.sh`, `scripts/domain/ses-identity.sh`, a stage's first deploy (and the Console's and the Portal's second pass), purges, everything on prod that the workflow does not do ([Prod](#prod)),
`register-client.sh` (the Console's and the Portal's, with `--replace` for a new rpId), `05-backfill-clients.sh`, `06-prune-clients.sh`, `07-prune-factors.sh` and `08-reset-data.sh`.

### Reset stg's user data

`08-reset-data.sh` empties stg of user data while keeping it deployed and working. It refuses
`STAGE=prod` before any AWS call. It keeps the
three app clients (the Console's, the Portal's and auth-app's, each read from its stack) with their
keys, rate state and list items, plus the Console admins' accounts and their PINs and passkeys.
The factors of Portal and auth-app users go with those users.
It deletes every other client, every Portal and auth-app user, the Console's sessions, used tokens,
rate buckets and audit trail, and the Portal's avatar objects under `avatars/` and `pending/`.
Anything of an unknown shape is kept and listed by table and key (the first 20). The full rules are in
[the design](../superpowers/specs/2026-11-23-stg-reset-design.md#3-what-goes-and-what-stays).
It stops before deleting anything if a keep-set client is missing, soft-deleted or disabled.

Run the dry run first. It prints what would go and deletes nothing, in DynamoDB or S3:

```bash
(
ADMIN_PROFILE=default scripts/setup-and-deploy/08-reset-data.sh
)
```

Then apply. It prints the same report, then asks you to type `reset stg`; any other answer deletes
nothing:

```bash
(
ADMIN_PROFILE=default scripts/setup-and-deploy/08-reset-data.sh --apply
)
```

`--apply` scans again after the dry run, so anything written in between also goes. The tables are
cleared Portal, auth-app, Console, then AuthGate; if one fails, the tool prints the tables
finished so far, and you rerun it to finish (it is safe to run again).

Afterwards:

1. Run the four smokes. The AuthGate smoke is `04-smoke.sh` in
   [the rollout runbook, step 4](../runbooks/rollout-custom-domain.md); the Console's
   `scripts/console/smoke.sh` is in
   [step 5](../runbooks/rollout-custom-domain.md); the Portal's `scripts/portal/smoke.sh` is in
   [step 6](../runbooks/rollout-custom-domain.md). auth-app's smoke is run with
   `scripts/setup-and-deploy/04-smoke.sh` from the auth-app worktree, step 7 of the "Deploy"
   section of auth-app's README.
2. Sign in to the Console again. The apply deleted the admins' sessions (their accounts and
   factors stay), so every operator must sign in once more.
3. Sign up again on the Portal and in the auth-app demo: their users are gone.

### Before the operator's side merges

Two things, once, under the admin profile, before the merge that carries the operator's side (the
CI deploy fails without them):

```bash
AWS_PROFILE=default scripts/portal/operator-key.sh               # prints created or exists
ADMIN_PROFILE=default scripts/setup-and-deploy/00-deployer.sh    # the boundary gains the Console's avatars
```

Wait a minute after the second. Further reading: [the memo](../memo/operator-side.md).

### When a PR changes rights

A template that needs a new right: run `00-deployer.sh` from the branch before merging, or the CI
deploy fails. A policy that narrows rights: merge first, then apply, as in the infra-hardening
rollout.

## Prod

Prod is a second stage in the same AWS account, with real data. It exists so that no reset, prune or
load-test script can reach it, it has backups and alarms, and its code comes only from a commit whose
stg deploy passed, deployed when the owner says so. The design is in
[the spec](../superpowers/specs/2026-12-07-prod-stage-design.md); the one-time rollout, command by
command, is [the prod runbook](../runbooks/rollout-prod.md).

**Stages and names.** `STAGE` is `stg` (the default of every script) or `prod`. The host rule is one
function, `app_host` in `scripts/domain/lib.sh`: `<prefix>-<stage>.<domain>` for any stage other than
`prod`, `<prefix>.<domain>` for `prod`, and the bare domain for the apex.

| App | Prod | Stg | Prod stack |
| --- | --- | --- | --- |
| AuthGate API | `api.authgatehq.com` | `api-stg.authgatehq.com` | `auth-gate-prod` |
| Console | `admin.authgatehq.com` | `admin-stg.authgatehq.com` | `auth-gate-console-prod` |
| Portal | `portal.authgatehq.com` | `portal-stg.authgatehq.com` | `auth-gate-portal-prod` |
| Alarms | | | `auth-gate-ops-prod` |

Each stage has its own stacks, tables, KMS key and SSM parameters. A prod stack reads only
`/credo/auth-gate/prod/*`, `/credo/auth-gate-console/prod/*` and `/credo/auth-gate-portal/prod/*`.
One ACM certificate serves both stages, because every name is one level deep.

**Who may change what.** Each rendered policy names only its own stage's stacks, functions, tables,
KMS alias, SSM paths, buckets, log groups and SAM prefix, and the KMS and CloudFront rights require
`stage = <stage>` next to `app = auth-gate`.

| Identity | Policies | Boundary it may create roles under | Trust |
| --- | --- | --- | --- |
| User `auth-gate-deployer` | `auth-gate-deployer-policy`, `auth-gate-deployer-edge-policy` | `auth-gate-boundary` | local profile, stg |
| Role `ci-auth-gate-deploy` | the same two | `auth-gate-boundary` | pushes to `main` |
| Role `ci-auth-gate-deploy-prod` | `auth-gate-deployer-policy-prod`, `auth-gate-deployer-edge-policy-prod`, `auth-gate-ops-policy-prod` | `auth-gate-boundary-prod` | `workflow_dispatch` runs in the Environment `prod` |

There is no local prod deployer user, so no long-lived prod key exists. Restores, first deploys and
fixes on prod run under the admin profile.

**Known gap.** CloudFront has no tag or name condition for response-headers policies, cache policies
and origin access controls (OAC), and their IDs are unknown before they exist. So the rights to
update and delete them stay account-wide (`*`) in every deployer policy, stg's and prod's. The
holders of stg's pair, the stg CI role (which runs only from `main`) and the local user
`auth-gate-deployer` (a long-lived key), could therefore alter prod's headers, cache policy or OAC.
A changed OAC (for example, signing set to never) breaks the S3 origins of prod's Console and Portal
(S3 403), and a changed headers policy can strip CSP or HSTS. Neither reaches data or keys, and the
next prod deploy restores both. It is accepted, and the local key is the one to guard.

**`deploy-prod.yml`.** `workflow_dispatch` with one input, `sha` (empty means the head of `main`),
started by hand from the Actions tab or with
`gh workflow run deploy-prod.yml --ref main -f sha=<sha>`. It runs in the Environment `prod`, whose
deployment branches are limited to `main`. That limit is the real control against dispatching a
modified workflow from another branch, because the prod role trusts any job that runs in that
Environment, whatever the event.
The Environment holds the variables `PORTAL_EMAIL_FROM` and `PORTAL_TURNSTILE_SITE_KEY`; if one is
missing, GitHub falls back to the repository variable of the same name, which holds stg's value.
Concurrency group `deploy-prod`, never cancelled.
The prod role's session is 1 hour, the same as the job timeout (60 minutes).

1. **The gate**, `scripts/ci/prod-gate.sh`: refuses unless the commit is an ancestor of
   `origin/main` and its `ci.yml` push run, including the `deploy` job, concluded `success`.
2. It checks out that commit and assumes `ci-auth-gate-deploy-prod` through OIDC.
3. `scripts/ci/preflight.sh` with `STAGE=prod`: all four stacks, including `auth-gate-ops-prod`,
   must be in a deployable state.
4. `scripts/backup/backup.sh prod`, below. If it fails, the deploy stops.
5. `02-build.sh`, `03-deploy.sh`, `04-smoke.sh`; the Portal's `deploy.sh` and `smoke.sh`; the
   Console's `deploy.sh` and `smoke.sh`; last, `scripts/ops/deploy.sh`.

Prod deploys reserve concurrency: verify 100, admin 10, jwks 10, the Portal 10 and the Console 10
(stg reserves none; `CONSOLE_RESERVED_CONCURRENCY` still overrides the Console's).

**Smoke on prod** creates and deletes no client or user in the live tables; it writes only challenge
items (with a ttl) and the counters of its own fixed subject. `05-smoke-prod-setup.sh` (admin, once)
registers the client `smoke-prod` with the subject `smoke-prod-subject` and a PIN, and stores its key
and PIN in SSM (`/credo/auth-gate/prod/smoke-key` and `smoke-pin`). `04-smoke.sh` with `STAGE=prod`
then runs one PIN round trip and checks the token against the JWKS. The Portal's and the Console's
smokes only read.

**The auth-app demo is stg only.** Every stg deploy of auth-app's demo must set
`AUTHGATE_BASE_URL=https://api-stg.<domain>`. auth-app's default is `https://api.$DOMAIN`, which is now
prod; changing that default is a follow-up in the auth-app repository.

**Scripts that refuse prod.** `06-prune-clients.sh`, `07-prune-factors.sh`, `08-reset-data.sh`,
`scripts/perf/loadtest.sh` and `scripts/perf/raise-app-limits.sh` exit with an error before any AWS
call when `STAGE=prod`. `99-purge.sh`, `scripts/console/purge.sh` and `scripts/portal/purge.sh` run on
prod only with `--prod` and the typed words `purge prod`.

**Backups.** All three prod tables have deletion protection and point-in-time recovery for 35 days.
Before each prod deploy, `scripts/backup/backup.sh prod` makes an on-demand backup of each table,
named `<table>-<UTC yyyymmddThhmmss>-<sha7>` (the first seven characters of the deployed commit),
and keeps the newest 10 per table, deleting only names of exactly that shape.

**Restore and copy-back** (admin, by hand, never in CI). Both need `STAGE=prod`, or the scripts
treat prod's tables as not live.

```bash
# Restore into a NEW table <table>-restore-<UTC stamp>; the live table is never touched.
ADMIN_PROFILE=default STAGE=prod scripts/backup/restore.sh --table auth-gate-prod --to-time 2026-12-07T01:00:00Z
ADMIN_PROFILE=default STAGE=prod scripts/backup/restore.sh --table auth-gate-prod --backup <backup-arn>
# Copy items from the restore into the live table. A dry run prints the count and writes nothing.
ADMIN_PROFILE=default STAGE=prod scripts/backup/copy-back.sh \
  --from auth-gate-prod-restore-<stamp> --to auth-gate-prod [--pk-prefix <prefix>]
# With --apply it asks you to type "copy <n> items to <table>" first.
ADMIN_PROFILE=default STAGE=prod scripts/backup/copy-back.sh \
  --from auth-gate-prod-restore-<stamp> --to auth-gate-prod --pk-prefix <prefix> --apply
```

`--to-time` must be UTC with a `Z`. The restore refuses a target name that exists or that names a
live table. The copy-back's source must be a restore of its target. A copy-back is used instead of
swapping tables, because the tables belong to CloudFormation stacks.

**Alarms.** The stack `auth-gate-ops-prod` (`infra/ops.yaml`, `scripts/ops/deploy.sh`) holds the SNS
topic `auth-gate-alarms-prod`, an email subscription to the address in SSM
`/credo/auth-gate/prod/alarm-email` (`support@authgatehq.com`, confirmed once by clicking the link),
two metric filters on verify's log and 10 alarms: throttles on each of the five functions, errors on
verify and admin, verify 5xx, KMS throttling and DynamoDB throttling. Each notifies on `ALARM` and
on `OK`. The stack is deployed by hand after the first prod smoke (the filters need the log group
that verify's first invocation creates) and before the first workflow run (the preflight needs it).

**Stuck stack.** A prod stack in `UPDATE_ROLLBACK_FAILED` is recovered under admin with
`aws cloudformation continue-update-rollback --stack-name <stack> --profile default`, adding
`--resources-to-skip <LogicalId>` when needed. The SAM artifact expiry covers stg's prefixes only, so
prod's artifacts stay for any rollback.

**Rollback.** Run `deploy-prod.yml` again with an earlier good `sha`. A rollback goes back only to commits that contain the prod stage: the gate refuses an earlier one with "predates the prod stage". If data was damaged, restore
from the backup made just before the bad deploy and copy back what is needed.

## Rate limit of the Portal and the Console

The Portal and the Console each reach AuthGate as one client, so the default per-client limit
(burst 100, 50 a second) would throttle all of an app's users together. Both clients get burst 1000
and 500 a second. The `register-client.sh` scripts set it for a new client with a PATCH right
after the create (the create call ignores the field). A stage whose clients were registered before
that change (stg) gets it once, from the admin profile. Prod never needs it, because its clients are
registered with the higher limit, and the script refuses `STAGE=prod`:

```bash
ADMIN_PROFILE=default STAGE=stg scripts/perf/raise-app-limits.sh
```

It reads the two client ids from the `AuthGateClientId` outputs of the Portal and Console stacks,
and PATCHes each client with the admin key from SSM (never in argv). Running it again changes nothing.

## WAF (off by default)

An AWS WAF web ACL can sit in front of all three distributions (the API, the Portal and the
Console). It ships off, because auth-gate has no users yet and a web ACL has a fixed monthly cost.
Off means no WAF stack, no web ACL and no cost. The design is in
[the WAF spec](../superpowers/specs/2026-11-28-waf-design.md) and
[the decision record](../memo/waf-off-by-default.md).

**The switch** is the SSM parameter `/credo/auth-gate/<stage>/waf-acl-arn`. When it exists, its
value is the web ACL's ARN and the WAF is on. Every CI deploy reads it and passes `WebAclArn=<arn>`
or the sentinel `WebAclArn=none` to the three stacks (not an empty value: `sam` rejects it). An
error other than `ParameterNotFound` stops the deploy, so a failed read never detaches a WAF that is
on. The web ACL is `auth-gate-<stage>` in `us-east-1` (stack `auth-gate-waf-<stage>`). Four rules:
a blocklist of bad IP addresses, the common rule set (body size only counts, so a passkey
enrollment is not blocked), 300 requests per 5 minutes per IP on every host except `api.` (the Portal and Console are also
reachable through their CloudFront default hostnames, so the scope is "not the API host"), and
60000 per 5 minutes per IP on everything.

The 60000 limit is a ceiling of about 200 requests a second per IP. It is high on purpose:
auth-gate's own Lambda-to-AuthGate calls and a customer's backend share egress IPs, and a lower
limit would throttle them. Per-client limits live in AuthGate's token bucket. IPv6 is aggregated
per /128 address, which is a weak flood guard on the API distribution (it keeps IPv6). Aggregating
by the client-key header was rejected, because a flood could vary the header to bypass the limit.

**Cost while on:** about 9-10 USD a month (5 USD web ACL + 4 rules x 1 USD + 0.60 USD per million
requests). `enable.sh` prints this and asks you to type `enable <stage>`.

Turn it on, under the admin profile, then run the deploy from GitHub:

```bash
ADMIN_PROFILE=default STAGE=stg scripts/waf/enable.sh
```

Then GitHub, Actions, `ci`, Run workflow, branch `main`. That deploy attaches the web ACL. In an
optional round on stg, check the `rate-browser` CloudWatch metric or its sampled requests to confirm
the WAF sees the Host header on HTTP/2 and HTTP/3 requests. The
`deploy` job runs on `workflow_dispatch` on `main` only.

Turn it off in two phases, because AWS refuses to delete a web ACL that is still attached. The
script picks the phase from what it finds:

```bash
ADMIN_PROFILE=default STAGE=stg scripts/waf/disable.sh
```

This deletes the switch. Then run `ci` from the Actions tab on `main`: that deploy passes
`WebAclArn=none` and detaches the web ACL. Then run it again:

```bash
ADMIN_PROFILE=default STAGE=stg scripts/waf/disable.sh
```

This deletes the stack, and stops if a distribution still uses the web ACL. Only a run that changes
something asks you to type `disable <stage>`; when everything is already off it prints `already off`
and asks nothing.

**Cost alert.** Once, under the admin profile, create the 10 USD monthly budget `auth-gate-monthly`.
It emails at forecast above 80% and at actual above 100%. The address is read from the environment
and never printed. It prints `created` or `exists`:

```bash
read -r BUDGET_EMAIL && export BUDGET_EMAIL   # type the address at the prompt, not on the command line
ADMIN_PROFILE=default scripts/cost/budget.sh
unset BUDGET_EMAIL
```

Typing the address at the prompt keeps it out of your shell history.

The CI deployer needs the new rights to attach the web ACL (`infra/deployer-policy-edge.json`)
before the first `enable.sh`. It is harmless to run before the merge. Run, under the admin profile:

```bash
ADMIN_PROFILE=default scripts/setup-and-deploy/00-deployer.sh
```
