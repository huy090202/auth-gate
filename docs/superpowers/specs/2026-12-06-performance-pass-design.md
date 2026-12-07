# Performance pass before production — design

Date: 2026-12-06. Status: draft for the owner's review. Branch `feat/perf`.

## 1. Purpose

A system with real users is about to integrate AuthGate, and a production stage follows this
branch. The owner asked for a performance pass before prod: database access and indexes, loops
that call the database inside loops, sequential calls that could run concurrently, and measured
p50, p95 and p99 latencies.

A read-only audit of `main` at 8309242 found:

- **No index is missing.** Every list reads an index item (`CLIENTS`, `OWNER#`, `TENANTS`), no
  Lambda path scans a table, and every Query has a key condition and pages correctly.
- **No loop is quadratic in CPU.** Every nested loop is pages times items. The cost is the network
  call inside the loop (N+1).
- **The real costs**, by impact:
  1. argon2id (64 MiB, 3 passes) runs on a 256 MB arm64 verify Lambda, estimated at 1 to 3 s per
     PIN check;
  2. the account allows 40 concurrent Lambda executions, shared by every function;
  3. a PIN verification makes 15 network calls in a row;
  4. KMS signs every token, under a 300 requests/s account quota;
  5. the Portal and the Console are each one AuthGate client, capped at 50 calls/s;
  6. N+1 reads in the Portal operator list (101 calls in a row), members, tenants and the
     Console's tenant pages;
  7. an organisation with more than about 2000 to 3000 audit entries can never finish deleting.

The audit's figures are estimates, which is why this branch measures before and after.

Decided by the owner on 2026-12-06:

- **Target:** the real system's peak rate is unknown. The target is 10 verifications a second
  with a verify p99 under 1 s and no 5xx, and the load test ramps on until the system breaks, so
  the real ceiling is known.
- **One branch, measure, fix, measure again.**
- **Security promises stay as they are:** argon2id for the PIN, a revoked key stops working on
  the next request (no key cache), and the signing key never leaves KMS. They are revisited only
  if the measured numbers still miss the target after this branch.

Done means:

1. `cmd/loadtest` runs the verification mix in §2 at a fixed arrival rate, prints p50, p95 and
   p99 per route and factor, and cleans up after itself on every exit path.
2. A baseline run and an after run on stg, at 5, 10 and 20 verifications a second and then a
   ramp until failure, are recorded in `docs/reference/performance.md`. The baseline also tries
   the verify function at 256, 1024 and 1769 MB.
3. At 10 verifications a second, verify p99 is under 1 s with no 5xx.
4. Each N+1 fixed in §4 has a test that counts its DynamoDB calls.
5. Deleting an organisation with 5000 audit entries finishes, on DynamoDB Local, and a second run
   skips the entries the first one handled.
6. `pnpm run check` passes.

## 2. The load test tool

### 2.1 `cmd/loadtest`

A Go command beside `cmd/smoke`. It reuses smoke's API helper and its virtual passkey
(`descope/virtualwebauthn`). Flags: `-base-url`, `-rates 5,10,20`, `-step 3m`, `-ramp`,
`-subjects 200`, `-out <file.json>`, `-cleanup`. The admin key comes from `$ADMIN_KEY`, never argv.

One run:

1. **Set up.** Create a client named `loadtest-<unix time>` with the admin key, and PATCH its
   `rateLimit` to the maximum (burst 10000, 5000 per second), so the test measures AuthGate and
   not the limiter. The client key lives only in memory and is never printed.
2. **Seed.** Enroll the subjects, at most 8 at a time:
   - every subject gets a PIN;
   - about 30% also get a virtual passkey;
   - about 30% also get a set of recovery codes.
3. **Run.** For each rate, start verifications at that fixed arrival rate (an open model), never
   waiting for earlier ones, so a slow server cannot hide its latency.

   | Kind | Share |
   |---|---|
   | PIN, correct | 75% |
   | PIN, wrong | 5% |
   | Passkey | 12% |
   | Recovery code | 3% |
   | `GET /api/factors/{subjectId}` | 5% |

   - A verification is `POST /api/challenges` then `POST /api/challenges/{id}/verify`. Both are
     timed separately.
   - **One verification per subject at a time.** When no subject of the right kind is free, the
     start counts as `dropped` and is reported. Rising drops mean the tool, not the server, is the
     limit.
   - **Wrong PINs are spread across subjects.** The subject's next correct PIN resets its counter,
     so no subject reaches the default lockout of 5.
   - **Recovery codes are regenerated** when a subject has fewer than 2 left. That call is not
     part of the results.
   - With `-ramp`, after the fixed rates the rate rises by 5 a second each minute until the 5xx
     plus 429 rate passes 5%, or the p99 passes 5 s, or the cap in §2.2 is reached.
4. **Report.** Per rate, one table of route by factor: count, p50, p95, p99, max, 4xx, 429, 5xx
   and dropped. The same numbers are written as JSON to `-out`.
5. **Clean up.** Purge every subject, then delete the client, on every exit path including
   Ctrl-C. `-cleanup` alone lists clients through the admin API and deletes every one named
   `loadtest-*`, for a run that was killed hard.

### 2.2 `scripts/perf/loadtest.sh`

Reads `BaseUrl` from the stack outputs and the admin key from SSM, as `04-smoke.sh` does, and runs
`cmd/loadtest`. It never prints a key.

- **It refuses stage `prod`.**
- **Caps:** at most 50 verifications a second, 5 minutes per rate and 200000 requests per run.
  `--i-know` lifts the caps.
- **Confirmation:** it prints what it will run and an estimated cost, then asks the owner to type
  `loadtest <stage>`. Anything else exits with no change.
- **Memory sweep:** `--memory 256,1024,1769`.
  - For each value it sets the verify function's `MemorySize` with
    `aws lambda update-function-configuration`, waits for `LastUpdateStatus` `Successful`, and runs
    the rates.
  - Afterwards it restores the original value, on every exit path, including a failure and
    Ctrl-C.
  - This is a temporary, out-of-band change on stg only, run under the admin profile. The
    function ends in the state CloudFormation expects.
- **Server-side numbers:** after the run it queries CloudWatch Logs Insights over the run's
  window for:
  - per-route p50, p95 and p99 from the access line in §2.3;
  - per-function `@duration` and `@initDuration` percentiles from the Lambda `REPORT` lines;
  - the count of cold starts.

  It reads `ConcurrentExecutions` and `Throttles` from CloudWatch metrics.

### 2.3 The access line

The verify role gains one JSON log line per request: `route` (the matched pattern, such as
`POST /api/challenges/{challengeId}/verify`), `status` and `ms`.

- No subject, key, client id or IP is logged.
- It costs about 15 MB of logs per 100000 requests.
- It gives server-side latency per route without the owner's network in it, and it stays useful in
  prod.

The baseline run happens before this line reaches stg, so the baseline has client-side numbers
and Lambda `REPORT` durations only. Both runs are made from the same machine, so their client-side
numbers compare fairly.

### 2.4 x86 against arm64

The functions run on arm64, where `golang.org/x/crypto/argon2` has no assembly. Changing the
Lambda architecture on stg would mean building and uploading a second binary outside CI, so the
sweep does not do it.

Instead, `BenchmarkHash` in `internal/auth/pin` runs locally twice: once normally and once with
`-tags purego`. On amd64 the ratio between them is what assembly buys; arm64 always runs the
generic code. The result goes in `performance.md`. x86 is considered only if 1769 MB on arm64
still misses the target.

### 2.5 Cost

One full run is 3 memory values, each at 5, 10 and 20 a second for 3 minutes, plus a ramp. That is
about 20000 to 30000 verifications, under 1 USD. The script prints its own estimate before it
asks.

If the account's Lambda concurrency is still 40, the ramp stops at that ceiling. `Throttles` in the
report shows it.

## 3. Changes to AuthGate

**Verify memory.** The verify function gets its own `MemorySize`, chosen from the baseline sweep
(1024 expected). The admin and jwks functions stay at 256.

**Every verify-role request.** After the key lookup, the client item and the rate-limiter
bucket are read concurrently; the bucket needs only the client id. The refill is computed once
both are in. This saves one call in a row on every request.

**A successful PIN verification:**

- Completing the challenge, resetting the PIN failure counter and the KMS signature run
  concurrently.
- The token is returned only if completing the challenge succeeded. One challenge still yields at
  most one token. A lost race costs one wasted signature, and that token is never sent.
- The reset is skipped when the record just read has `failedCount` 0 and no `lockedUntil`. A
  concurrent wrong attempt that lands in between may leave a count of 1, which errs toward
  locking, not toward letting through.

**A successful passkey verification:** completing the challenge, the credential's
`UpdateCredentialUse` and the signature run concurrently, under the same rule.

**Recovery codes:**

- `RecoveryState` becomes one Query of the subject's partition with `begins_with(sk, "RC")`. It
  returns every `RC#` item and `RCMETA` together.
- The verify answer's `recoveryCodesLeft` is the count read before the use, minus one. The second
  read is dropped.
  - When two different codes of one subject are used at once, one answer can be one too high.
  - This is accepted: the number is advisory, and the next `GET /api/factors` is exact.
- The failure reset is skipped when the count is 0 and the set is not locked, as for the PIN.
- Opening a recovery-code challenge uses the same single Query.

**The factor list.** `ListFactors` becomes one Query of `pk = S#<clientId>#<subjectId>`, paged.
It sorts the items by their `sk` prefix into the PIN flag, the passkeys and the code count. This
replaces `GetPIN` plus two Queries. It runs on every Portal and Console `/api/me`.

**A batch owner read for the Console.** `GET /api/owners?ids=<id>,<id>,…` on the admin role:

- 1 to 50 ids, each a valid tenant id, otherwise `400 invalid_id`, the answer the single owner
  route already gives;
- one `BatchGetItem`, which retries `UnprocessedKeys`;
- the answer is `200 {owners: [...]}` in the existing owner view, and an id with no owner is
  left out.

## 4. Changes to the Portal

**Operator tenant list** (`GET /api/operator/tenants`):

- One Query of the `TENANTS` index.
- One `BatchGetItem` for the 50 tenants.
- One `BatchGetItem` for their creators, de-duplicated.
- That is 3 calls, where today there are 101 in a row.

**Batch reads:**

- `ListMembers` reads its users with one `BatchGetItem`.
- `GET /api/tenants` reads the memberships' tenants with one `BatchGetItem`.
- The operator user view reads the user's tenants with one `BatchGetItem`, and fetches the user's
  AuthGate factors concurrently with the memberships.

A shared helper, `dynamo.BatchGet`, splits keys into chunks of 100 and retries `UnprocessedKeys`
with backoff. Every batch read goes through it.

**Organisation deletion** (`FinishDeletion`):

- The audit Query projects `ttl` as well. Entries that already have a `ttl` at or before the
  target are skipped, so a rerun does not pay for them again.
- The remaining updates run 16 at a time.
- `GET /api/tenants` still resumes a pending deletion, but within a 2 s budget. When the budget
  runs out, the page answers and the next request continues from where this one stopped. The
  deletion request itself keeps its full timeout.
- `DeleteAllInvites` and the per-member steps are unchanged; their counts are bounded by the
  invite and member limits.

**Run independent reads concurrently:**

- The session guard reads the user and the rate-limiter bucket at the same time, after the
  session.
- The member guard reads the membership and the tenant at the same time.
- `GET /api/me` asks AuthGate for the factors and counts the recovery codes at the same time.
- Sign-in reads its two Turnstile counters at the same time, and resets a failure counter only
  when it is not 0, as the Console already does.

## 5. Changes to the Console

**A tenant's page** (`GET /api/tenants/{tid}`):

- The Portal tenant, the AuthGate owner, the owned clients and the last suspension are fetched
  concurrently, with an errgroup.
- The last suspension comes from a new item, `LASTSUSPEND#<tid>`, written in the same call that
  records a tenant suspension. It holds the reason, the admin and the time.
- The search through up to 1000 audit entries is removed. There is no backfill: prod starts
  empty, and on stg a tenant suspended before this branch shows no last suspension until it is
  suspended again.

**The tenant list** reads the page's owners with `GET /api/owners?ids=` (§3), in one call instead
of 50.

**Connections.** The Console's and the Portal's shared HTTP transport keeps up to 16 idle
connections per host instead of 2.

## 6. Cold start, build and infrastructure

- **SSM:** `ssmx` keeps one SSM client per process, and each binary reads its parameters
  concurrently. No new IAM: it is still `ssm:GetParameter`.
- **Build:** add `-tags lambda.norpc` to every Lambda build.
- **IAM:** `dynamodb:BatchGetItem` is added to:
  - `infra/role-boundary.json` (the permissions boundary);
  - the Portal role (`infra/portal.yaml`);
  - the AuthGate admin role (`infra/template.yaml`).

  **Before merge**, the owner reruns `scripts/setup-and-deploy/00-deployer.sh` under the admin
  profile so the boundary allows it, as for `feat/operator`.
- **The Portal's and the Console's AuthGate clients** get `rateLimit` burst 1000 and 500 per
  second, set at registration (`scripts/portal/register-client.sh` and the Console's) and, once
  for stg, by an admin PATCH printed in the deploy notes. 500 per second stays under what one
  DynamoDB item takes in conditional writes.

## 7. Not in scope

- An HMAC pepper in place of argon2, a key-to-client cache, and a local signing key. Each changes
  a security promise; they are revisited only if the after numbers miss the target.
- Sharding the rate limiter.
- Provisioned concurrency, which has a fixed monthly cost.
- Load tests of the Portal and the Console. Their users are operators and customers, and the
  call-count tests in §8 cover their fixes.
- The Scans in the operator scripts (`backfill-clients`, `prune-factors`, `stg-reset`).
- Changing how KMS signs. Only the quota and an alarm are documented.

## 8. Tests and checks

Go tests on DynamoDB Local, one for each harm:

- **A counting DynamoDB client** wraps the real one in tests and counts calls by operation. It
  proves:
  - the operator tenant list makes 3 calls for 50 tenants;
  - `ListMembers`, `GET /api/tenants` and the operator user view make one batch read;
  - `ListFactors` makes 1 call;
  - a recovery-code verify reads the set's state with 1 call, where today it makes 4 (two
    reads of 2 calls each).
- **One token per challenge:** two concurrent correct verifies of one challenge yield exactly one
  token. Run for the PIN, the passkey and the recovery code.
- **A failed completion** returns no token.
- **`dynamo.BatchGet`:** more than 100 keys are chunked, and `UnprocessedKeys` are retried.
- **Organisation deletion:** 5000 audit entries finish, and a second run makes no write for an
  entry already handled.
- **The 2 s budget:** a deletion that runs out of budget answers the page, and the next call
  finishes it.
- **`GET /api/owners?ids=`:** 0 ids, 51 ids or a malformed id answer `400 invalid_id`, a missing owner is left out, and the route
  needs the admin key.
- **The Console's last suspension** comes from the new item, and a suspension writes it.
- **The access line** never contains the subject, the key or the client id.

Shell tests with a stubbed `aws`:

- `loadtest.sh` refuses `prod`;
- it does nothing without the typed confirmation;
- it restores the original memory after a failure.

Bruno: `GET /api/owners?ids=` without the admin key answers `401`.

The gate is `pnpm run check`.

## 9. Order of work and deployment

1. Build `cmd/loadtest`, `loadtest.sh` and the argon2 benchmark.
2. **Baseline:** run on stg against the current code, with the memory sweep. It needs the admin
   profile. The owner runs it, or lets Claude run it.
3. Make the changes in §3 to §6, with their tests.
4. **Before merge:** the owner reruns `00-deployer.sh`, then merges. CI deploys stg. The owner runs
   the one-off PATCH that raises the Portal's and the Console's rate limits on stg.
5. **After run:** the same scenario again. The before-and-after tables go into
   `docs/reference/performance.md` in a small docs commit.

**Fixed monthly cost:** none. Load test runs cost under 1 USD each.

## 10. Docs

- `docs/reference/performance.md`, which covers:
  - how to run the load test;
  - the before-and-after tables and the memory sweep;
  - the argon2 benchmark;
  - a prod checklist: raise the Lambda concurrency quota, raise the KMS request quota, and alarm
    on Lambda throttles and KMS throttling.
- `docs/reference/api.md` gains `GET /api/owners?ids=`.
- A short memo, `docs/memo/performance-pass.md`, which records:
  - why there is no new index;
  - why the security promises were kept;
  - why the x86 comparison is a benchmark;
  - why the Console's last suspension became an item.
- `README.md` gains one line pointing to `performance.md`.
