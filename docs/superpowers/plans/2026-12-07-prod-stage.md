# Prod Stage Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a `prod` stage that runs beside `stg` in the same AWS account. Prod has:

- its own names;
- deploy rights scoped to its stage;
- reserved concurrency;
- guarded scripts;
- a credential-safe smoke test;
- pre-deploy backups and restore tooling;
- alarms;
- a hand-started deploy workflow that is gated on stg.

**Architecture:** Every stage-specific value comes from `STAGE`. Prod is the only stage with:

- bare host names;
- reserved concurrency;
- alarms;
- backups.

The IAM policy files become `${STAGE}` templates rendered per stage. Prod deploys through
`deploy-prod.yml`. It rebuilds a commit whose `ci.yml` run on `main` deployed stg successfully.

**Tech Stack:** Bash scripts with hermetic tests (stub `aws`, `curl`, `go`), Go 1.26, AWS SAM and
CloudFormation, GitHub Actions, IAM, DynamoDB backups, CloudWatch and SNS.

**Spec:** `docs/superpowers/specs/2026-12-07-prod-stage-design.md`

## Global Constraints

- Code, comments, docs and commit messages in English. Conventional Commits.
- `pnpm run check` (lint, shell tests, `make check`) passes at the end of every task. Run it as
  `PATH=$HOME/go/bin:$PATH pnpm run check`.
- Stages: `stg` and `prod`. A script's default stage stays `stg`.
- Host rule: `<prefix>-<stage>.<domain>` for any stage other than `prod`, `<prefix>.<domain>` for
  `prod`. The empty prefix (apex) is unchanged for every stage. Prefixes: `api`, `admin`,
  `portal`.
- Reserved concurrency on prod: verify 100, admin 10, jwks 10, Portal 10, Console 10. Stg gets
  none, unless the existing `CONSOLE_RESERVED_CONCURRENCY` override is set.
- **Ruling (amends spec §4.2):** stg keeps the existing names `auth-gate-deployer-policy` and
  `auth-gate-deployer-edge-policy`. Renaming them would detach live policies during the rollout.
  Prod's are named:
  - `auth-gate-deployer-policy-prod`;
  - `auth-gate-deployer-edge-policy-prod`;
  - `auth-gate-ops-policy-prod`, which holds the backup, alarm, SNS and metric-filter rights.
    These rights live in a third policy so that each policy stays under 6144 characters.
- Every rendered policy stays under 6144 characters when minified with `jq -c`.
- The prod CI role is `ci-auth-gate-deploy-prod`. Its trust `sub` is exactly
  `repo:huy090202@100850219/auth-gate@1423990644:environment:prod`.
- SSM, prod only:
  - `/credo/auth-gate/prod/smoke-key` and `/credo/auth-gate/prod/smoke-pin` (SecureString);
  - `/credo/auth-gate/prod/alarm-email` (String, `support@authgatehq.com`).
- The smoke client is named `smoke-prod`. Its subject is `smoke-prod-subject`.
- Backup names are `<table>-<UTC yyyymmddThhmmss>-<sha7>`. 10 are kept per table. Restore targets
  are named `<table>-restore-<UTC yyyymmddThhmmss>`.
- Ops stack `auth-gate-ops-prod`, SNS topic `auth-gate-alarms-prod`, 10 alarms (spec §7). Each
  alarm notifies on `ALARM` and on `OK`, with `TreatMissingData: notBreaching`.
- Never print a key, a PIN, a subject id of a real user or a client id in logs or errors.
- No new fixed monthly cost besides 1 KMS key and the 10 alarms.
- Every new test states its reason in a `# Why:` comment, following
  `scripts/perf/test/loadtest.sh`.

## Review Focus

1. **A `ci.yml` run that succeeded but skipped `deploy`.** Example: a rerun, or a run whose
   condition was false. The gate must refuse unless the `deploy` job itself concluded `success`.
   Test in Task 9.
2. **The `sha` input given short, as a branch name, or with junk.** The gate resolves it to a
   full 40-character SHA on `main`, or refuses. Test in Task 9.
3. **Backup pruning on a table with fewer than 10 backups, or with backups someone made by
   hand.** The script deletes nothing that is not its own, and nothing while it holds 10 or
   fewer. Test in Task 7.
4. **`--prod` passed to a purge with `STAGE=stg`, or `STAGE=prod` without `--prod`.** Both are
   refused before any AWS call. Test in Task 5.
5. **A stage other than `stg` or `prod` (for example `dev`).** It gets `-dev` hosts and no reserved
   concurrency. Test in Task 1 and Task 2.

---

### Task 1: Per-stage host names

**Files:**
- Modify: `scripts/domain/lib.sh` (`app_host`)
- Modify: `scripts/domain/dns-records.sh`, so that the API, Console and Portal rows come from `app_host`
- Modify: `docs/reference/custom-domain.md` (hostname table: prod and stg columns)
- Test: `scripts/domain/test/lib.sh`, `scripts/domain/test/dns-records.sh`

**Interfaces:**
- Produces: `app_host PREFIX` echoes `PREFIX.DOMAIN` when `STAGE=prod`, `PREFIX-$STAGE.DOMAIN`
  for any other stage, and `DOMAIN` for an empty prefix. Every caller (`03-deploy.sh`,
  `console/deploy.sh`, `portal/deploy.sh`, both `register-client.sh`) is unchanged.

- [ ] **Step 1: Write the failing tests.** In `scripts/domain/test/lib.sh`, replace the one
  `app_host` probe with:

```bash
# Why: prod owns the bare names; every other stage carries its name so two stages never claim one host.
probe issued 'STAGE=prod; DOMAIN=authgatehq.com; echo "$(app_host api) $(app_host admin) $(app_host "")"'
[ "$(cat "$tmp/out")" = "api.authgatehq.com admin.authgatehq.com authgatehq.com" ] && ok app_host_prod || nok app_host_prod
probe issued 'STAGE=stg; DOMAIN=authgatehq.com; echo "$(app_host api) $(app_host portal) $(app_host "")"'
[ "$(cat "$tmp/out")" = "api-stg.authgatehq.com portal-stg.authgatehq.com authgatehq.com" ] && ok app_host_stg || nok app_host_stg
probe issued 'STAGE=dev; DOMAIN=authgatehq.com; app_host api'
[ "$(cat "$tmp/out")" = "api-dev.authgatehq.com" ] && ok app_host_other_stage || nok app_host_other_stage
```

  In `scripts/domain/test/dns-records.sh`, assert that the output names
  `api-stg.authgatehq.com`, `admin-stg.authgatehq.com` and `portal-stg.authgatehq.com` for
  `STAGE=stg`, and the bare names for `STAGE=prod`.
- [ ] **Step 2: Run** `bash scripts/domain/test/lib.sh && bash scripts/domain/test/dns-records.sh`.
  Expect FAIL on `app_host_stg`.
- [ ] **Step 3: Implement** the host rule in `app_host`. Make `dns-records.sh` print its host rows
  through `app_host` (it already sources the libs that define `STAGE`).
- [ ] **Step 4: Run** the two tests, then `PATH=$HOME/go/bin:$PATH pnpm run check`. Expect PASS.
  The deploy-script tests in `scripts/domain/test/*.sh` that pinned `api.authgatehq.com` for
  stg change to the `-stg` names. That is a requirement change from the spec, so say so in the
  commit body.
- [ ] **Step 5: Commit** `feat(domain): per-stage host names, prod owns the bare names`.

### Task 2: Stage tags and reserved concurrency

**Files:**
- Modify: `infra/template.yaml`:
  - add `{ Key: stage, Value: !Ref Stage }` to the KMS key's and the distribution's `Tags`;
  - add the parameters `VerifyReservedConcurrency`, `AdminReservedConcurrency` and
    `JwksReservedConcurrency`, each with default `0` and the same `HasX`/`!If` pattern as
    `infra/console.yaml:42-113`.
- Modify: `infra/console.yaml`, adding the `stage` tag to its distribution.
- Modify: `infra/portal.yaml`, adding the `stage` tag to its distribution and a
  `ReservedConcurrency` parameter (same pattern).
- Modify: `scripts/setup-and-deploy/lib.sh`, adding `reserved_concurrency FN`.
- Modify: `scripts/setup-and-deploy/03-deploy.sh`, `scripts/portal/deploy.sh`,
  `scripts/console/deploy.sh`.
- Test: `scripts/domain/test/03-deploy.sh`, `scripts/domain/test/portal-deploy.sh`, and a new
  `scripts/console/test/deploy.sh` if no Console deploy test exists. Add any new file to
  `package.json` `test`.

**Interfaces:**
- Produces: `reserved_concurrency FN` echoes the prod value for `FN` in
  `verify|admin|jwks|portal|console` (100, 10, 10, 10, 10) when `STAGE=prod`. Otherwise it echoes
  nothing.
- Each deploy script adds `XReservedConcurrency=<n>` to `--parameter-overrides` only when the
  function returns a value. `CONSOLE_RESERVED_CONCURRENCY` still overrides the Console's value on
  any stage.

- [ ] **Step 1: Write the failing tests.** The deploy-script tests capture the `sam deploy` argv
  from the stub. Assert:
  - `STAGE=prod` → `VerifyReservedConcurrency=100`, `AdminReservedConcurrency=10`,
    `JwksReservedConcurrency=10` (03-deploy), `ReservedConcurrency=10` (portal and console);
  - `STAGE=stg` → none of these keys;
  - `STAGE=dev` → none.
  - `# Why:` prod's reservation is what stops a stg load test starving prod; stg must keep the
    unreserved pool.
- [ ] **Step 2: Run** the three tests. Expect FAIL.
- [ ] **Step 3: Implement** the templates, `reserved_concurrency` and the deploy-script wiring.
- [ ] **Step 4: Run** `sam validate --lint -t infra/template.yaml`, the same for
  `infra/portal.yaml` and `infra/console.yaml`, the tests, and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(infra): stage tag on keys and distributions; prod reserves concurrency`.

### Task 3: Per-stage deployer policies

**Files:**
- Modify: `infra/deployer-policy.json` and `infra/deployer-policy-edge.json`, so that every
  `auth-gate` resource pattern names `${STAGE}`.
- Create: `infra/ops-policy.json`, the prod-only template:
  - `dynamodb:CreateBackup` on the three `${STAGE}` tables;
  - `dynamodb:DeleteBackup` and `dynamodb:DescribeBackup` on `table/<each>/backup/*`;
  - `dynamodb:ListBackups` on `*` (this action has no resource scoping);
  - CloudFormation on `stack/auth-gate-ops-${STAGE}/*`;
  - `sns:*Topic*`, `sns:Subscribe`, `sns:Unsubscribe`, `sns:GetSubscriptionAttributes` and
    `sns:ListSubscriptionsByTopic` on `auth-gate-alarms-${STAGE}`;
  - `cloudwatch:PutMetricAlarm`, `DeleteAlarms`, `DescribeAlarms` and `TagResource` on
    `alarm:auth-gate-${STAGE}-*`;
  - `logs:PutMetricFilter`, `DeleteMetricFilter` and `DescribeMetricFilters` on the prod log
    groups;
  - S3 object rights on the SAM bucket prefix `auth-gate-ops-${STAGE}/*`.
- Create: `scripts/setup-and-deploy/render-policy.sh STAGE FILE`, which prints the minified
  rendered JSON.
- Modify: `scripts/setup-and-deploy/00-deployer.sh`. It renders the stg pair and applies it under
  the existing names, attached to the user as now. It then renders the prod pair and the ops
  policy, and applies them as `-prod` policies attached to no user.
- Modify: `docs/superpowers/specs/2026-12-07-prod-stage-design.md` §4.2, to record the naming
  ruling from Global Constraints.
- Test: create `scripts/setup-and-deploy/test/render-policy.sh` and add it to `package.json`
  `test`.

**Interfaces:**
- Produces: `render-policy.sh STAGE FILE`. Exit 0 prints one line of JSON. It dies on an unknown
  placeholder or invalid JSON.
- Patterns used:
  - `auth-gate-${STAGE}` and `auth-gate-${STAGE}-*` (AuthGate stack, functions, its roles, alias,
    table);
  - `auth-gate-console-${STAGE}`, `auth-gate-console-${STAGE}-*`, `auth-gate-portal-${STAGE}`
    and `auth-gate-portal-${STAGE}-*`;
  - SSM `/credo/auth-gate/${STAGE}/*`, `/credo/auth-gate-console/${STAGE}/*` and
    `/credo/auth-gate-portal/${STAGE}/*`;
  - the SAM bucket prefixes `auth-gate-${STAGE}/*`, `auth-gate-console-${STAGE}/*` and
    `auth-gate-portal-${STAGE}/*`;
  - log groups `/aws/lambda/auth-gate-${STAGE}-*`, `/aws/lambda/auth-gate-console-${STAGE}` and
    `/aws/lambda/auth-gate-portal-${STAGE}`.
- Tag conditions: every KMS and CloudFront condition that today checks `app = auth-gate` also
  checks `stage = ${STAGE}`, on both `aws:ResourceTag` and `aws:RequestTag`.
- Account-wide CloudFront policy rights stay as they are, with a `Sid` that says why.

- [ ] **Step 1: Write the failing test.** For each `STAGE` in `stg prod`, and for each file
  (`ops-policy.json` only for prod):
  - **`no_foreign_stage`:** every string containing `auth-gate` contains the stage, and none
    contains the other stage's name. `# Why:` one stray wildcard lets stg's CI change prod.
  - **`no_bare_wildcard`:** no string matches `auth-gate-\*` or `/credo/auth-gate/\*` without the
    stage.
  - **`under_limit`:** `${#rendered} -lt 6144`.
  - **`tag_conditions`:** every condition key `aws:ResourceTag/app` or `aws:RequestTag/app` has a
    sibling `.../stage` equal to the stage.
- [ ] **Step 2: Run** `bash scripts/setup-and-deploy/test/render-policy.sh`. Expect FAIL (no
  script).
- [ ] **Step 3: Implement** `render-policy.sh` using `sed` on `${STAGE}`, `jq -c` for validity, and
  a check that no `${` remains. Templatise the two JSON files, write `ops-policy.json`, and wire
  `00-deployer.sh`. If a rendered file reaches 6144 characters, move a whole statement group into
  `ops-policy.json` for prod, or split the file. Never drop a right.
- [ ] **Step 4: Run** the test, `shellcheck` on the new script, and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(iam): deployer policies rendered per stage; prod ops policy`.

### Task 4: Prod CI role

**Files:**
- Create: `infra/ci-trust-prod.json`, the same as `infra/ci-trust.json` with the prod `sub` from
  Global Constraints.
- Modify: `scripts/ci/00-ci-role.sh`, which reads `STAGE`:
  - `stg` → `ci-auth-gate-deploy`, `infra/ci-trust.json`, policies `auth-gate-deployer-policy` and
    `auth-gate-deployer-edge-policy`;
  - `prod` → `ci-auth-gate-deploy-prod`, `infra/ci-trust-prod.json`, the three `-prod` policies;
  - any other stage → die.
- Test: create `scripts/ci/test/00-ci-role.sh` and add it to `package.json` `test`.

- [ ] **Step 1: Write the failing test.** The stub `aws` logs its argv.
  - **`prod_role_prod_trust`:** with `STAGE=prod`, the role created or updated is
    `ci-auth-gate-deploy-prod`, its trust document is `infra/ci-trust-prod.json`, the attached
    ARNs are exactly the three `-prod` policies, and no `ci-trust.json` or unsuffixed policy
    appears.
  - **`stg_unchanged`:** with `STAGE=stg`, the result is exactly today's role, trust and two
    policies.
  - **`unknown_stage_refused`:** `STAGE=dev` exits non-zero before any IAM write.
  - `# Why:` the prod role must never trust a push to `main`, and the stg role must never hold
    prod's rights.
- [ ] **Step 2: Run** it. Expect FAIL.
- [ ] **Step 3: Implement** the stage switch in `00-ci-role.sh`.
- [ ] **Step 4: Run** the test and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(ci): prod deploy role trusted only from the prod environment`.

### Task 5: Scripts that refuse prod

**Files:**
- Modify: `scripts/setup-and-deploy/lib.sh`, adding `refuse_prod` and `purge_confirm`.
- Modify: `scripts/setup-and-deploy/06-prune-clients.sh`, `07-prune-factors.sh`,
  `08-reset-data.sh` and `scripts/perf/raise-app-limits.sh`, calling `refuse_prod` as their first
  statement after sourcing.
- Modify: `scripts/setup-and-deploy/99-purge.sh`, `scripts/console/purge.sh` and
  `scripts/portal/purge.sh`, which accept `--prod` and use `purge_confirm` in place of their
  stack-name prompt.
- Test: create `scripts/setup-and-deploy/test/prod-guards.sh` and add it to `package.json` `test`.

**Interfaces:**
- Produces: `refuse_prod NAME` dies with `NAME refuses stage prod` when `STAGE=prod`.
- Produces: `purge_confirm STACK PROD_FLAG`:
  - dies when `PROD_FLAG=1` and `STAGE` is not `prod`;
  - dies when `STAGE=prod` and `PROD_FLAG=0`;
  - otherwise prompts. On prod it asks for `purge prod`; on any other stage it asks for the stack
    name, as today. It dies on a mismatch.

- [ ] **Step 1: Write the failing test** with stub `aws` and stub `curl`. Each case asserts the exit
  code and an empty call log.
  - **`refuses_prod`:** `STAGE=prod`, for each of the four refusing scripts.
  - **`purge_prod_needs_flag`:** `STAGE=prod` without `--prod`, for each of the three purges.
  - **`purge_flag_needs_prod`:** `STAGE=stg` with `--prod`.
  - **`purge_prod_wrong_words`:** `STAGE=prod --prod` with the answer `auth-gate-prod` (the old
    prompt's answer).
  - **`purge_prod_ok`:** `STAGE=prod --prod` with `purge prod` reaches the first AWS call.
  - `# Why:` these scripts delete data, and prod holds real users' factors.
- [ ] **Step 2: Run** it. Expect FAIL.
- [ ] **Step 3: Implement** the two helpers and the call sites. The existing
  `scripts/setup-and-deploy/test/99-purge.sh`, `06-prune-clients.sh` and `08-reset-data.sh` tests
  must still pass unchanged for stg.
- [ ] **Step 4: Run** the new test, the old ones, and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(scripts): data-changing scripts refuse prod; purge needs --prod`.

### Task 6: Prod smoke

**Files:**
- Create: `cmd/smoke-prod/main.go`, with `cmd/smoke-prod/main_test.go`.
- Create: `scripts/setup-and-deploy/05-smoke-prod-setup.sh` (admin profile, prod only, run once).
- Modify: `scripts/setup-and-deploy/04-smoke.sh`. When `STAGE=prod`, it reads `smoke-key` and
  `smoke-pin` from SSM and runs `go run ./cmd/smoke-prod`, instead of Bruno and `cmd/smoke`.
- Test: `cmd/smoke-prod/main_test.go`; create `scripts/setup-and-deploy/test/smoke-prod-setup.sh`
  and add it to `package.json` `test`.

**Interfaces:**
- Consumes: from `internal/platform/authgate`, `Client{BaseURL, ClientKey, HTTP}` with
  `CreateChallenge(ctx, subject, purpose, "pin")` and `VerifyChallenge(ctx, id, &pin, nil)`, and
  `Verifier{BaseURL, Audience, HTTP}.Verify(ctx, tok, subject, purpose)`. Use a purpose the API
  accepts. Read `docs/reference/api.md`.
- Produces: `func run(ctx context.Context, base, clientKey, subject, pin string, hc *http.Client) error`
  in `cmd/smoke-prod`. `main` reads the key and PIN from `SMOKE_KEY` and `SMOKE_PIN`, never from
  flags. The flags are `-base-url` and `-subject` (default `smoke-prod-subject`).
- `05-smoke-prod-setup.sh`:
  - dies unless `STAGE=prod`;
  - with the admin key from SSM, creates client `smoke-prod`, with `rpId` the apex domain and
    `origins` `https://<apex>`;
  - enrols a random 6-digit PIN for `smoke-prod-subject`;
  - writes `smoke-key` and `smoke-pin` as SecureStrings, without putting either value on an argv;
  - when both parameters already exist, prints so and changes nothing.

- [ ] **Step 1: Write the failing tests.** `run` against an `httptest` fake AuthGate that signs
  tokens with a local ECDSA key and serves its JWKS:
  - **`TestRunOK`:** returns nil.
  - **`TestRunWrongIssuer`:** a token whose `iss` is not `base` returns an error.
  - **`TestRunVerifyRefused`:** the verify call answering `401` returns an error that contains
    neither the key nor the PIN.
  - **`TestRunWrongSubject`:** a token for another `sub` returns an error.

  For the setup script:
  - **`setup_refuses_stg`:** it refuses `STAGE=stg`.
  - **`setup_idempotent`:** when both parameters exist, no create call is made.
  - **`setup_no_secret_on_argv`:** the stub's argv log never holds the key or the PIN.

  `# Why:` the prod smoke runs on the live table with a long-lived key, so it must prove a real
  round trip and never leak the key or the PIN.
- [ ] **Step 2: Run** `go test ./cmd/smoke-prod/ && bash scripts/setup-and-deploy/test/smoke-prod-setup.sh`.
  Expect FAIL.
- [ ] **Step 3: Implement** `cmd/smoke-prod`, the setup script, and the `04-smoke.sh` branch.
- [ ] **Step 4: Run** the tests and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(smoke): prod smoke runs one PIN round trip on a fixed client`.

### Task 7: Backup, restore, copy-back

**Files:**
- Create: `scripts/backup/lib.sh` (sources `scripts/setup-and-deploy/lib.sh`, defines
  `backup_tables`), `scripts/backup/backup.sh`, `scripts/backup/restore.sh` and
  `scripts/backup/copy-back.sh`.
- Test: create `scripts/backup/test/backup.sh`, `scripts/backup/test/restore.sh` and
  `scripts/backup/test/copy-back.sh`, and add them to `package.json` `test`.

**Interfaces:**
- `backup_tables` echoes `auth-gate-$STAGE auth-gate-console-$STAGE auth-gate-portal-$STAGE`.
- `backup.sh STAGE`:
  - reads `GITHUB_SHA`, or `git rev-parse HEAD` when that is unset, for the `sha7`;
  - creates one backup per table;
  - lists `USER` backups, keeps those named `<table>-` followed by 8 digits, `T`, 6 digits, `-` and
    7 hex characters, and deletes all of those but the newest 10;
  - exits non-zero on any failure.
- `restore.sh` (admin, `ADMIN_PROFILE`):
  - arguments: `--table NAME` and either `--to-time ISO8601` or `--backup ARN`;
  - target `<table>-restore-<UTC stamp>`;
  - dies if the target exists or equals a name from `backup_tables`;
  - waits until the table is `ACTIVE`, then prints `items <n>`.
- `copy-back.sh` (admin):
  - arguments: `--from RESTORED --to LIVE [--pk-prefix P] [--apply]`;
  - without `--apply`, prints `would copy <n> items` and makes no write call;
  - with `--apply`, asks for `copy <n> items to LIVE`, then writes with `BatchWriteItem` in 25s
    and retries `UnprocessedItems`;
  - dies when `--to` is not in `backup_tables`, or when `--from` is in it.

- [ ] **Step 1: Write the failing tests** with stub `aws`:
  - **`name_has_sha`:** the backup name matches `<table>-[0-9]{8}T[0-9]{6}-<sha7>`.
  - **`prune_keeps_ten`:** with 12 script backups, exactly the 2 oldest are deleted.
  - **`prune_fewer_than_ten`:** with 4, none is deleted.
  - **`prune_ignores_foreign`:** with 12 script backups and 3 named `manual-…`, the 3 are never
    deleted.
  - **`create_failure_exits`:** a failing `create-backup` exits non-zero and deletes nothing.
  - **`restore_refuses_live_target`** and **`restore_refuses_existing_target`**.
  - **`copyback_dry_run_writes_nothing`:** no `batch-write-item` call.
  - **`copyback_apply_needs_words`:** a wrong answer means no write.
  - **`copyback_refuses_live_source`.**
  - **`copyback_empty_prefix_match`:** 0 items means no write and exit 0.
  - `# Why:` these scripts delete backups and write to live tables; each guard is the line
    between a recovery and a second outage.
- [ ] **Step 2: Run** the three tests. Expect FAIL.
- [ ] **Step 3: Implement** the four files. `restore.sh` uses `restore-table-to-point-in-time` or
  `restore-table-from-backup`, then `wait table-exists`. `copy-back.sh` scans with pagination.
- [ ] **Step 4: Run** the tests, `shellcheck`, and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(backup): pre-deploy backups, restore to a new table, guarded copy-back`.

### Task 8: Ops stack and the KMS throttle line

**Files:**
- Create: `infra/ops.yaml`, with parameters `Stage` and `AlarmEmail`. It holds:
  - the SNS topic `auth-gate-alarms-${Stage}` with an email subscription;
  - two `AWS::Logs::MetricFilter` on `/aws/lambda/auth-gate-${Stage}-verify`, one for
    `{ $.status >= 500 }` and one for the text `ThrottlingException`, both in namespace
    `AuthGate/${Stage}`;
  - the 10 alarms from spec §7, each named `auth-gate-${Stage}-<what>`.
- Create: `scripts/ops/deploy.sh`. It dies unless `STAGE=prod`, reads `alarm-email` from SSM, and
  deploys stack `auth-gate-ops-$STAGE` with `--s3-prefix auth-gate-ops-$STAGE`. Task 3's ops
  policy covers that prefix.
- Modify: `internal/auth/handler/respond.go`, only if the test below fails.
- Test: `internal/auth/handler/respond_test.go` or the handler test file that already covers
  `internal error`; create `scripts/ops/test/deploy.sh` and add it to `package.json` `test`.

- [ ] **Step 1: Write the failing tests.**
  - **Go, `TestInternalErrorLogsThrottling`:** a handler path whose signer returns an error
    wrapping the text `api error ThrottlingException: Rate exceeded` writes a log line that
    contains `ThrottlingException`. `# Why:` the KMS alarm counts that text; if it is not logged,
    the alarm never fires.
  - **Shell, `ops_refuses_stg`:** `STAGE=stg` exits before any AWS call.
  - **Shell, `ops_reads_email_from_ssm`:** the `sam deploy` overrides carry
    `AlarmEmail=<the stub value>`.
- [ ] **Step 2: Run** `go test ./internal/auth/handler/ -run Throttling` and
  `bash scripts/ops/test/deploy.sh`. Expect FAIL.
- [ ] **Step 3: Implement** `infra/ops.yaml` and `scripts/ops/deploy.sh`. If the Go test fails,
  keep the error text in the logged `err`, for example by not replacing it with a generic error.
- [ ] **Step 4: Run** `sam validate --lint -t infra/ops.yaml`, the tests, and `pnpm run check`.
  Expect PASS.
- [ ] **Step 5: Commit** `feat(ops): prod alarms to SNS email; KMS throttling is logged`.

### Task 9: Prod deploy workflow and gate

**Files:**
- Create: `scripts/ci/prod-gate.sh SHA_INPUT`. It reads `GITHUB_TOKEN` and `GITHUB_REPOSITORY`,
  and uses `curl` against the GitHub REST API and `git`.
- Create: `.github/workflows/deploy-prod.yml`.
- Modify: `scripts/ci/preflight.sh`. With `STAGE=prod` it also requires the stack
  `auth-gate-ops-prod`.
- Test: create `scripts/ci/test/prod-gate.sh` and add it to `package.json` `test`.

**Interfaces:**
- `prod-gate.sh`:
  - resolves `SHA_INPUT` (empty means `origin/main`) with `git rev-parse --verify "$SHA_INPUT^{commit}"`;
  - refuses unless the result is 40 lowercase hex characters and
    `git merge-base --is-ancestor SHA origin/main` succeeds;
  - lists `GET /repos/$GITHUB_REPOSITORY/actions/workflows/ci.yml/runs?head_sha=SHA&branch=main`;
  - for the newest run, lists its jobs, and accepts only when the run's `conclusion` is
    `success` and the job named `deploy` has `conclusion` `success`;
  - on success, prints `sha=<SHA>` to `$GITHUB_OUTPUT`, or to stdout when that variable is unset.
- `deploy-prod.yml`:
  - `on: workflow_dispatch` with input `sha` (string, default empty);
  - job `gate` (permissions `contents: read`, `actions: read`; checkout with `fetch-depth: 0`;
    runs `prod-gate.sh`);
  - job `deploy`, `needs: gate`, `environment: prod`, `concurrency: { group: deploy-prod,
    cancel-in-progress: false }`, permissions `id-token: write` and `contents: read`;
  - the deploy job checks out `needs.gate.outputs.sha` and runs the same setup actions, with the
    same SHA pins as `ci.yml`;
  - it assumes `arn:aws:iam::826113468815:role/ci-auth-gate-deploy-prod`;
  - `env: STAGE: prod`, with `EMAIL_FROM` and `TURNSTILE_SITE_KEY` from the environment's `vars`;
  - steps, in order:
    1. `preflight.sh`;
    2. `scripts/backup/backup.sh prod` with `GITHUB_SHA` set to the gate's SHA;
    3. `02-build.sh`, `03-deploy.sh` and `04-smoke.sh`;
    4. `scripts/portal/deploy.sh` and `scripts/portal/smoke.sh`;
    5. `scripts/console/deploy.sh` and `scripts/console/smoke.sh`;
    6. `scripts/ops/deploy.sh`.

- [ ] **Step 1: Write the failing test.** Use a temporary git repository with a `main` and a
  side branch, and a stub `curl` that serves canned JSON chosen by an environment variable.
  - **`refuses_not_on_main`:** a side-branch SHA is refused.
  - **`refuses_junk_input`:** `zz9` or `main; rm -rf /` is refused.
  - **`accepts_short_sha`:** a 7-character prefix of a `main` commit resolves and passes when its
    run succeeded.
  - **`refuses_failed_run`:** run `conclusion: failure` is refused.
  - **`refuses_in_progress`:** `status: in_progress`, `conclusion: null` is refused.
  - **`refuses_skipped_deploy`:** run `success`, job `deploy` `skipped` is refused.
  - **`refuses_no_run`:** zero runs is refused.
  - **`accepts_good`:** run `success` and `deploy` `success` passes and prints `sha=<40 hex>`.
  - `# Why:` the gate is the only thing between an untested commit and real users.
- [ ] **Step 2: Run** `bash scripts/ci/test/prod-gate.sh`. Expect FAIL.
- [ ] **Step 3: Implement** the gate, the workflow and the preflight change. Run `actionlint` on
  the workflow if `pnpm run check` already lints workflows. Otherwise check it by eye against
  `ci.yml`.
- [ ] **Step 4: Run** the test and `pnpm run check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(ci): hand-started prod deploy, gated on the commit's stg deploy`.

### Task 10: Runbook and docs

**Files:**
- Create: `docs/runbooks/rollout-prod.md`. It holds spec §8, steps 1 to 7, with paste-ready
  commands (stage and profile in each), then the seven checks of spec §9.2 with their commands:
  - the IAM simulator proofs, modelled on `docs/reference/deploy.md`'s proof block: stg identities
    against prod ARNs with `stage=prod` context expect `implicitDeny`; the prod role against stg
    expects `implicitDeny`; each against its own stage expects `allowed`;
  - the restore rehearsal;
  - `aws cloudwatch set-alarm-state` for the alarm test;
  - the refusal checks.

  Mark every step as admin or deployer. Say that stg and the demo are down during step 2.
- Modify: `docs/reference/deploy.md`, adding a "Prod" section (stages, `deploy-prod.yml`, the
  gate, backups, rollback by an earlier SHA, restore and copy-back) and linking the runbook.
- Modify: `docs/reference/custom-domain.md` (from Task 1, if not finished there) and
  `docs/reference/performance.md` "Before prod". Strike what is done: the quota is now 1000, and
  the alarms and app limits are in place.
- Modify: `docs/reference/api.md`, adding a section "One client for many apps" with spec §11's
  guidance. That guidance moves to the auth-app docs site in a later change in that repository.
- Modify: `README.md`, in the stages part: prod exists, how it deploys, link the runbook.

- [ ] **Step 1: Write** the runbook and the doc changes. Check every command against the scripts
  from Tasks 1 to 9: flags, file names and SSM names.
- [ ] **Step 2: Run** `pnpm run check` (markdown lint). Expect PASS.
- [ ] **Step 3: Commit** `docs(prod): rollout runbook, deploy reference, integration guidance`.
