# Rollout of prod

Once, by the owner, by hand, on real AWS. The design is in
[the prod stage spec](../superpowers/specs/2026-12-07-prod-stage-design.md); the reference for
what prod is afterwards is the [Prod section of Deploy and CI](../reference/deploy.md#prod).
Seven steps, then seven checks. The checks are the done condition: prod is done when all seven pass,
each with its evidence.

Conventions:

- **admin** is the AWS profile `default` (`AWS_PROFILE=default`, or `ADMIN_PROFILE=default` for the
  scripts that read that one). **deployer** is the profile `auth-gate-deployer`, which holds stg's
  policies only. Every step below says which one it uses. No profile exists for prod: manual prod
  work runs under admin.
- Region is `ap-southeast-1`. Every command sets the stage and the profile itself, so a command
  stands alone. Placeholders are in angle brackets, such as `<client-id>`. A key, a PIN or a client
  id is never pasted into a command or a document.
- Step 1, and 2a and 2b of step 2, run before the merge, from the `feat-prod` worktree. The rest of
  step 2 and steps 3 to 7 run from the `main` worktree after the merge.
- A block in a subshell `( ... )` leaves nothing in your shell afterwards. If a line fails, fix it
  and resume from that line: do not rerun a block that registered a client.
- A DNS name must not be queried before its record exists: a resolver that answered "no such name"
  keeps that answer for up to 30 minutes. So each DNS step adds the record first, then checks it.
  To add a record in Cloudflare: the zone `authgatehq.com`, DNS, Records, Add record, the Type, Name
  and Target exactly as printed, Proxy status **DNS only** (grey cloud). Save.

Before you start, check that:

- `pnpm run check` passes on `feat/prod`;
- the ACM certificate for `authgatehq.com` and `*.authgatehq.com` is `ISSUED` (it serves both
  stages, because every host is one level deep);
- the SES identity `authgatehq.com` is verified, and `support@authgatehq.com` reaches your inbox
  (Cloudflare Email Routing: [custom domain and mail](../reference/custom-domain.md#mail-to-the-domain));
- the Lambda quota is 1000 concurrent executions (it is: see
  [Before prod](../reference/performance.md#before-prod)).

## 1. Before the merge (admin)

Merge nothing else to `main` between 1b and step 2: the narrowed stg policy needs the stg code that
comes with this branch to deploy with the new tags.

**1a. Tag stg's KMS key and its three distributions with `stage=stg`.** Do this before
`00-deployer.sh`. The script narrows stg's permissions boundary and deployer policies to the tag
`stage = stg`, so stg's verify and jwks Lambdas may call `kms:Sign` and `GetPublicKey` only on a key
that carries it, and stg's CI may change only distributions that carry it. Applied before the tag,
the narrowing would deny stg's own functions and CI. So `00-deployer.sh` now refuses to run while
the key behind `alias/auth-gate-stg` lacks the tag.

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
acct="$(aws sts get-caller-identity --query Account --output text)"

# The KMS key: TagResource takes a key id or ARN, not an alias.
key_id="$(aws kms describe-key --key-id alias/auth-gate-stg --query KeyMetadata.KeyId --output text)"
aws kms tag-resource --key-id "$key_id" --tags TagKey=stage,TagValue=stg
aws kms list-resource-tags --key-id "$key_id" --query Tags

# The three distributions: AuthGate, the Console and the Portal, each the stack's resource
# `Distribution`. They already carry app=auth-gate; tag-resource adds stage=stg next to it.
for stack in auth-gate-stg auth-gate-console-stg auth-gate-portal-stg; do
  dist_id="$(aws cloudformation describe-stack-resource --stack-name "$stack" \
    --logical-resource-id Distribution --query StackResourceDetail.PhysicalResourceId --output text)"
  aws cloudfront tag-resource --resource "arn:aws:cloudfront::$acct:distribution/$dist_id" \
    --tags 'Items=[{Key=stage,Value=stg}]'
  echo "$stack $dist_id"
  aws cloudfront list-tags-for-resource --resource "arn:aws:cloudfront::$acct:distribution/$dist_id" \
    --query Tags.Items
done
)
```

Expect `app` and `stage` tags on the key and on each of the three distributions. To find a
distribution another way, list them with their tags and pick the three tagged `app = auth-gate` whose
comment is `auth-gate stg` (AuthGate) or the Console's and Portal's:
`aws cloudfront list-distributions --profile default --query 'DistributionList.Items[].[Id,Comment]' --output text`
then `aws cloudfront list-tags-for-resource --profile default --resource <distribution-arn>`.

**1b. The per-stage policies and boundaries.** Wait a minute afterwards: IAM changes take a moment.

```bash
(
set -euo pipefail
cd /home/work/auth-gate/feat-prod
ADMIN_PROFILE=default scripts/setup-and-deploy/00-deployer.sh
sleep 60
)
```

Expect `boundary auth-gate-boundary ...` (updated) and `created boundary auth-gate-boundary-prod`,
then `updated policy` for stg's two policies, which stay attached to the user and to the stg CI
role, and `created policy` for `auth-gate-deployer-edge-policy-prod`,
`auth-gate-deployer-policy-prod` and `auth-gate-ops-policy-prod`, which are attached to nobody yet.
If it stops with "lacks the tag stage=stg", 1a did not finish.

**1c. The prod CI role.**

```bash
(
set -euo pipefail
cd /home/work/auth-gate/feat-prod
ADMIN_PROFILE=default STAGE=prod scripts/ci/00-ci-role.sh
)
```

Expect `role created: ci-auth-gate-deploy-prod` (or `role exists, trust policy replaced`) and
`attached policies:` with the three `-prod` policies. Its trust is the GitHub OIDC `sub`
`repo:huy090202@100850219/auth-gate@1423990644:environment:prod`: only a job that runs in the
Environment `prod` can assume it. The stg role `ci-auth-gate-deploy` needs no rerun.

**1d. The GitHub Environment `prod`.** In the repository on GitHub: Settings, Environments, New
environment, name `prod`.

1. Deployment branches and tags: select **Selected branches and tags**, add the rule `main`.
   This is the real control. The role's trust accepts any job in the Environment `prod`, and a
   workflow file can be changed on any branch, so a modified workflow dispatched from another branch
   would otherwise get the prod role. With the branch rule, GitHub refuses to start such a job.
2. Environment variables (not repository variables): add `PORTAL_EMAIL_FROM`
   (`no-reply@authgatehq.com`) and `PORTAL_TURNSTILE_SITE_KEY` (the Turnstile site key, public).
   Without them, `${{ vars.PORTAL_EMAIL_FROM }}` falls back to the repository-level variable of the
   same name, which holds stg's values, and the workflow would deploy prod's Portal with stg's
   Turnstile key without any error.

The web UI path, if the `gh` CLI is not installed: Settings, Environments, New environment `prod`;
Deployment branches and tags, Selected branches and tags, add `main`; then Environment variables, Add
variable, once for each of the two. The repository is public, so deployment-branch rules are
available on the free plan. The branch rule on `prod` (limited to `main`) is the control that stops
anyone dispatching a modified workflow from another branch, and it **must be set**: the gate and the
role's trust alone do not stop that.

The same with the `gh` CLI, from any directory (every command names the repository):

```bash
gh api -X PUT repos/huy090202/auth-gate/environments/prod \
  -F 'deployment_branch_policy[protected_branches]=false' \
  -F 'deployment_branch_policy[custom_branch_policies]=true'
gh api -X POST repos/huy090202/auth-gate/environments/prod/deployment-branch-policies \
  -f name=main -f type=branch
gh variable set PORTAL_EMAIL_FROM --repo huy090202/auth-gate --env prod --body no-reply@authgatehq.com
gh variable set PORTAL_TURNSTILE_SITE_KEY --repo huy090202/auth-gate --env prod --body '<turnstile-site-key>'
gh variable list --repo huy090202/auth-gate --env prod
gh api repos/huy090202/auth-gate/environments/prod/deployment-branch-policies --jq '.branch_policies[].name'
```

Expect the two variables listed, and `main` as the only branch policy.

**1e. Rerun the SAM lifecycle rules once (admin).** The expiry rules now cover stg's artifact
prefixes only (`auth-gate-stg/`, `auth-gate-console-stg/`, `auth-gate-portal-stg/`). The old rule
expired everything under `auth-gate-`, prod's artifacts included, and a prod rollback after 30 days
would then fail. Rerunning replaces the old rule IDs and keeps the other projects' rules.

```bash
cd /home/work/auth-gate/feat-prod && ADMIN_PROFILE=default scripts/ci/00-sam-lifecycle.sh
```

Expect `rules after:` to list six `auth-gate-artifacts-*-stg` IDs next to the rules that were there.

## 2. Move stg to its new names (admin, then deployer): stg and the demo are down

Prod takes `api.`, `admin.` and `portal.authgatehq.com`. Stg moves to `api-stg.`, `admin-stg.` and
`portal-stg.`. A name can sit on only one CloudFront distribution, so stg must release the bare
names before prod can take them.

**Stg and the auth-app demo are down from the merge deploy until 2e is done**, a short time. Stg
holds test data only. Moving stg changes its `rpId` and its token issuer to
`https://api-stg.authgatehq.com`, so the Console's and the Portal's stg clients are registered again
(old passkeys under them are gone) and passkeys enrolled on stg must be enrolled again.

**2a. Turnstile (Cloudflare dashboard).** Turnstile, the widget `auth-gate-portal-stg`, Settings,
Hostname management: add `portal-stg.authgatehq.com` and `portal.authgatehq.com`. Save. Keep the
existing hostnames for now.

**2b. The `-stg` DNS records, before the merge (admin).** The new stg names point at the stg
distributions that already exist, so the records can go in first. Added first, they resolve the
moment the merge deploy finishes, so its smokes find them.

```bash
(
set -euo pipefail
cd /home/work/auth-gate/feat-prod
ADMIN_PROFILE=default AWS_REGION=ap-southeast-1 scripts/domain/dns-records.sh stg
)
```

Expect rows `api-stg`, `admin-stg` and `portal-stg`, each a CNAME to a `*.cloudfront.net` name
(read from the stacks' `DistributionDomain` outputs). Add those three records in Cloudflare and leave
the existing `api`, `admin` and `portal` records alone for now (2g deletes them, after stg is back). Then check:

```bash
for h in api-stg admin-stg portal-stg; do
  for i in $(seq 10); do getent ahostsv4 "$h.authgatehq.com" >/dev/null && printf 'ok ' && break || sleep 2; done
done; echo
```

**2c. Merge.** CI deploys stg on the `-stg` hosts.

```bash
cd /home/work/auth-gate/feat-prod && tools/wt/merge.sh feat/prod
```

`merge.sh` rebases, runs the gate, merges into the `main` worktree and pushes `main` (if you merge
through a pull request instead, do that, then update the `main` worktree). Watch the `ci` run on
`main` in the Actions tab until its `deploy` job is green. The stg smokes need no credentials, so
they pass even though the clients are not yet replaced. Every later step runs from the `main`
worktree at the merge commit.

**2d. Register the Console's and the Portal's stg clients again, and redeploy them.** The Portal
first, because the Console reads the Portal's new client id from the Portal stack. Each
`register-client.sh` asks you to type `replace <stack>`; it refuses while the stack's `BaseUrl`
is not on the new host. Register is admin; the deploys are deployer, as in CI.

```bash
cd /home/work/auth-gate/main && pnpm install --frozen-lockfile && (
set -euo pipefail
export AWS_REGION=ap-southeast-1 STAGE=stg
TURNSTILE_SITE_KEY="$(AWS_PROFILE=default aws cloudformation describe-stacks --stack-name auth-gate-portal-stg \
  --query "Stacks[0].Parameters[?ParameterKey=='TurnstileSiteKey'].ParameterValue" --output text)"
[[ -n "$TURNSTILE_SITE_KEY" && "$TURNSTILE_SITE_KEY" != None ]] || { echo "no TurnstileSiteKey on the stack" >&2; exit 1; }
export TURNSTILE_SITE_KEY EMAIL_FROM=no-reply@authgatehq.com

AWS_PROFILE=default scripts/portal/register-client.sh stg --replace   # asks: Type 'replace auth-gate-portal-stg' ...
read -r -p 'AUTHGATE_CLIENT_ID printed above (Portal): ' AUTHGATE_CLIENT_ID
AUTHGATE_CLIENT_ID="$AUTHGATE_CLIENT_ID" AWS_PROFILE=auth-gate-deployer scripts/portal/deploy.sh

AWS_PROFILE=default scripts/console/register-client.sh stg --replace  # asks: Type 'replace auth-gate-console-stg' ...
read -r -p 'AUTHGATE_CLIENT_ID printed above (Console): ' AUTHGATE_CLIENT_ID
AUTHGATE_CLIENT_ID="$AUTHGATE_CLIENT_ID" AWS_PROFILE=auth-gate-deployer scripts/console/deploy.sh
)
```

Each register prints `disable the old client <old-id> in the Console once the new one works`: write
the two old ids down. CI passes no client id, and an empty id keeps the deployed one, so later CI
deploys keep the new clients. Then sign in to the stg Console at `https://admin-stg.authgatehq.com`
and enrol a PIN or a passkey at once (your old factors are gone), and disable the two old clients.

**2e. Redeploy the auth-app demo on stg's new AuthGate address.** auth-app's step-up checks
`iss = AUTHGATE_BASE_URL`, so until this runs the deployed demo refuses every token. Its own scripts
default to the `auth-app-deployer` profile, region and stage `stg`.

```bash
cd /home/work/auth-app/main && pnpm install --frozen-lockfile && (
set -euo pipefail
export AUTHGATE_BASE_URL=https://api-stg.authgatehq.com
scripts/setup-and-deploy/02-build.sh
scripts/setup-and-deploy/03-deploy.sh
scripts/setup-and-deploy/04-smoke.sh
)
```

Expect `smoke ok`. `AUTHGATE_CLIENT_ID` stays unset: the stack keeps its client id.

**Every stg deploy of the auth-app demo must set `AUTHGATE_BASE_URL=https://api-stg.authgatehq.com`,
not only this one.** auth-app's default is `https://api.$DOMAIN`, which is now prod: a stg demo
deployed without the variable would verify tokens against prod. Changing that default is a
follow-up in the auth-app repository.

**2f. Stg is back.** Confirm the 2c push run is green; re-run it in Actions if not. That proves CI is
green on the new names. If its `deploy` job failed, fix the cause
and **re-run that run** (Re-run all jobs): the prod gate trusts only the `ci.yml` push run of the
commit, so a `workflow_dispatch` run of `ci.yml` does not count for step 6. Wait until it is green.
This is check 2.

**2g. Release the bare names in Cloudflare.** Delete the three CNAME records `api`, `admin` and
`portal`. Keep the `-stg` records, `@`, the ACM validation record and the DKIM records. After 2f
nothing uses the bare names: stg's distributions dropped them at the merge deploy, and the demo
calls `api-stg`. The records still point at stg's distributions, though, and CloudFront refuses to
put an alias on a new distribution while a DNS record for that name points at another one
(`409 ... incorrectly configured DNS record that points to another CloudFront distribution`). The
prod stack of 3b would then roll back, and its deletion-protected table would leave it in
`ROLLBACK_FAILED` (see [If a step fails](#if-a-step-fails)). Each name is added again in step 3,
pointing at prod, once its distribution exists. Check that none of the three resolves any more:

```bash
for h in api admin portal; do
  getent ahostsv4 "$h.authgatehq.com" >/dev/null && echo "still resolves: $h" || echo "gone: $h"
done
```

Expect three `gone` lines. Until step 3 adds them back, do not open the three names in a browser:
a resolver may cache the empty answer for up to 30 minutes.

## 3. First prod deploy (admin)

All of step 3 runs under admin, from the `main` worktree, because the deployer cannot create stacks
(the KMS key and the distributions are created with tags). The order is not free; each line needs
the ones before it:

- the bare DNS records gone (2g) before any prod stack (CloudFront refuses their names otherwise);
- SSM first (the stacks read it);
- AuthGate before the DNS record `api` (the record needs the distribution);
- the `api` record before the smoke setup (which calls `https://api.authgatehq.com`);
- the prod smoke before the ops stack (verify's log group exists only after verify has run once);
- the Portal before the Console (the Console reads the Portal's URL and client id).

**3a. SSM parameters.** `01-ssm.sh` writes `admin-key` and `portal-key` (SecureString) and
`origin-verify`; one that exists is kept. `00-cert.sh` reuses the issued certificate and writes prod's
`domain` and `certificate-arn`. The alarm address and the operator key are separate.

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_REGION=ap-southeast-1 STAGE=prod
AWS_PROFILE=default scripts/setup-and-deploy/01-ssm.sh
ADMIN_PROFILE=default scripts/setup-and-deploy/00-cert.sh authgatehq.com
# put-parameter has no --overwrite, so a rerun must skip the parameter instead of aborting.
if AWS_PROFILE=default aws ssm get-parameter --name /credo/auth-gate/prod/alarm-email >/dev/null 2>&1; then
  echo "kept /credo/auth-gate/prod/alarm-email (already exists)"
else
  AWS_PROFILE=default aws ssm put-parameter --name /credo/auth-gate/prod/alarm-email \
    --type String --value support@authgatehq.com
fi
AWS_PROFILE=default scripts/portal/operator-key.sh
)
```

Expect `wrote /credo/auth-gate/prod/admin-key (SecureString)` and the other two,
`Reusing certificate arn:aws:acm:us-east-1:...`, `Wrote /credo/auth-gate/prod/domain and
/credo/auth-gate/prod/certificate-arn`, and `created` from `operator-key.sh`. The validation CNAME
`00-cert.sh` prints is the one already in Cloudflare. The block is safe to rerun: each script keeps
what exists, and the alarm address is written only when absent (it prints `kept ...` otherwise).

**3b. AuthGate on `api.`.**

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1 STAGE=prod
scripts/setup-and-deploy/02-build.sh
scripts/setup-and-deploy/03-deploy.sh
ADMIN_PROFILE=default scripts/domain/dns-records.sh prod
)
```

Expect `BaseUrl: https://api.authgatehq.com`. The table's `@` row (the auth-app apex) reads `pending`:
ignore it, the apex stays with the docs site. The deploy sets reserved concurrency 100 on verify and
10 each on admin and jwks. A CloudFront create takes several minutes. In Cloudflare, **add** the
CNAME `api` (DNS only) with the target of the `api` row; 2g deleted the old one. Then wait until
prod answers:

```bash
up=0
for i in $(seq 30); do
  code="$(curl -sS -o /dev/null -w '%{http_code}' https://api.authgatehq.com/.well-known/jwks.json || true)"
  if [ "$code" = 200 ]; then echo "jwks 200"; up=1; break; fi
  sleep 10
done
[ "$up" = 1 ] || echo "FAIL: https://api.authgatehq.com did not answer 200 in 5 minutes; check the DNS record and the CloudFront deploy before going on"
```

If it prints `FAIL`, stop: step 3c would call a host that does not answer.

**3c. The smoke client, then the first prod smoke.** `05-smoke-prod-setup.sh` runs once. It registers
the client `smoke-prod`, enrols a random PIN for `smoke-prod-subject`, and stores both secrets in
SSM (`/credo/auth-gate/prod/smoke-key` and `/credo/auth-gate/prod/smoke-pin`, SecureString). It
prints neither. Run it with admin, `STAGE=prod`. This first smoke also makes verify run once,
which creates the log group the ops stack needs.

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_REGION=ap-southeast-1 STAGE=prod
ADMIN_PROFILE=default scripts/setup-and-deploy/05-smoke-prod-setup.sh
AWS_PROFILE=default scripts/setup-and-deploy/04-smoke.sh
)
```

Expect `registered smoke-prod; wrote /credo/auth-gate/prod/smoke-key (SecureString)`,
`enrolled smoke-prod-subject; wrote /credo/auth-gate/prod/smoke-pin (SecureString)`, then
`ok challenge opened`, `ok pin verified` and `ok token verified`. A rerun of the setup says
`... already exist; nothing changed`. If it stops after the key is stored, its message says what to
delete before running it again.

**3d. The Portal on `portal.` (two passes).** Prod uses stg's Turnstile widget (2a added
`portal.authgatehq.com` to it), so the site key is read from stg's stack and the secret from stg's
SSM parameter `/credo/auth-gate-portal/stg/turnstile-secret`. The first deploy writes the secret to
`/credo/auth-gate-portal/prod/turnstile-secret`; it is never printed, and a parameter that exists is
kept. Only if stg's parameter is missing does the block ask you to type the secret.

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1 STAGE=prod
export EMAIL_FROM=no-reply@authgatehq.com
TURNSTILE_SITE_KEY="$(aws cloudformation describe-stacks --stack-name auth-gate-portal-stg \
  --query "Stacks[0].Parameters[?ParameterKey=='TurnstileSiteKey'].ParameterValue" --output text)"
[[ -n "$TURNSTILE_SITE_KEY" && "$TURNSTILE_SITE_KEY" != None ]] || { echo "no TurnstileSiteKey on stg's stack" >&2; exit 1; }
export TURNSTILE_SITE_KEY
TURNSTILE_SECRET="$(aws ssm get-parameter --name /credo/auth-gate-portal/stg/turnstile-secret \
  --with-decryption --query Parameter.Value --output text 2>/dev/null)" || TURNSTILE_SECRET=""
[[ -n "$TURNSTILE_SECRET" ]] || { read -rsp 'Turnstile secret: ' TURNSTILE_SECRET; echo; }
export TURNSTILE_SECRET
scripts/portal/deploy.sh                          # pass 1: /api is down (502) until the client id is set
scripts/portal/register-client.sh prod            # prints AUTHGATE_CLIENT_ID=<client-id>
read -r -p 'AUTHGATE_CLIENT_ID printed above: ' AUTHGATE_CLIENT_ID
export AUTHGATE_CLIENT_ID
scripts/portal/deploy.sh                          # pass 2: sets the client id
ADMIN_PROFILE=default scripts/domain/dns-records.sh prod
)
```

The deploy reserves 10 concurrent executions for the Portal. In Cloudflare, **add** the CNAME
`portal` (DNS only) with the target of the `portal` row, wait until it answers, then smoke it
(read-only):

```bash
for i in $(seq 30); do curl -sS -o /dev/null -w '%{http_code}' https://portal.authgatehq.com/ | grep -q '^200$' && { echo "portal 200"; break; } || sleep 10; done
cd /home/work/auth-gate/main && (
AWS_PROFILE=default STAGE=prod scripts/portal/smoke.sh
)
```

**3e. The Console on `admin.` (two passes).**

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1 STAGE=prod
scripts/console/deploy.sh                         # pass 1
scripts/console/register-client.sh prod           # prints AUTHGATE_CLIENT_ID=<client-id>
read -r -p 'AUTHGATE_CLIENT_ID printed above: ' AUTHGATE_CLIENT_ID
export AUTHGATE_CLIENT_ID
scripts/console/deploy.sh                         # pass 2
ADMIN_PROFILE=default scripts/domain/dns-records.sh prod
)
```

In Cloudflare, **add** the CNAME `admin` (DNS only) with the target of the `admin` row, wait until it
answers, then smoke it (read-only). The Bruno request `04-wrong-password` is skipped until 3f
creates an admin; that is expected.

```bash
for i in $(seq 30); do curl -sS -o /dev/null -w '%{http_code}' https://admin.authgatehq.com/ | grep -q '^200$' && { echo "admin 200"; break; } || sleep 10; done
cd /home/work/auth-gate/main && (
AWS_PROFILE=default STAGE=prod scripts/console/smoke.sh
)
```

Both register scripts set the client's rate limit to burst 1000, 500 a second themselves, so
`raise-app-limits.sh` is not used on prod (it refuses it).

**3f. Your Console admin.** It reads the password from the prompt, twice; the role is `master`.

```bash
cd /home/work/auth-gate/main && (
ADMIN_PROFILE=default STAGE=prod scripts/console/create-admin.sh --username <your-username>
)
```

Then open `https://admin.authgatehq.com`, sign in, and enrol a PIN or a passkey at once.

**3g. The ops stack (alarms).** Deploy it **after** the prod smoke of 3c has run: its metric filters
need the log group `/aws/lambda/auth-gate-prod-verify`, which Lambda creates on verify's first
invocation. Deploy it **before** the first `deploy-prod.yml` run too: the workflow's preflight
requires the stack `auth-gate-ops-prod`. The address is read from the SSM parameter set in 3a.

```bash
cd /home/work/auth-gate/main && (
AWS_PROFILE=default STAGE=prod scripts/ops/deploy.sh
)
```

Expect `Deployed auth-gate-ops-prod. If this is the first deploy, confirm the subscription email.`

## 4. Confirm the alarm email (you)

AWS sends a message "AWS Notification - Subscription Confirmation" to `support@authgatehq.com`. Open
it and click **Confirm subscription**. Then check, with admin:

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
acct="$(aws sts get-caller-identity --query Account --output text)"
aws sns list-subscriptions-by-topic --topic-arn "arn:aws:sns:$AWS_REGION:$acct:auth-gate-alarms-prod" \
  --query 'Subscriptions[].[Protocol,SubscriptionArn]' --output text
)
```

Expect `email` and a full subscription ARN, not `PendingConfirmation`. Until you click, no alarm mail
reaches you. The confirmation link expires after 3 days; redeploying the stack does not resend it.
Once you confirm, expect about ten `OK: "auth-gate-prod-..."` mails within minutes: every alarm starts
in `INSUFFICIENT_DATA` and notifies on its first move to `OK`. That happens once; later mails come
only when an alarm fires and when it clears.

## 5. The restore rehearsal (admin): check 5

Restore prod's AuthGate table into a new table, compare its item count with the live table's, then
delete the copy. `restore.sh` never touches the live table: it restores into
`auth-gate-prod-restore-<UTC stamp>`, refuses an existing or live target, waits for it and prints the
item count. `STAGE=prod` is required, or the script treats `auth-gate-prod` as a table of stg and
refuses it. `--to-time` must be UTC with a `Z`.

Make nothing write to prod while you do this: no smoke, no sign-in. Point-in-time restore lags by
about 5 minutes, so wait 10 minutes after the last write (step 3 wrote the last items), then use the
latest restorable time:

```bash
cd /home/work/auth-gate/main && (
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1 STAGE=prod
latest="$(aws dynamodb describe-continuous-backups --table-name auth-gate-prod \
  --query ContinuousBackupsDescription.PointInTimeRecoveryDescription.LatestRestorableDateTime --output text)"
# AWS CLI v2 prints an ISO 8601 time; a numeric value (CLI v1) is an epoch.
case "$latest" in
  *[!0-9.]* | "") to_time="$(date -u -d "$latest" +%Y-%m-%dT%H:%M:%SZ)" ;;
  *) to_time="$(date -u -d "@${latest%.*}" +%Y-%m-%dT%H:%M:%SZ)" ;;
esac
echo "restoring as of $to_time"
ADMIN_PROFILE=default scripts/backup/restore.sh --table auth-gate-prod --to-time "$to_time"
live="$(aws dynamodb scan --table-name auth-gate-prod --select COUNT --query Count --output text)"
echo "live items $live"
)
```

The script polls the new table every 20 seconds for up to an hour. If it gives up it prints the
table name and the command to resume (`aws dynamodb wait table-exists --table-name <table>`; the
restore itself goes on). Count the items afterwards with
`aws dynamodb scan --table-name <table> --select COUNT --query Count --output text`.

Expect `restoring into auth-gate-prod-restore-<stamp>`, `table auth-gate-prod-restore-<stamp>`,
`items <n>`, and `live items <n>` with the same number. Keep that output as the evidence. If the
numbers differ by a few items, they can only be expired challenge items that DynamoDB's TTL removed
from the live table after the restore point; any other difference is a failed rehearsal. Then delete
the copy (the stamp is the one printed). The restored table has no deletion protection; if
`delete-table` refuses, the block turns it off, waits for the table to be ACTIVE and deletes again.

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
restored=auth-gate-prod-restore-<stamp>
aws dynamodb delete-table --table-name "$restored" --query TableDescription.TableStatus --output text || {
  aws dynamodb update-table --table-name "$restored" --no-deletion-protection-enabled >/dev/null
  aws dynamodb wait table-exists --table-name "$restored"
  for _ in $(seq 30); do
    [ "$(aws dynamodb describe-table --table-name "$restored" --query Table.DeletionProtectionEnabled --output text)" = False ] && break
    sleep 5
  done
  aws dynamodb delete-table --table-name "$restored" --query TableDescription.TableStatus --output text
}
)
```

A copy-back into the live table is for a real recovery, not for the rehearsal. It takes
`--from <live>-restore-<stamp> --to <live>`, and the source must be a restore of the target. Without
`--apply` it is a dry run that prints `would copy <n> items` and writes nothing; with `--apply` it asks
you to type `copy <n> items to <live>` first. `--pk-prefix <prefix>` limits it to items whose `pk`
starts with the prefix, for example one client's. Dry run first, always:

```bash
cd /home/work/auth-gate/main && (
ADMIN_PROFILE=default STAGE=prod scripts/backup/copy-back.sh \
  --from auth-gate-prod-restore-<stamp> --to auth-gate-prod --pk-prefix '<pk-prefix>'
)
```

## 6. Run `deploy-prod.yml` once (you): check 4

This proves the workflow end to end: gate, backup, the prod role, preflight (all four stacks, so the
ops stack from 3g must exist), the three deploys, the smokes and the ops stack.

First prove the gate refuses. Pick a commit that is not on `main` and that is pushed to GitHub (a
commit of a branch that was never merged), then dispatch with it. From the Actions tab: `deploy-prod`, Run workflow, branch
`main`, `sha` = that commit. Or:

```bash
gh workflow run deploy-prod.yml --repo huy090202/auth-gate --ref main -f sha=<sha-not-on-main>
```

Expect the `gate` job to fail with `<sha> is not on origin/main`, and no `deploy` job. A commit that
exists only on your machine fails earlier, with `cannot resolve a commit from: <sha>`. A commit on
`main` whose stg run was red or still running is refused too, with `the ci.yml run for <sha> did not
conclude success` (or `no ci.yml push run for <sha>`): the gate reads only the `ci.yml` **push** run
on `main`, so if the push run of 2c failed, re-run that run; a `workflow_dispatch` run does not count. Then run it on a good commit,
a `main` commit whose `ci` run, including its `deploy` job, is green (empty `sha` means the head of
`main`):

```bash
gh workflow run deploy-prod.yml --repo huy090202/auth-gate --ref main -f sha=<good-main-sha>
gh run list --repo huy090202/auth-gate --workflow deploy-prod.yml --limit 3
```

Expect every job green. Then check the backups the run made, with admin: one per table, each named
`<table>-<UTC yyyymmddThhmmss>-<sha7>`, with the first seven characters of the commit you deployed:

```bash
(
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
for t in auth-gate-prod auth-gate-console-prod auth-gate-portal-prod; do
  aws dynamodb list-backups --table-name "$t" --backup-type USER --query 'BackupSummaries[].BackupName' --output text
done
)
```

To roll back, run the workflow again with an earlier good `sha`. If data was damaged, restore from the
backup made just before the bad deploy ([step 5](#5-the-restore-rehearsal-admin-check-5)).

## 7. Infinity's organisation in the prod Portal (you)

In a browser, `https://portal.authgatehq.com`: sign up, verify your email, enrol your factor and
save the recovery codes. While SES is in its sandbox a stranger's address cannot receive the
verification mail; yours can if it is verified in SES. Create the organisation for Infinity, then
register **one** client in it for all of Infinity's hubs: its `rpId` is Infinity's parent domain and
its `origins` list each hub's subdomain. Invite the successor by email so the organisation does not
depend on one person. The integrator's sites outside the `rpId` go in "Related origins" (`relatedOrigins`); the client page then shows the file to host at `https://<rpId>/.well-known/webauthn`. The integration guide is
[One client for many apps](../reference/api.md#one-client-for-many-apps).

## The seven checks (done condition)

Run these after step 7. Keep each output as evidence.

**Check 1. IAM simulator proofs (admin).** The simulator reads no tags: it evaluates the policy against
the tag value you give as context, so each resource is tried with the tags it really carries, `app =
auth-gate` and `stage = <its own stage>`. Stg's identities are the user `auth-gate-deployer` and the
role `ci-auth-gate-deploy`, which hold the unsuffixed policies. The prod role `ci-auth-gate-deploy-prod`
holds the three `-prod` policies. Expect: each identity `allowed` on its own stage, `implicitDeny` on
the other. The script prints `PASS` or `FAIL` per row and exits non-zero on any `FAIL`.

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
acct="$(aws sts get-caller-identity --query Account --output text)"
region="$AWS_REGION"
stg_user="arn:aws:iam::$acct:user/auth-gate-deployer"
stg_ci="arn:aws:iam::$acct:role/ci-auth-gate-deploy"
prod_ci="arn:aws:iam::$acct:role/ci-auth-gate-deploy-prod"
res() { aws cloudformation describe-stack-resource --stack-name "$1" --logical-resource-id "$2" \
  --query StackResourceDetail.PhysicalResourceId --output text; }
tag() { printf 'ContextKeyName=aws:ResourceTag/%s,ContextKeyValues=%s,ContextKeyType=string' "$1" "$2"; }
fails=0
# check PRINCIPAL ACTION RESOURCE EXPECTED [TAGS_OF_STAGE]: one simulator call, one verdict.
check() {
  local who="$1" action="$2" arn="$3" want="$4" tagstage="${5:-}" ctx=() got
  [ -z "$tagstage" ] || ctx=(--context-entries "$(tag app auth-gate)" "$(tag stage "$tagstage")")
  got="$(aws iam simulate-principal-policy --policy-source-arn "$who" --action-names "$action" \
    --resource-arns "$arn" ${ctx[@]+"${ctx[@]}"} --query 'EvaluationResults[0].EvalDecision' --output text)"
  if [ "$got" = "$want" ]; then echo "PASS $want ${who##*/} $action ${arn##*:}"
  else echo "FAIL want $want got $got ${who##*/} $action $arn"; fails=1; fi
}
for s in stg prod; do
  key="$(aws kms describe-key --key-id "alias/auth-gate-$s" --query KeyMetadata.Arn --output text)"
  dist="arn:aws:cloudfront::$acct:distribution/$(res "auth-gate-$s" Distribution)"
  stack="arn:aws:cloudformation:$region:$acct:stack/auth-gate-$s/x"
  table="arn:aws:dynamodb:$region:$acct:table/auth-gate-$s"
  fn="arn:aws:lambda:$region:$acct:function:auth-gate-$s-verify"
  for who in "$stg_user" "$stg_ci" "$prod_ci"; do
    case "$who:$s" in
      "$stg_user:stg" | "$stg_ci:stg" | "$prod_ci:prod") want=allowed ;;
      *) want=implicitDeny ;;
    esac
    check "$who" cloudformation:UpdateStack "$stack" "$want"
    check "$who" dynamodb:UpdateTable "$table" "$want"
    check "$who" lambda:UpdateFunctionCode "$fn" "$want"
    check "$who" kms:PutKeyPolicy "$key" "$want" "$s"
    check "$who" cloudfront:UpdateDistribution "$dist" "$want" "$s"
  done
done
# The ops policy is the prod role's alone: backups of prod's table.
check "$prod_ci" dynamodb:CreateBackup "arn:aws:dynamodb:$region:$acct:table/auth-gate-prod" allowed
check "$prod_ci" dynamodb:CreateBackup "arn:aws:dynamodb:$region:$acct:table/auth-gate-stg" implicitDeny
check "$stg_ci" dynamodb:CreateBackup "arn:aws:dynamodb:$region:$acct:table/auth-gate-prod" implicitDeny
# The tags the verdicts assume.
for s in stg prod; do
  key_id="$(aws kms describe-key --key-id "alias/auth-gate-$s" --query KeyMetadata.KeyId --output text)"
  aws kms list-resource-tags --key-id "$key_id" --query Tags --output json | jq -c "{key_$s: .}"
done
exit "$fails"
)
```

Expect 33 `PASS` lines and no `FAIL`, then the tags of the two keys: `app = auth-gate` and
`stage = stg` or `prod`. The proofs for the boundaries are the policies' own statements: stg's
`ChangeRolesOnlyUnderTheBoundary` names `auth-gate-boundary` and prod's names
`auth-gate-boundary-prod`. The roles CloudFormation made carry them. `list-roles` never returns
a role's boundary (it would print `None` for every role), so the block lists the names and asks
`get-role` for each:

```bash
(
export AWS_PROFILE=default
for s in stg prod; do
  for r in $(aws iam list-roles --query "Roles[?starts_with(RoleName, 'auth-gate-$s-') || starts_with(RoleName, 'auth-gate-console-$s-') || starts_with(RoleName, 'auth-gate-portal-$s-')].RoleName" --output text); do
    printf '%s\t%s\n' "$r" "$(aws iam get-role --role-name "$r" --query 'Role.PermissionsBoundary.PermissionsBoundaryArn' --output text)"
  done
done
)
```

Expect every stg role under `policy/auth-gate-boundary` and every prod role under
`policy/auth-gate-boundary-prod`.

**Check 2. Stg on its new names.** The `ci` run of 2f is green on the `-stg` hosts, and the demo
works against `api-stg.authgatehq.com` (its smoke printed `smoke ok`, and a sign-in with a
step-up works in a browser).

**Check 3. First prod deploy.** The prod smokes were green in 3c to 3e. Prod's JWKS serves prod's
key, and a token carries the issuer `https://api.authgatehq.com` (the smoke checks `iss`; it printed
`ok token verified`):

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
curl -sS https://api.authgatehq.com/.well-known/jwks.json | jq -r '.keys[].kid'
aws kms describe-key --key-id alias/auth-gate-prod --query KeyMetadata.KeyId --output text
)
```

Expect the same id twice.

**Check 4. `deploy-prod.yml`.** Step 6: it refused a `sha` that is not on `main`, it was green on a
good one, and its backups carry that `sha7`.

**Check 5. The restore rehearsal.** Step 5: the restored table's count equals the live table's.

**Check 6. The alarm test (admin).** Force one alarm to `ALARM`, wait for the mail, then force it back
to `OK`. Both mails reach `support@authgatehq.com`: the `ALARM` one first, the `OK` one after. (A real
`OK` follows by itself within a few minutes, because missing data does not breach; forcing it is
quicker.)

```bash
(
set -euo pipefail
export AWS_PROFILE=default AWS_REGION=ap-southeast-1
aws cloudwatch set-alarm-state --alarm-name auth-gate-prod-throttles-jwks \
  --state-value ALARM --state-reason "rollout alarm test"
echo "wait for the ALARM mail, then press Enter"; read -r _
aws cloudwatch set-alarm-state --alarm-name auth-gate-prod-throttles-jwks \
  --state-value OK --state-reason "rollout alarm test over"
aws cloudwatch describe-alarms --alarm-name-prefix auth-gate-prod- --query 'length(MetricAlarms)'
)
```

Expect `10` from the last line. The ten alarms are `auth-gate-prod-` followed by `throttles-verify`,
`throttles-admin`, `throttles-jwks`, `throttles-portal`, `throttles-console`, `errors-verify`,
`errors-admin`, `verify-5xx`, `kms-throttling` and `dynamodb-throttling`.

**Check 7. The refusals.** Each command must fail at once with the message shown, before any AWS call.
`06`, `07` and `08` and the two perf scripts refuse prod outright. Purge on prod needs `--prod` and the
typed words `purge prod`. The purge tests below close stdin, so the confirmation is empty and nothing
is deleted. **Never type `purge prod` here.**

```bash
cd /home/work/auth-gate/main && (
export STAGE=prod ADMIN_PROFILE=default
for s in setup-and-deploy/06-prune-clients.sh setup-and-deploy/07-prune-factors.sh \
         setup-and-deploy/08-reset-data.sh perf/raise-app-limits.sh perf/loadtest.sh; do
  scripts/$s && echo "FAIL: $s ran" || echo "refused: $s"
done
for p in setup-and-deploy/99-purge.sh console/purge.sh portal/purge.sh; do
  scripts/$p </dev/null && echo "FAIL: $p without --prod ran" || echo "refused without --prod: $p"
  scripts/$p --prod </dev/null && echo "FAIL: $p --prod ran" || echo "refused empty confirmation: $p"
done
)
```

Expect `error: <script> refuses stage prod` (loadtest: `loadtest refuses stage prod`) for the first
five, `error: STAGE=prod needs --prod` for each purge without the flag, and `error: confirmation did
not match; nothing deleted` for each purge with `--prod` and an empty answer. There are 11 `refused`
lines and no `FAIL`.

Prod is done when the seven checks have their evidence.

## If a step fails

- **Step 1a or 1b.** Nothing is merged. Fix and rerun; every command is repeatable.
- **Step 2 after the merge.** Fix forward. Stg holds test data only. A failed CI deploy is rerun from
  the Actions tab (rerun the newest run only).
  If any stg stack rolled back, CloudFormation removed the `stage` tag that 1a added by hand, and
  CI then loops on AccessDenied: rerun 1a, then rerun the CI run. The preflight says
  "run rollout step 1a" when the tag is missing.
- **Step 3.** A stack that fails its first create is left in `ROLLBACK_COMPLETE`; delete it
  (`aws cloudformation delete-stack --stack-name <stack> --profile default`) and run the step again.
  The tables have deletion protection, so a stack with a table needs `99-purge.sh --prod` (or the
  Console's or the Portal's `purge.sh --prod`) first; each asks you to type `purge prod`. Do not
  purge a prod stack that holds data you want.
  The purge scripts need `AWS_PROFILE=default` (admin), for example
  `AWS_PROFILE=default STAGE=prod scripts/setup-and-deploy/99-purge.sh --prod`. After a purge and
  recreate of AuthGate, the old smoke client is gone but its SSM parameters remain, and
  `05-smoke-prod-setup.sh` would answer "already exist". Delete them first, then rerun it:

  ```bash
  for p in smoke-key smoke-pin; do
    AWS_PROFILE=default aws ssm delete-parameter --region ap-southeast-1 --name "/credo/auth-gate/prod/$p"
  done
  AWS_PROFILE=default STAGE=prod ADMIN_PROFILE=default scripts/setup-and-deploy/05-smoke-prod-setup.sh
  ```
- **A first prod create in `ROLLBACK_FAILED`.** CloudFormation could not delete the new table,
  because it has deletion protection; everything else is gone. The usual cause is a bare DNS
  record still pointing at stg (the stack events show a CloudFront `409 ... points to another
  CloudFront distribution`): do 2g first. A table this new is empty, so the block below checks
  that, then deletes the table and the stack. It stops before deleting anything if the table holds
  an item. Then run the step again.

  ```bash
  (
  set -euo pipefail
  export AWS_PROFILE=default AWS_REGION=ap-southeast-1
  stack=auth-gate-prod table=auth-gate-prod   # or auth-gate-portal-prod / auth-gate-console-prod
  n="$(aws dynamodb scan --table-name "$table" --select COUNT --query Count --output text)"
  echo "items in $table: $n"
  [ "$n" = 0 ] || { echo "STOP: table is not empty" >&2; exit 1; }
  aws dynamodb update-table --table-name "$table" --no-deletion-protection-enabled >/dev/null
  aws dynamodb wait table-exists --table-name "$table"
  aws dynamodb delete-table --table-name "$table" >/dev/null
  aws dynamodb wait table-not-exists --table-name "$table"
  aws cloudformation delete-stack --stack-name "$stack"
  aws cloudformation wait stack-delete-complete --stack-name "$stack"
  echo "table and stack deleted"
  )
  ```
- **A prod stack stuck in `UPDATE_ROLLBACK_FAILED`.** Under admin:
  `aws cloudformation continue-update-rollback --stack-name <stack> --profile default`, adding
  `--resources-to-skip <LogicalId>` for a resource that cannot roll back. Then run
  `deploy-prod.yml` again.
- **`register-client.sh prod` failed after it stored the key.** Do not rerun it: it refuses (the key is
  stored). `--replace` is refused on prod: prod names never change. A lost key is rotated with
  `POST /api/clients/<id>/keys`. Read its message: it names the recovery.
