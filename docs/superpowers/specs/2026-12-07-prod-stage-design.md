# Prod stage: design

Date: 2026-12-07. Status: approved in chat, section by section, by the owner (Huy). Written
before the plan.

## 1. Purpose

Huy will integrate AuthGate into Infinity, a system that already has real users. Until now stg
was the only stage, and its data can be reset. Prod is a second stage that holds real data and is
protected accordingly. It meets five conditions:

- no reset, prune or load-test script can run against it;
- it has backups, and a restore has been rehearsed;
- an alarm reaches the owner when it throttles or fails;
- code reaches it only after it was deployed and smoke-tested on stg, and only when the owner
  starts the deploy;
- the stg deploy identities cannot change it.

### Decided in chat on 2026-12-07 (not re-askable)

| Topic | Decision |
| --- | --- |
| Account | Prod is a separate stage in the same AWS account. A new account would restart the Lambda quota, the SES sandbox and the CloudFront verification. |
| Apps on prod | AuthGate API, Console and Portal. Portal is where Infinity's organisation lives, so a successor can be invited without access to the Console. |
| Docs site | One site for both stages at `authgatehq.com`. Its demo calls stg. |
| Names | Prod takes `api.`, `admin.` and `portal.authgatehq.com`. Stg moves to `api-stg.`, `admin-stg.` and `portal-stg.authgatehq.com`. |
| CI | Every merge to `main` still deploys stg. Prod deploys only when the owner runs a workflow by hand and picks the commit. |
| What prod runs | Prod is rebuilt from a commit whose stg deploy and smoke passed. Any other commit is refused. |
| Backups | PITR for 35 days, plus an on-demand backup of every prod table before each prod deploy, 10 kept per table, plus a restore script and one rehearsal. |
| Alarms | Prod only. They notify through SNS email to `support@authgatehq.com`. |
| Telegram | Not now. Later it is one more subscriber on the same topic. |
| SSO | AuthGate stays a second factor. Infinity runs its own email sign-in and registers one client whose `rpId` is Infinity's parent domain and whose `origins` list its hubs, so one passkey serves every hub. |

## 2. Non-goals

These are out of scope:

- a separate AWS account;
- WAF, which stays off on prod as on stg;
- Telegram or chat alerts;
- alarms on stg;
- automatic rollback;
- cross-region backup;
- passkey sign-in without a username (discoverable credentials);
- AuthGate as an OIDC identity provider;
- a second docs site.

Two of these are later work, each with its own spec:

- **Passkey sign-in without a username.** It would make the passkey a first factor, which is a
  product decision.
- **AuthGate as an OIDC identity provider.** It is a new subsystem.

## 3. Stages and names

| App | Prod host | Stg host | Stack (prod) |
| --- | --- | --- | --- |
| AuthGate API | `api.authgatehq.com` | `api-stg.authgatehq.com` | `auth-gate-prod` |
| Console | `admin.authgatehq.com` | `admin-stg.authgatehq.com` | `auth-gate-console-prod` |
| Portal | `portal.authgatehq.com` | `portal-stg.authgatehq.com` | `auth-gate-portal-prod` |
| Alarms | n/a | n/a | `auth-gate-ops-prod` |

How hosts and certificates work across stages:

- **One rule builds every host name**, in one shared place that every script and template reads:
  the app prefix, then `-<stage>` for any stage other than `prod`, then the domain.
- **One certificate serves both stages.** The existing ACM certificate covers `authgatehq.com`
  and `*.authgatehq.com`, which includes every one-level name above. `api.stg.authgatehq.com` is
  two levels deep and would need a new certificate, which is why stg uses `api-stg.`. Prod's SSM
  `domain` and `certificate-arn` hold the same values as stg's.
- **Host changes on stg.** Moving stg to new hosts changes its `rpId` and its token issuer, which
  becomes `https://api-stg.authgatehq.com`. The Console and Portal clients on stg are registered
  again (`register-client --replace`), and passkeys enrolled on stg must be enrolled again. Stg
  holds test data only.
- **Cloudflare DNS.** It gets DNS-only records for the six hosts.
- **Turnstile.** It gains the `-stg` hostnames.
- **SES.** Prod and stg share the `authgatehq.com` identity, with mail sent from
  `no-reply@authgatehq.com`.

## 4. Isolation inside one account

### 4.1 Data and secrets

Each stage has its own stacks, tables, KMS signing key, SSM parameters and keys. A prod stack
reads only `/credo/auth-gate/prod/*`, `/credo/auth-gate-console/prod/*` and
`/credo/auth-gate-portal/prod/*`. No key, table or parameter is shared between stages.

### 4.2 Deploy rights per stage

Today `infra/deployer-policy.json` and `infra/deployer-policy-edge.json` grant every
`auth-gate-*` resource. That reaches prod as well as stg. They become templates with a `${STAGE}`
placeholder.

**Rendering.** `00-deployer.sh` renders the templates once per stage with
`scripts/setup-and-deploy/render-policy.sh STAGE FILE` and applies the results. stg keeps the
existing names `auth-gate-deployer-policy` and `auth-gate-deployer-edge-policy`, which stay
attached to the deployer user: renaming them would detach the live policies during the rollout.
Prod's are `auth-gate-deployer-policy-prod` and `auth-gate-deployer-edge-policy-prod`, attached to
no user (the prod CI role uses them). A third prod-only policy, `auth-gate-ops-policy-prod`
(`infra/ops-policy.json`), holds the backup, alarm, SNS and metric-filter rights, so that every
rendered policy stays under 6144 characters. Each rendered
policy names only its own stage's resources:

- stacks;
- functions;
- tables and their backups;
- the KMS alias;
- SSM paths;
- the Console's and Portal's buckets;
- log groups;
- the SAM bucket prefix.

The patterns are exact names or names with the stage inside them, for example
`auth-gate-${STAGE}`, `auth-gate-${STAGE}-*`, `auth-gate-console-${STAGE}` and
`auth-gate-portal-${STAGE}*`. No pattern can match another stage's name.

**Tags.** KMS keys and CloudFront distributions carry the tag `stage = <stage>` next to the
existing `app = auth-gate`. The KMS and CloudFront rights require both tags, so they reach only
that stage's key and distribution. A right that IAM cannot scope by name or tag, such as account-wide CloudFront policies,
stays account-wide, as it is today. The policy lists each one with its reason.

**Known gap.** The account-wide CloudFront Update and Delete rights on response-headers policies,
cache policies and origin access controls stay on `*`: their IDs are unknown before creation and
they cannot be tagged. So stg's CI, which runs only from `main`, could alter prod's headers or
cache policy. The local IAM user `auth-gate-deployer` has a long-lived key and holds the same stg
pair, so it is a second holder of the gap. The impact: a changed OAC (for example, signing set to
never) breaks prod's Console and Portal site origins (S3 403), and a changed headers policy can
strip CSP or HSTS. Neither reaches data or keys, and the next prod deploy restores both.

**Identities:**

| Identity | Policies | Trust |
| --- | --- | --- |
| IAM user `auth-gate-deployer` | the stg pair | local profile for manual stg work |
| Role `ci-auth-gate-deploy` | the stg pair | pushes to `main` (unchanged) |
| Role `ci-auth-gate-deploy-prod` | the prod pair and `auth-gate-ops-policy-prod` (backups, alarms, SNS, metric filters) | only `workflow_dispatch` runs in the GitHub Environment `prod`. Its OIDC `sub` has the same ID-carrying form as the stg role's, ending in `:environment:prod` instead of `:ref:refs/heads/main` |

**Boundary.** The permissions boundary is per stage. `infra/role-boundary.json` is a template with
`${STAGE}`, rendered by `render-policy.sh`: stg keeps the name `auth-gate-boundary`, prod is
`auth-gate-boundary-prod`. Its tables, SSM paths, log groups and avatar buckets name the stage, and
its KMS conditions require `aws:ResourceTag/stage = <stage>`. Each rendered deployer policy lets
its deployer create roles only under its own stage's boundary, and the templates
(`template.yaml`, `console.yaml`, `portal.yaml`) pick the boundary with an `IsStg` condition. A
shared boundary would let stg's CI make a role that reaches prod's table, parameters and key. No
deployer policy grants a right to change either boundary policy.

**Names.** The prod role's name keeps the rule from the CI work: it does not match
`auth-gate-*`, so no deployer can rewrite its trust policy.

**Manual prod work.** Restores, first deploys and fixes run under the admin profile. There is no
local prod deployer user, so no long-lived prod key exists.

**Size.** Each rendered policy must stay under 6144 characters.

### 4.3 Reserved concurrency

The account allows 1000 concurrent executions, and both stages share them. Prod reserves part of
that pool:

| Function | Reserved |
| --- | --- |
| verify | 100 |
| admin | 10 |
| jwks | 10 |
| Portal | 10 |
| Console | 10 |

Stg keeps the unreserved rest (860). Reserved concurrency costs nothing. It means a stg load test
cannot starve prod. The AuthGate and Portal templates gain the `ReservedConcurrency` parameter
the Console template already has. The deploy scripts pass it only when `STAGE=prod`.

### 4.4 Scripts that refuse prod

**Refused outright.** These scripts exit with an error before any AWS call when `STAGE=prod`:

- `08-reset-data.sh`;
- `06-prune-clients.sh`;
- `07-prune-factors.sh`;
- `scripts/perf/loadtest.sh` (already does);
- `scripts/perf/raise-app-limits.sh`, because prod registers its app clients with the higher limit
  from the start.

**Purge.** `99-purge.sh`, `scripts/console/purge.sh` and `scripts/portal/purge.sh` run on prod only
with `--prod` and the typed confirmation `purge prod`.

### 4.5 Smoke on prod

The stg smokes create and delete their own clients. On prod, the smoke must not create clients in
the live table, so it works as follows:

- **Setup.** At the first deploy, a permanent client `smoke-prod` is registered. It has one
  permanent synthetic subject with a PIN. Its key goes to SSM
  `/credo/auth-gate/prod/smoke-key`.
- **AuthGate smoke.** It runs one full PIN round: begin, verify, then check the token against
  JWKS. That exercises KMS `Sign` and DynamoDB, and writes only a challenge item (with a ttl) and
  that subject's counters.
- **Portal and Console smokes.** On prod they only read: pages, health and an unauthenticated 401.

## 5. CI

### 5.1 stg (unchanged)

`ci.yml` runs `check` on pull requests. On push to `main` it runs `check`, then deploys stg and
runs its smokes, as today.

### 5.2 prod: `deploy-prod.yml`

**Trigger.** `workflow_dispatch` with one input, `sha`. Empty means the head of `main`.

**Runs in.** GitHub Environment `prod`, whose deployment branches are limited to `main`.

**Concurrency.** Group `deploy-prod`, never cancelled. Two prod deploys never overlap.

**Steps:**

1. **Gate.** `scripts/ci/prod-gate.sh SHA` refuses the deploy when either:
   - `SHA` is not an ancestor of `origin/main`, or
   - the `ci.yml` push run for `SHA` did not conclude `success`, including its deploy job.

   It reads the GitHub API with the workflow's token.
2. **Checkout and role.** Check out `SHA`, then assume `ci-auth-gate-deploy-prod`.
3. **Preflight.** `scripts/ci/preflight.sh` with `STAGE=prod`.
4. **Backup.** `scripts/backup/backup.sh prod` (§6). If it fails, the deploy stops.
5. **AuthGate.** `02-build.sh`, `03-deploy.sh`, then the prod smoke.
6. **Portal.** `scripts/portal/deploy.sh`, then the read-only smoke.
7. **Console.** `scripts/console/deploy.sh`, then the read-only smoke.

**Rollback.** Run the workflow again with an earlier good `SHA`. If data was damaged, restore from
the backup made just before the bad deploy (§6).

Go builds from the same commit give the same binary, so prod runs what stg ran. The web apps
embed per-stage URLs, so they are built per stage in any design.

## 6. Backup and restore

All three prod tables have deletion protection and PITR for 35 days. Both are already in the
templates for every stage. The scripts:

- **`scripts/backup/backup.sh STAGE`** (CI, prod role):
  - creates an on-demand backup of each of the three tables, named
    `<table>-<UTC yyyymmddThhmmss>-<sha7>`;
  - lists that table's user backups whose names start with `<table>-`, and deletes all but the
    newest 10;
  - exits non-zero on any failure.
- **`scripts/backup/restore.sh`** (admin only, never in CI):
  - restores from either a point in time (`--to-time`) or a backup ARN (`--backup`);
  - always restores into a **new** table, `<table>-restore-<UTC yyyymmddThhmmss>`;
  - refuses a target name that exists or that names a live table;
  - waits for the table, then prints its item count.
- **`scripts/backup/copy-back.sh`** (admin only):
  - copies items from a restored table into the live one, either all of them or only those whose
    `pk` starts with a given prefix (for example, one client's items);
  - by default it is a dry run that prints counts only;
  - with `--apply`, it asks for a typed confirmation.

  A copy-back is chosen over swapping tables, because the tables belong to CloudFormation stacks.
- **Rehearsal** (in the runbook):
  1. Restore `auth-gate-prod` to a new table.
  2. Compare its item count with the live table's.
  3. Delete the restored table.

## 7. Alarms

Stack `auth-gate-ops-prod`, deployed by the prod workflow after the apps. It holds:

- **Topic.** SNS topic `auth-gate-alarms-prod`.
- **Subscription.** One email subscription, to the address in SSM
  `/credo/auth-gate/prod/alarm-email` (`support@authgatehq.com`). Its confirmation email is
  clicked once.
- **Alarms.** The alarms below. Each notifies on both `ALARM` and `OK`, and treats missing data as
  not breaching.

| Alarm | Metric | Threshold (5 min) |
| --- | --- | --- |
| `Throttles` per function (verify, admin, jwks, Portal, Console) | AWS/Lambda Throttles, Sum | ≥ 1 |
| Lambda `Errors` for verify and admin | AWS/Lambda Errors, Sum | ≥ 5 |
| verify 5xx | Metric filter on the access line, `status >= 500` | ≥ 5 |
| KMS throttling | Metric filter on verify's log for `ThrottlingException` | ≥ 1 |
| DynamoDB throttling on `auth-gate-prod` | AWS/DynamoDB ThrottledRequests, Sum | ≥ 1 |

That is 10 alarms. The plan must confirm that a KMS throttling error is actually logged by verify
with that text. Otherwise the KMS alarm can never fire, and logging that error becomes part of
the task.

## 8. First rollout (once, in order)

The full commands go in a runbook, `docs/runbooks/rollout-prod.md`.

1. **Before the merge (admin profile):**
   - Tag stg's KMS key and all three stg distributions with `stage = stg`.
   - Then `00-deployer.sh` renders and applies the per-stage policies. The tags come first because
     stg's narrowed boundary allows `kms:Sign` and `GetPublicKey` only on a key tagged
     `stage = stg`: applied before the tag, it would deny stg's verify and jwks functions. The
     script refuses to run if stg's key lacks the tag.
   - `00-ci-role.sh prod` creates `ci-auth-gate-deploy-prod`.
   - Create the GitHub Environment `prod`, limited to `main`.
2. **Move stg:**
   - Add the Turnstile hostnames (`portal-stg.` and `portal.`).
   - Add the `-stg` DNS records. They point at the existing stg distributions, so they go in
     before the merge: the merge deploy's smokes then resolve the new names at once, and no
     resolver caches a "no such name" answer.
   - Merge. CI deploys stg on the `-stg` hosts.
   - Run `register-client --replace` for the Portal, then the Console, on stg, redeploying each with
     the new client id.
   - Redeploy auth-app's demo with `AUTHGATE_BASE_URL=https://api-stg.authgatehq.com`.

   Stg and the demo are down for a short time in this step. Each name can sit on only one
   distribution, so stg must release the prod names before prod can take them.
3. **First prod deploy (admin profile).** The order is fixed by what each line needs:
   - `01-ssm.sh`, then the domain, certificate and alarm-email parameters, and the Portal's operator
     key.
   - `03-deploy.sh`.
   - Point the `api` DNS record at prod. `05-smoke-prod-setup.sh` calls `https://api.authgatehq.com`.
   - Create `smoke-prod`, with its subject and SSM key, then run the prod smoke. Its first call
     makes verify run, which creates the log group `/aws/lambda/auth-gate-prod-verify`.
   - Deploy Portal, register its client, deploy it again; then the same for the Console (two passes,
     as on stg). Point the `portal` and `admin` DNS records at prod.
   - Create the owner's Console admin with `create-admin`.
   - Deploy `auth-gate-ops-prod`. Its metric filters need verify's log group, so it comes after the
     prod smoke; and the workflow's preflight requires it, so it comes before the first
     `deploy-prod.yml` run.
4. Confirm the SNS subscription email at `support@authgatehq.com`.
5. Run the restore rehearsal (§6).
6. Run `deploy-prod.yml` once on a good `SHA`, to prove the workflow end to end.
7. Create Infinity's organisation in the prod Portal.

## 9. Testing

### 9.1 Automated, in `pnpm run check`, hermetic

Each test states its reason.

- **Rendered policies.**
  - Every ARN names its own stage, and no `auth-gate-*` wildcard remains that could match the
    other stage. Reason: one stray wildcard lets stg's CI change prod.
  - The prod policy holds no stg name, and the stg policy holds no prod name.
  - Each policy is under 6144 characters.
- **Refusals.** With `STAGE=prod`:
  - each script in §4.4 exits non-zero with no AWS call;
  - purge needs both `--prod` and `purge prod`.
- **`backup.sh`.**
  - The backup name carries the `sha7`.
  - It deletes only backups whose names start with `<table>-`, and keeps the newest 10.
  - A failed `create-backup` exits non-zero.
- **`restore.sh` and `copy-back.sh`.**
  - They refuse an existing or live target table.
  - A dry run writes nothing.
  - `--apply` needs the confirmation.
- **`prod-gate.sh`**, with a stubbed GitHub API:
  - it refuses a `SHA` that is not on `main`;
  - it refuses a `SHA` whose stg run failed or is still running;
  - it accepts a `SHA` whose stg run succeeded.
- **Templates.**
  - Templates are validated by `sam` at deploy; `sam` is not part of `check`.
  - Reserved concurrency is set only when `STAGE=prod`.
- **Host names.** `prod` gives `api.authgatehq.com`, and `stg` gives `api-stg.authgatehq.com`, for
  all three apps.

### 9.2 On AWS, by the owner (done condition)

Prod is done when all seven checks below pass, each with evidence:

1. **IAM simulator proofs.**
   - The stg identities are `implicitDeny` on prod's stack, table, function and its KMS key or
     distribution tagged `stage=prod`.
   - The prod role is `implicitDeny` on stg's.
   - Each identity is `allowed` on its own stage.
2. **Stg on its new names.** Stg CI is green on the `-stg` hosts, and the auth-app demo works
   against `api-stg.authgatehq.com`.
3. **First prod deploy.**
   - The prod smokes are green.
   - `https://api.authgatehq.com/.well-known/jwks.json` serves prod's key.
   - Tokens carry the issuer `https://api.authgatehq.com`.
4. **`deploy-prod.yml`.**
   - It refuses a `SHA` that never passed stg.
   - It is green on a good `SHA`.
   - The backup it made carries that `sha7`.
5. **Restore rehearsal.** The restored table's item count matches the live table's.
6. **Alarm test.** After `aws cloudwatch set-alarm-state` on one alarm, an `ALARM` email and then
   an `OK` email reach `support@authgatehq.com`.
7. **Refusals.** Each script in §4.4 refuses `STAGE=prod`.

## 10. Cost

All of this is estimated from public prices for ap-southeast-1, rounded up.

**Fixed, about 2 USD a month:**

- 1 KMS key: 1 USD;
- 10 alarms: 1 USD;
- PITR and backups on tables of a few MB: under 0.05 USD.

These are free:

- SNS email at this volume;
- the metric filters;
- SSM standard parameters;
- reserved concurrency.

**Per verification, at most 0.00005 USD.** This is the figure the load test uses, and it is
conservative. Most of it is KMS `Sign`, at 0.15 USD per 10000. The rest is DynamoDB on demand, and
Lambda at 1024 MB once the free tier is used up.

Lambda, CloudFront and CloudWatch Logs have monthly free tiers, which prod shares with stg's load
tests.

## 11. Guidance for Infinity (documented, no code)

The integration guide in the docs explains how Infinity uses one AuthGate client for all its hubs:

- **One client.** Infinity registers one client in the prod Portal. Its `rpId` is the parent
  domain, and its `origins` list each hub's subdomain.
- **The sign-in flow.**
  1. The user enters an email.
  2. Infinity's backend maps that email to a `subjectId`.
  3. Infinity's backend opens a challenge.
  4. The browser shows the device prompt, or a QR code if the passkey is on another device.
  5. Infinity's backend verifies the token against JWKS.
- **What stays Infinity's job:**
  - the session shared across hubs;
  - a fallback when the user has no passkey (PIN or recovery code);
  - an identical answer for unknown and known emails, so that nobody can test which emails have
    accounts.
