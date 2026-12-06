# Performance Pass Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Measure AuthGate's verification latency on stg, remove the sequential and N+1 calls the audit found, and document before-and-after numbers.

**Architecture:** A Go load generator (`cmd/loadtest`) and a guarded wrapper script measure stg. Code changes cut round trips: one Query per subject partition, concurrent tails, a prefetched rate-limit bucket, `BatchGetItem` reads through one shared helper, a bounded and resumable organisation deletion, and concurrent independent reads in the Portal and the Console. Every fix is proven by a DynamoDB call-count test on DynamoDB Local.

**Tech Stack:** Go 1.26, aws-sdk-go-v2 (DynamoDB, SSM, Lambda, CloudWatch Logs via the `aws` CLI in scripts), `golang.org/x/sync/errgroup`, `descope/virtualwebauthn`, bash with a stubbed `aws` for script tests.

**Spec:** `docs/superpowers/specs/2026-12-06-performance-pass-design.md`

## Global Constraints

- Code, comments, docs and commit messages are in English; Conventional Commits; every commit ends with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- No new module dependency. `golang.org/x/sync` (already in `go.sum` as indirect) becomes direct for `errgroup`; nothing else is added.
- Never log, print or return a client key, admin key, PIN, recovery code, subject id or client id in the access line, the load test output or any error.
- Security promises unchanged: argon2id for the PIN, no key-to-client cache, the signing key stays in KMS, one challenge yields at most one token.
- Store tests run on DynamoDB Local through `dynamotest.NewTable` (`DYNAMO_ENDPOINT=http://localhost:8000`, `make test-store`); they skip without it, so every task runs them with the variable set.
- Never edit an existing test's assertion to make it pass. If a behaviour change in this plan makes an old assertion wrong, say so in the commit message and the report.
- Load test caps: at most 50 verifications a second, 5 minutes per rate, 200000 requests per run; `--i-know` lifts them. Stage `prod` is always refused.
- Batch reads: chunks of 100 keys; `UnprocessedKeys` retried with backoff.
- `GET /api/owners?ids=`: 1 to 50 ids, otherwise `400 invalid_id`.
- Organisation deletion: 16 concurrent audit updates; `GET /api/tenants` resumes a pending deletion within 2 s.
- Portal and Console AuthGate clients: `rateLimit` burst 1000, perSecond 500.
- Shared HTTP transport for Portal and Console: `MaxIdleConnsPerHost` 16.
- Verify function `MemorySize` 1024; admin and jwks stay 256.
- The gate is `pnpm run check`, plus `make test-store` for store tests.

## Rulings on the spec (recorded before execution)

1. **Sign-in resets (spec §4).** The spec says reset a failure counter only when it is not 0. The `User` passed to `completeSignIn` was read before the second factor, so a skip could leave failures counted during the second-factor step. Ruling: the three writes in `completeSignIn` run concurrently and none is skipped. The two Turnstile counter reads run concurrently as the spec says. Cost if wrong: one write per sign-in.
2. **Last suspension (spec §5).** `lastSuspension` serves both the tenant page and the user search. Ruling: the new item covers both actions: `pk = LASTSUSPEND#<target>`, `sk = <action>` (`tenant-suspend` or `user-suspend`). Cost if wrong: none; it is the same mechanism.
3. **Session guard (spec §4).** `websession.Guard.Limit` takes the loaded account, but the Portal only uses its id, which the session already holds. Ruling: `Limit` changes to `func(ctx context.Context, x Session) error` and runs concurrently with `Load`. A refused account still answers as refused, whatever the limiter said.

## Review Focus

1. A correct verify whose challenge completion fails (already used, expired) must return no token, even though signing ran concurrently. Tests are in Task 6.
2. A rate-limit prefetch started for a key whose client turns out disabled or unknown must not leak a goroutine or change the 401 answer. Tests are in Task 7.
3. `BatchGetItem` returning `UnprocessedKeys` under throttling must still return every item, and must not loop forever on a permanent error. Tests are in Task 1.
4. A resumed organisation deletion that hits its 2 s budget must leave the tenant in a state the next request finishes, with nothing deleted twice. Tests are in Task 11.
5. Ctrl-C or a failure in the middle of the load test must purge the subjects, delete the client and, in the script, restore the verify memory. Tests are in Tasks 3 and 4.

---

### Task 1: Batch read helper and call-counting test client

**Files:**
- Create: `internal/platform/dynamo/batch.go`, `internal/platform/dynamo/batch_test.go`
- Create: `internal/platform/dynamo/dynamotest/count.go`, `internal/platform/dynamo/dynamotest/count_test.go`

**Interfaces:**
- Produces: `func BatchGet(ctx context.Context, c *dynamodb.Client, table string, keys []map[string]types.AttributeValue, projection string) ([]map[string]types.AttributeValue, error)`. It removes duplicate keys, sends chunks of 100 keys, and retries `UnprocessedKeys` up to 8 times with jittered backoff starting at 25 ms, then errors. It uses consistent reads. An empty `projection` reads whole items. The result order is unspecified.
- Produces: `type Counter struct{...}` with `func (c *Counter) Count(op string) int`, `func (c *Counter) Total() int` and `func (c *Counter) Reset()`, plus `func Counting(t *testing.T, base *dynamodb.Client) (*dynamodb.Client, *Counter)`.
  - `Counting` returns a new client built from `base.Options()` with an `APIOptions` middleware. The middleware counts each call by operation name (`middleware.GetOperationName`), for example `"GetItem"`, `"Query"` or `"BatchGetItem"`.

- [ ] **Step 1: Write the failing tests**

In `count_test.go`: `TestCountingCountsByOperation` makes one GetItem and two Query calls on a `NewTable` table through the counting client, then asserts `Count("GetItem")==1`, `Count("Query")==2` and `Total()==3`. After `Reset()`, `Total()==0`.

In `batch_test.go`:
- `TestBatchGetReadsMoreThanOneChunk`: put 250 items, then BatchGet their 250 keys plus 10 keys that do not exist and 5 duplicate keys. Assert 250 items come back, and the counter shows `Count("BatchGetItem")==3`.
- `TestBatchGetRetriesUnprocessedKeys`: use a client whose middleware strips half the response into `UnprocessedKeys` on the first call only. Assert every item comes back and `Count("BatchGetItem")==2`.
- `TestBatchGetGivesUpAfterRetries`: use a middleware that always returns every key as unprocessed. Assert an error mentioning `unprocessed`, and exactly 9 calls.
- `TestBatchGetEmpty`: nil keys returns nil items, no error and 0 calls.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/dynamo/...`
Expected: FAIL, `undefined: BatchGet` and `undefined: Counting`.

- [ ] **Step 3: Implement `Counting` and `BatchGet`**

The fault-injecting middleware in the test is test-only code in `batch_test.go`, added with the same `APIOptions` mechanism at the `Deserialize` step.

- [ ] **Step 4: Run the tests to see them pass**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/dynamo/...`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(dynamo): batch get helper and a call-counting test client`

---

### Task 2: Shared test API client

**Files:**
- Create: `internal/testapi/testapi.go`, `internal/testapi/testapi_test.go`
- Modify: `cmd/smoke/main.go` (it uses `testapi` instead of its own `api` type and `randHex`)

**Interfaces:**
- Produces: `type Client struct{ Base string; Local bool; HTTP *http.Client }` and `func New(base string, timeout time.Duration) (*Client, error)`. The `Local` and role-prefix mapping is smoke's `url` method, unchanged.
  - `New` builds its own transport from `http.DefaultTransport.(*http.Transport).Clone()`, with `MaxIdleConnsPerHost = 256`.
- Produces: `func (c *Client) Do(ctx context.Context, method, path, key string, body any) (status int, raw []byte, err error)`. It returns a transport error only, never an error for a status. The body is read up to 1 MiB.
- Produces: `func (c *Client) Call(ctx context.Context, method, path, key string, body any, want int, out any) error`. This is smoke's `call` with a context added; the error text is unchanged.
- Produces: `func RandHex(n int) string`.

- [ ] **Step 1: Write the failing tests**

Use an `httptest.Server`:
- `TestDoReturnsStatusWithoutError`: a 429 answer gives `status==429` and `err==nil`.
- `TestCallRejectsWrongStatus`: a 400 when 200 is wanted gives an error containing `status 400, want 200`.
- `TestLocalPrefixes`: with base `http://localhost:1`, `/api/clients` maps to `/admin/api/clients`, `/api/owners?ids=a` to `/admin/api/owners?ids=a`, `/.well-known/jwks.json` to `/jwks/...` and `/api/challenges` to `/verify/api/challenges`.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/testapi/`
Expected: FAIL, the package does not exist.

- [ ] **Step 3: Implement `testapi` and switch `cmd/smoke` to it**

The smoke run's behaviour and output lines stay the same.

- [ ] **Step 4: Run the tests and build smoke**

Run: `go test ./internal/testapi/ && go build ./cmd/smoke`
Expected: PASS, and the build succeeds.

- [ ] **Step 5: Commit**

`refactor(smoke): share the test API client in internal/testapi`

---

### Task 3: `cmd/loadtest`

**Files:**
- Create: `cmd/loadtest/main.go`, `cmd/loadtest/stats.go`, `cmd/loadtest/pool.go`, `cmd/loadtest/drive.go`
- Create: `cmd/loadtest/stats_test.go`, `cmd/loadtest/pool_test.go`, `cmd/loadtest/drive_test.go`

**Interfaces:**
- Consumes: `testapi.Client`, `testapi.RandHex` (Task 2).
- **Flags:**

  | Flag | Default |
  |---|---|
  | `-base-url` | (required) |
  | `-rates` | `5,10,20` |
  | `-step` | `3m` |
  | `-ramp` | (off) |
  | `-subjects` | `200` |
  | `-out` | `loadtest.json` |
  | `-cleanup` | (off) |
  | `-max-rate` | `50` |
  | `-max-step` | `5m` |
  | `-max-requests` | `200000` |

  - `$ADMIN_KEY` is required.
  - The three `-max-*` flags are the caps. The script passes higher values only with `--i-know`. A rate, step or planned request total above a cap exits 2 before anything is created.
- **Kinds and mix:**

  | Kind | Share |
  |---|---|
  | `pin_ok` | 75 |
  | `pin_wrong` | 5 |
  | `passkey` | 12 |
  | `recovery` | 3 |
  | `factors` | 5 |

- **Recorded routes:** `begin` (`POST /api/challenges`), `verify` (`POST /api/challenges/{id}/verify`) and `factors` (`GET /api/factors/{subjectId}`).
- **Expected statuses:**

  | Route | Expected |
  |---|---|
  | `begin` | 201 |
  | `verify` for `pin_wrong` | 400 `verification_failed` |
  | `verify` for every other kind | 200 |
  | `factors` | 200 |

  Any other status counts as `unexpected`, with 429 and 5xx also counted on their own.
- **Produces:**
  - `type Sample struct{ Kind, Route string; Status int; Dur time.Duration; Expected bool }`
  - `type Summary struct{ Kind, Route string; Count, P50, P95, P99, Max int64 /*ms*/; Status4xx, Status429, Status5xx, Unexpected, Dropped int }`
  - `func Summarise(samples []Sample, dropped map[string]int) []Summary`, with nearest-rank percentiles over durations in ms, grouped by Kind and Route and sorted by Kind then Route.
- **Produces:** `type Pool struct{...}`:
  - `func NewPool(subjects []Subject, rnd *rand.Rand) *Pool`
  - `func (p *Pool) Take(kind string) (Subject, bool)` picks a random free subject eligible for the kind, with up to 3 tries; false means dropped.
  - `func (p *Pool) Put(s Subject)`.
  - Eligibility: `passkey` needs `HasPasskey`; `recovery` needs `RecoveryLeft > 0`; every other kind takes any subject.
  - A subject is never handed out twice at once.
- **Produces:** `type Subject struct{ ID string; PIN string; HasPasskey bool; Cred *virtualwebauthn.Credential; Codes []string; RecoveryLeft int }`. Codes are spent from the front.
- **Run flow:**
  1. **Set up.**
     - Create client `loadtest-<unix>` with rpId `loadtest.local` and origin `https://loadtest.local`.
     - PATCH `rateLimit {burst:10000, perSecond:5000}` and `pinPolicy {maxAttempts:10}`.
  2. **Seed**, at most 8 at a time.
     - Subjects are `lt-<RandHex(6)>`, each with a random 6-digit PIN.
     - Subjects with index `i%10 < 3` get a passkey, enrolled the way smoke does it.
     - Subjects with `3 <= i%10 < 6` get recovery codes.
  3. **Fixed rates.** For each rate, start one verification every `1/rate` seconds for `-step`, from a `time.Ticker`. Every start runs in its own goroutine and never waits for an earlier one. The kind is drawn by weight.
     - A recovery subject left with fewer than 2 codes is regenerated after its verification, before `Put`. That call is not sampled.
  4. **Ramp**, with `-ramp`: start at the last fixed rate plus 5 and add 5 a second each minute. Stop at the first minute where `(5xx+429)/count > 0.05`, or the verify p99 is over 5000 ms, or the rate would pass `-max-rate`.
  5. **Report.** Print a table per rate to stdout and write the JSON `{"runs":[{"rate":N,"summaries":[...]}]}` to `-out`.
  6. **Clean up**, in a `defer` that runs on every return path and on SIGINT/SIGTERM (`signal.NotifyContext`).
     - For each subject, call the admin `DELETE /api/clients/{id}/subjects/{s}`, then `DELETE /api/clients/{id}`.
     - Cleanup uses its own 2-minute context, so a cancelled run still cleans up.
- **`-cleanup` alone:** list `GET /api/clients` through every cursor, and for each client whose name starts with `loadtest-`, DELETE it. Print the count deleted.
- The client key is held in memory only. It never appears in output, `-out` or errors; error bodies are printed as smoke prints them.

- [ ] **Step 1: Write the failing tests**

- `TestSummarisePercentiles`: durations of 1 to 100 ms for one kind and route give `P50==50`, `P95==95`, `P99==99` and `Max==100`. A 503 sample increments `Status5xx` and `Unexpected`.
- `TestPoolNeverHandsOutABusySubject`: 50 goroutines take and put 1000 times from a pool of 5. A shared map asserts that no subject is held twice at once.
- `TestPoolEligibility`: `Take("passkey")` returns false when no subject has a passkey. `Take("recovery")` skips a subject with `RecoveryLeft==0`.
- `TestCapsRefuseBeforeCreating`: run the driver with `-rates 60` against an `httptest.Server` that fails the test on any request. Assert exit code 2 and zero requests.
- `TestCleanupRunsOnCancel`: run the driver against a fake server that answers create, patch and enroll, then cancel the context during the first rate. Assert the server saw one subject DELETE per seeded subject and one client DELETE.
- `TestCleanupModeDeletesOnlyLoadtestClients`: the fake list returns `loadtest-1`, `smoke` and `loadtest-2` across two pages. Assert DELETE for the two `loadtest-` ids only.

`drive.go` takes its HTTP client and clock as parameters, so these tests need no AWS.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./cmd/loadtest/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement `stats.go`, `pool.go`, `drive.go` and `main.go`**

- [ ] **Step 4: Run the tests, then do a local end-to-end run**

Run: `go test ./cmd/loadtest/`
Expected: PASS.

Then start a dev AuthGate as in `docs/reference/development.md` (`ROLE=dev ... ADMIN_KEY=dev-admin PORT=8080`) and run:

`ADMIN_KEY=dev-admin go run ./cmd/loadtest -base-url http://localhost:8080 -rates 2 -step 20s -subjects 20`

Expected: a table with `pin_ok`, `pin_wrong`, `passkey`, `recovery` and `factors` rows, zero `Unexpected`, and the last lines `ok subjects purged` and `ok client deleted`. Stop the dev server by the PID from `ss -ltnp 'sport = :8080'`, never with `pkill -f`.

- [ ] **Step 5: Commit**

`feat(loadtest): open-model load generator for the verification flow`

---

### Task 4: `scripts/perf/loadtest.sh` and the argon2 benchmark

**Files:**
- Create: `scripts/perf/loadtest.sh`, `scripts/perf/test/loadtest.sh`
- Create: `internal/auth/pin/pin_bench_test.go`
- Modify: `package.json`: add `scripts/perf/*.sh scripts/perf/test/*.sh` to `lint`, and `bash scripts/perf/test/loadtest.sh` to `test`.

**Interfaces:**
- Consumes: `cmd/loadtest` flags (Task 3); `scripts/setup-and-deploy/lib.sh` (`REGION`, `STACK`, `PARAM_PREFIX`, `STAGE`, `die`), sourced as `04-smoke.sh` sources it.
- **Usage:** `loadtest.sh [--memory 256,1024,1769] [--i-know] [-- <extra cmd/loadtest flags>]`
- **Flow:**
  1. Refuse stage `prod` with `die "loadtest refuses stage prod"` before any `aws` call.
  2. Read `BaseUrl` from the stack outputs and `$PARAM_PREFIX/admin-key` from SSM, as `04-smoke.sh` does. Export `ADMIN_KEY` for the child only and never echo it.
  3. Print:
     - the plan: rates, step, memory values;
     - the estimate, at 0.000025 USD per verification, with the planned verification count and the total rounded up to 0.01 USD;
     - the prompt `Type "loadtest <stage>" to run:`.
  4. Anything other than the exact confirmation exits 1 with `no change`.
  5. **Memory sweep:**
     - Read the current `MemorySize` of `auth-gate-<stage>-verify` with `aws lambda get-function-configuration`.
     - Install `trap restore EXIT INT TERM`. `restore` sets the original value back and waits for `aws lambda wait function-updated-v2`.
     - For each value: `update-function-configuration --memory-size <v>`, then `wait function-updated-v2`, then run `go run ./cmd/loadtest ... -out <scratch>/loadtest-<v>.json`.
     - Without `--memory`, run once and change nothing.
  6. **Server-side numbers.** After each memory value:
     - Start one Logs Insights query on `/aws/lambda/auth-gate-<stage>-verify` over that value's window and print its results. The query is `filter @type="REPORT" | stats pct(@duration,50) as p50, pct(@duration,95) as p95, pct(@duration,99) as p99, count(@initDuration) as coldStarts`.
     - Run a second query over the access line: `filter ispresent(route) | stats pct(ms,50), pct(ms,95), pct(ms,99), count(*) by route`.
     - Read `ConcurrentExecutions` (max) and `Throttles` (sum) for the function with `aws cloudwatch get-metric-statistics`.
- `--i-know` passes `-max-rate 1000 -max-step 60m -max-requests 10000000` to `cmd/loadtest`.
- **Benchmark:** `BenchmarkHash` runs `pin.Hash` (or the package's hashing entry point at `Current` params) with `b.ReportAllocs()`.

- [ ] **Step 1: Write the failing shell tests**

`scripts/perf/test/loadtest.sh` follows `scripts/waf/test/switch.sh`: a stubbed `aws` on `PATH` that logs its argv, and a stubbed `go` that logs its argv and exits with `$GO_EXIT`.
- `prod_refused`: `STAGE=prod` exits non-zero, prints `refuses stage prod`, and the aws log is empty.
- `no_confirmation_no_change`: stdin `nope` exits 1, prints `no change`, and the log has no `update-function-configuration` and no `go` call.
- `memory_restored_on_failure`: `--memory 1024`, stdin `loadtest stg`, `GO_EXIT=1`, and a stubbed current memory of 256. The log shows `--memory-size 1024` and then `--memory-size 256`.
- `key_never_printed`: the stub SSM returns `sekret-admin`; the script's stdout and stderr do not contain it.
- `i_know_lifts_caps`: with `--i-know`, the go argv contains `-max-rate 1000`.

- [ ] **Step 2: Run them to see them fail**

Run: `bash scripts/perf/test/loadtest.sh`
Expected: FAIL, the script does not exist.

- [ ] **Step 3: Implement the script and the benchmark**

- [ ] **Step 4: Run the tests, lint and the benchmark**

Run:

```
bash scripts/perf/test/loadtest.sh
pnpm run lint
go test -run x -bench Hash ./internal/auth/pin/
go test -tags purego -run x -bench Hash ./internal/auth/pin/
```

Expected: the tests pass, lint is clean, and both benchmarks print ns/op. Record both numbers in the task report; Task 16 puts them in the docs.

- [ ] **Step 5: Commit**

`feat(perf): guarded stg load test script with a memory sweep, and an argon2 benchmark`

---

### Task 5: One Query per subject partition

**Files:**
- Modify: `internal/auth/factor/factor.go`, `internal/auth/factor/store.go`
- Modify: `internal/auth/service/service.go` (`ListFactors`, the recovery case of `BeginChallenge`, `VerifyRecoveryCode`)
- Test: `internal/auth/factor/factor_test.go`, `internal/auth/service/service_test.go`

**Interfaces:**
- Consumes: `dynamotest.Counting` (Task 1).
- Produces, on the `Store` interface:
  - `type SubjectFactors struct{ HasPIN bool; Credentials []Credential; Recovery RecoveryState }`
  - `Subject(ctx context.Context, clientID, subjectID string) (SubjectFactors, error)`.
  - It runs one paged Query of `pk = S#<clientId>#<subjectId>` and sorts the items by `sk`:
    - `PIN` sets `HasPIN`;
    - `WA#` is decoded with `credFromItem`;
    - `RC#` is counted;
    - `RCMETA` gives `FailedCount` and `LockedUntil`.
  - `Credentials` is never nil.
- Changed: `RecoveryState` becomes one paged Query with `begins_with(sk, "RC")`, projecting `sk, failedCount, lockedUntil`. It counts `RC#` items and reads `RCMETA` from the same pages.
- `CountRecoveryCodes` keeps its behaviour. `ListFactors` calls `Subject` only.
- `VerifyRecoveryCode` no longer re-reads state after use. `left` is `st.Left - 1`, and the old re-read block and its comment go.

- [ ] **Step 1: Write the failing tests**

- `TestSubjectReadsWholePartitionInOneQuery`: a subject with a PIN, 2 passkeys and 10 codes, of which one is used and one wrong attempt is recorded. `Subject` returns `HasPIN`, 2 credentials, `Left==9` and `FailedCount==1`, and the counter shows `Total()==1`.
- `TestSubjectEmpty`: an unknown subject gives `HasPIN==false`, an empty non-nil `Credentials` and `Left==0`, with no error.
- `TestRecoveryStateOneQuery`: `RecoveryState` on a locked set returns `Left` and `LockedUntil`, with `Count("Query")==1` and `Count("GetItem")==0`.
- In `service_test.go`:
  - `TestListFactorsOneCall`: counter `Total()==1` for `ListFactors`.
  - `TestVerifyRecoveryCodeReadsStateOnce`: counter `Count("Query")==1` during `VerifyRecoveryCode`, and `left==9` after the first use of a fresh set.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/factor/ ./internal/auth/service/`
Expected: FAIL, `Subject` is undefined and the counts are too high.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the auth packages**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/...`
Expected: PASS, including every existing recovery-code test.

- [ ] **Step 5: Commit**

`perf(auth): read a subject's factors and recovery state with one query`

---

### Task 6: Concurrent tail on a successful verify

**Files:**
- Modify: `internal/auth/service/service.go` (`VerifyPIN`, `VerifyWebAuthn`, `VerifyRecoveryCode`), `go.mod` (`golang.org/x/sync` direct)
- Test: `internal/auth/service/service_test.go`

**Interfaces:**
- Produces, unexported: `func (s *Service) finish(ctx context.Context, c client.Client, ch challenge.Challenge, now time.Time, side func(context.Context) error, sideName string) (Token, error)`.
  - It runs three things concurrently: `s.Challenges.Complete`, `side` (when it is not nil), and `s.issue`.
  - If `Complete` failed, it returns the `Complete` error and drops the token.
  - Otherwise, if `issue` failed, it returns that error.
  - A `side` error is logged as `slog.Error(sideName, "client", c.ID, "err", err)` and never fails the call.
  - `side` gets a context detached from cancellation (`context.WithoutCancel`), so a fast return does not cut it.
- **PIN:** `side` is `ResetPINFailures`, nil when `rec.FailedCount == 0 && rec.LockedUntil == nil`.
- **Passkey:** `side` is `UpdateCredentialUse`, always.
- **Recovery code:**
  - `UseRecoveryCode` still runs before `finish`; the code is spent first, as today.
  - `side` is `ResetRecoveryFailures`, nil when `st.FailedCount == 0 && st.LockedUntil == nil`.

- [ ] **Step 1: Write the failing tests**

- `TestVerifyPINOneTokenUnderRace`: two goroutines verify the same challenge with the right PIN. Exactly one gets a token; the other gets an error that is not a token. Repeat the same test for the passkey and the recovery code, using the existing test helpers for enrollment.
- `TestVerifyPINNoTokenWhenCompleteFails`: complete the challenge directly through `Challenges.Complete`, then call `VerifyPIN`. Expect an error and an empty `Token.Token`.
- `TestVerifyPINSkipsResetWhenClean`: verify one subject with no failures and another whose last PIN attempt failed once. The clean verify makes exactly one `UpdateItem` fewer than the other (the reset).
- `TestVerifyPINResetsAfterFailure`: one wrong PIN, then a right PIN; the stored `FailedCount` is 0.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/service/ -run 'Race|Complete|Reset'`
Expected: `SkipsResetWhenClean` FAILS (3 updates); the race tests may already pass and stay as guards.

- [ ] **Step 3: Implement `finish` and use it in the three verifies**

- [ ] **Step 4: Run the auth packages**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test -race ./internal/auth/...`
Expected: PASS, and the race detector is clean.

- [ ] **Step 5: Commit**

`perf(auth): complete, reset and sign concurrently after a correct factor`

---

### Task 7: Prefetch the rate-limit bucket

**Files:**
- Modify: `internal/platform/ratelimit/ratelimit.go`, `internal/auth/client/client.go`, `internal/auth/handler/limit.go`, `internal/auth/handler/verify.go`
- Test: `internal/platform/ratelimit/ratelimit_test.go`, `internal/auth/handler/handler_test.go`

**Interfaces:**
- Produces in `ratelimit`:
  - `type Pending struct{...}` (one buffered result; safe when nobody waits)
  - `func (l *Limiter) Prefetch(ctx context.Context, key string) *Pending`, which starts one goroutine doing the existing consistent `read`;
  - `func WithPending(ctx context.Context, p *Pending) context.Context` and `func PendingFrom(ctx context.Context) *Pending`;
  - `func (l *Limiter) AllowPrefetched(ctx context.Context, key string, s Settings, p *Pending) Decision`. It is `Allow` with the first read taken from `p`; a nil `p` behaves exactly as `Allow`. `Allow` and `AllowPrefetched` share one unexported body.
- Produces in `client`: `func (s *Service) KeyFuncWith(onID func(ctx context.Context, clientID string) context.Context) httpx.KeyFunc`.
  - `onID` is called right after `GetKey` resolves a live, unexpired key, before the client item is read.
  - The returned context carries on. `KeyFunc()` is `KeyFuncWith(nil)`.
- The verify handler wires `clients.KeyFuncWith(func(ctx, id) { return ratelimit.WithPending(ctx, limiter.Prefetch(ctx, id)) })`, and `limitClient` calls `AllowPrefetched(..., ratelimit.PendingFrom(r.Context()))`.

- [ ] **Step 1: Write the failing tests**

- `TestAllowPrefetchedMatchesAllow`: run the existing burst-and-refill scenario of `ratelimit_test.go` through `AllowPrefetched` with a fresh `Prefetch` per call. It gives the same decisions as `Allow`, and the counter shows the same `GetItem` count per call (1).
- `TestAllowPrefetchedNilIsAllow`: a nil `Pending` behaves as `Allow`.
- `TestVerifyRoleReadsBucketOncePerRequest`: in `handler_test.go`, one `GET /api/factors/{s}` through the counting client reads the bucket once. `Count("GetItem")` equals key + client + bucket + the factors query's zero GetItems, which is 3.
- `TestDisabledClientStill401WithPrefetch`: a disabled client's key answers 401 with body `{"error":"unauthorized"}`. `goleak`-style check without the dependency: the number of goroutines after 50 such requests and a 100 ms settle is at most the number before + 2.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/ratelimit/ ./internal/auth/handler/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the packages, including the concurrency tests**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test -race ./internal/platform/ratelimit/ ./internal/auth/...`
Expected: PASS, including `TestConcurrentCallersNeverExceedBurst`.

- [ ] **Step 5: Commit**

`perf(auth): read the client and its rate-limit bucket concurrently`

---

### Task 8: Batch owner read at AuthGate

**Files:**
- Modify: `internal/auth/client/store.go` (`GetOwners`), `internal/auth/client/client.go` (`Service.GetOwners`), `internal/auth/handler/admin.go`, `internal/platform/authgate/client.go` (`GetOwners`)
- Modify: `infra/template.yaml` (Admin role gains `dynamodb:BatchGetItem`), `infra/role-boundary.json` (gains `dynamodb:BatchGetItem`)
- Create: `bruno/02-clients/` request `owners-batch-unauthorized.yml` (or the folder the existing owner requests live in)
- Modify: `docs/reference/api.md`
- Test: `internal/auth/client/store_test.go` or its existing test file, `internal/auth/handler/handler_test.go`, `internal/platform/authgate/client_test.go`

**Interfaces:**
- Consumes: `dynamo.BatchGet` (Task 1).
- Produces:
  - `Store.GetOwners(ctx context.Context, tenantIDs []string) (map[string]Owner, error)`; a missing owner is absent from the map;
  - `Service.GetOwners(ctx, ids []string) ([]Owner, error)`, which validates every id with `id.Validate` and requires `1 <= len(ids) <= 50`, else `ErrInvalid`.
- Route: `GET /api/owners` with query `ids=<id>,<id>`.
  - An invalid query answers `400 {"error":"invalid_id"}`.
  - Success answers `200 {"owners":[<owner view>...]}`, in the same view `getOwner` writes, ordered as the ids were given.
- Produces in `platform/authgate`: `func (c *Client) GetOwners(ctx context.Context, tenantIDs []string) (json.RawMessage, error)`, which calls `GET /api/owners?ids=` with the admin key.

- [ ] **Step 1: Write the failing tests**

- **Handler:**
  - 3 owners, of which one does not exist, answers 2 owners in order, with `Count("BatchGetItem")==1` and `Count("GetItem")==0` for the owner reads.
  - 0 ids, 51 ids and `ids=nope` each answer `400 invalid_id`.
  - Without the admin key the answer is `401`.
- **authgate client:** the request path is `/api/owners?ids=a,b` and the header carries the admin key.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/... ./internal/platform/authgate/`
Expected: FAIL.

- [ ] **Step 3: Implement, add the IAM action, the Bruno request and the api.md section**

- **Bruno request:** `GET {{baseUrl}}/api/owners?ids=01J0000000000000000000000A` without a key expects 401.
- **api.md:** document the route, the limits and the 400.

- [ ] **Step 4: Run tests and template checks**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/... ./internal/platform/authgate/ && sam validate --lint -t infra/template.yaml`
Expected: PASS, and the template is valid.

- [ ] **Step 5: Commit**

`feat(auth): batch owner read for the Console`

---

### Task 9: Verify memory, build tag and SSM at cold start

**Files:**
- Modify: `infra/template.yaml` (`Verify` gets `MemorySize: 1024`; Globals stay 256)
- Modify: `scripts/setup-and-deploy/02-build.sh`, `Makefile` lines 43 and 55: add `-tags lambda.norpc` to the three Lambda builds
- Modify: `internal/platform/ssmx/ssmx.go`; `cmd/auth-gate/main.go`, `cmd/portal/main.go`, `cmd/console/main.go`
- Test: `internal/platform/ssmx/ssmx_test.go`

**Interfaces:**
- Produces:
  - `type Reader struct{...}`, built by `func NewReader(cfg aws.Config) *Reader`, holding one SSM client;
  - `func (r *Reader) GetAll(ctx context.Context, names ...string) ([]string, error)`, which reads every name concurrently with `GetParameter` and decryption, and returns values in the order given;
  - any failure or empty value is an error naming the parameter, never its value.
- `GetSecureString` stays as a wrapper over a one-off `Reader`.
- Each `main` collects its parameters for the role or mode and reads them with one `GetAll` call. `mustSecret` becomes `mustSecrets(ctx, r, names...) []string`, and stays fatal on error.
- The Console's lazy per-key read at `cmd/console/main.go:154` is unchanged.

- [ ] **Step 1: Write the failing test**

`TestGetAllConcurrentAndOrdered` uses an SSM client pointed at an `httptest.Server`: set `BaseEndpoint` and static credentials through `ssm.Options`, and have the server answer `GetParameter` after 100 ms per call. Three names return in order in under 250 ms. A server answering `ParameterNotFound` for one name gives an error containing that name.

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/platform/ssmx/`
Expected: FAIL.

- [ ] **Step 3: Implement, then update the three mains, the template and the build commands**

- [ ] **Step 4: Run builds and checks**

Run:

```
go test ./internal/platform/ssmx/
make check
bash scripts/setup-and-deploy/02-build.sh
sam validate --lint -t infra/template.yaml
```

Expected: PASS, and `bin/bootstrap` is built.

- [ ] **Step 5: Commit**

`perf(infra): verify gets 1024 MB, Lambda builds drop the RPC shim, SSM reads at cold start run concurrently`

---

### Task 10: Portal batch reads

**Files:**
- Modify: `internal/portal/store.go` (`GetTenants`, `GetUsers`), `internal/portal/operator_store.go`, `internal/portal/operator.go`, `internal/portal/orgs_store.go` (`ListMembers`), `internal/portal/tenants.go`
- Modify: `infra/portal.yaml` (Portal role gains `dynamodb:BatchGetItem`)
- Test: `internal/portal/operator_test.go` (or the existing operator test file), `internal/portal/orgs_test.go`, `internal/portal/tenants_test.go`

**Interfaces:**
- Consumes: `dynamo.BatchGet`, `dynamotest.Counting` (Task 1).
- Produces:
  - `func (st *Store) GetTenants(ctx context.Context, ids []string) (map[string]Tenant, error)`
  - `func (st *Store) GetUsers(ctx context.Context, ids []string) (map[string]User, error)`.
  - Both decode with the same code as `GetTenant` and `GetUser`; extract `decodeTenant(it item) (Tenant, error)` from `GetTenant`.
  - A missing item is absent. A user past its ttl is absent, as in `GetUser`.
- `ListTenants` (operator):
  - one Query plus `GetTenants`, keeping the newest-first order of the index;
  - `operatorTenants` builds the views with one `GetUsers` over the de-duplicated `CreatedBy` values;
  - `operatorTenantView` takes the creator from that map.
- `ListMembers`, `listTenants` and `writeOperatorUser` use `GetUsers` and `GetTenants`.
- `writeOperatorUser` runs `AuthGate.Factors` concurrently with `ListMemberships` followed by `GetTenants`, keeping today's rule that a factors failure only drops `factorCount`.

- [ ] **Step 1: Write the failing tests**

- `TestOperatorTenantsThreeCalls`: 50 tenants created by 10 users. `GET /api/operator/tenants` makes `Total()==3` on the Portal table: one Query and two BatchGetItem. Every row has its creator's email.
- `TestListMembersOneBatch`: an org with 5 members makes one Query and one BatchGetItem. Order and fields are unchanged.
- `TestListTenantsOneBatch`: a user in 4 workspaces makes one Query and one BatchGetItem; output order unchanged.
- `TestOperatorUserViewBatchesTenants`: a user in 3 workspaces makes one BatchGetItem, and the AuthGate failure case still answers without `factorCount`.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/portal/ -run 'ThreeCalls|OneBatch|BatchesTenants'`
Expected: FAIL.

- [ ] **Step 3: Implement, and add the IAM action to `infra/portal.yaml`**

- [ ] **Step 4: Run the Portal package and template validation**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/portal/... && sam validate --lint -t infra/portal.yaml`
Expected: PASS.

- [ ] **Step 5: Commit**

`perf(portal): batch tenant and user reads in lists`

---

### Task 11: Organisation deletion that always finishes

**Files:**
- Modify: `internal/portal/orgs_store.go` (`FinishDeletion`), `internal/portal/tenants.go`
- Test: `internal/portal/orgdelete_test.go` (or the existing deletion test file)

**Interfaces:**
- `FinishDeletion`, signature unchanged:
  - the audit Query projects `pk, sk, ttl`;
  - an entry whose `ttl` is present and `<= until` is skipped without a write;
  - the remaining `expireBy` calls run through an errgroup limited to 16;
  - the first error stops the run and is returned;
  - the comment about one UpdateItem per entry is replaced with the new rule.
- `listTenants` calls `finishOrgDeletion` with `context.WithTimeout(r.Context(), 2*time.Second)`. A deadline error is logged with the existing warning and the row is skipped, as today.
- New constant: `resumeDeletionBudget = 2 * time.Second`.

- [ ] **Step 1: Write the failing tests**

- `TestFinishDeletion5000Entries`: seed 5000 `AUDIT#` items for one org through `BatchWriteItem` in the test. `FinishDeletion` returns nil and every entry has `ttl <= until`. A second call with the same `now` makes at most 5 `UpdateItem` calls in total: the release and the tenant item, a fixed number that does not grow with the 5000 entries.
- `TestResumeWithinBudgetThenFinish`: seed 5000 entries and mark the org `deletingAt`. Call `GET /api/tenants` with a 1 ms budget (make the budget a field on `App` defaulting to the constant, for the test) and assert the response is 200 without the org. Then call `finishOrgDeletion` with a background context and assert it completes, with the membership gone.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/portal/ -run 'FinishDeletion5000|ResumeWithinBudget'`
Expected: FAIL. The second run rewrites entries, and the budget field does not exist.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the Portal package with the race detector**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test -race ./internal/portal/...`
Expected: PASS.

- [ ] **Step 5: Commit**

`fix(portal): organisation deletion skips handled audit entries and resumes within a budget`

---

### Task 12: Concurrent independent reads in the Portal

**Files:**
- Modify: `internal/platform/websession/guard.go` (`Limit` signature and concurrency), `internal/portal/session.go`, `internal/portal/member.go`, `internal/portal/me.go`, `internal/portal/auth.go` (`turnstileRequired`, `completeSignIn`)
- Test: `internal/platform/websession/guard_test.go`, plus the Portal tests for each of the changed paths

**Interfaces:**
- **`websession.Guard.Limit`** becomes `func(ctx context.Context, x Session) error` (ruling 3).
  - `Middleware` starts `Limit` concurrently with `Load` after the session read and expiry check.
  - It waits for both, then decides in this order:
    1. a `Load` error is written as an error;
    2. `!ok` or a wrong epoch is rejected;
    3. a `Limit` error is written as an error;
    4. otherwise the request goes through as today.
  - The Portal's hook spends `x.Extra["userId"]`.
- **`memberAny`:** `GetMembership` and `GetTenant` run concurrently. The error precedence is unchanged: not a member is 404 first, then tenant missing or deleting is 404, then other errors.
- **`me`:** `AuthGate.Factors` and `Store.CountRecoveryCodes` run concurrently; each error maps exactly as today.
- **`turnstileRequired`:** both `FailCount` reads run concurrently; it is true if either is `>= turnstileAfter`.
- **`completeSignIn`:** `ResetLoginFailures`, `ClearFail` and `SetLastSignIn` run concurrently (ruling 1). The first error of the first two is returned. A `SetLastSignIn` error stays a warning.

- [ ] **Step 1: Write the failing tests**

- `TestGuardRefusedAccountWinsOverLimit`: a `Load` that returns `!ok` and a `Limit` that returns a 429 error lead to a rejection (the cookie is cleared), not a 429.
- `TestGuardLimitAndLoadOverlap`: `Load` and `Limit` each sleep 50 ms; a request takes under 90 ms.
- `TestMemberGuardPrecedence`: a non-member of a deleted tenant gets 404, and the counter shows both reads were issued.
- `TestCompleteSignInWritesConcurrently`: three stubbed store calls, each sleeping 30 ms, finish in under 75 ms. A `ResetLoginFailures` error is returned.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/platform/websession/ ./internal/portal/`
Expected: FAIL. The signature changes and the timings are over budget.

- [ ] **Step 3: Implement**

Timing tests use injected sleeps in stubs or hooks, never DynamoDB latency. Where a store call cannot be stubbed, use a function field on `App` defaulting to the real method, as Task 11 does for the budget.

- [ ] **Step 4: Run with the race detector**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test -race ./internal/platform/websession/ ./internal/portal/... ./internal/console/...`
Expected: PASS. The Console also uses `websession` and must still compile and pass.

- [ ] **Step 5: Commit**

`perf(portal): run independent reads concurrently on every workspace request`

---

### Task 13: Console tenant pages and shared transport

**Files:**
- Modify: `internal/console/audit.go` (`PutAudit` writes the last-suspension item; `Store.LastSuspension`), `internal/console/operator.go` (`getTenant`, `findUser`, `listTenants`, remove `lastSuspension`'s audit search and `suspensionPages`)
- Modify: `internal/platform/authgate/client.go`: add `func NewHTTPClient() *http.Client`, with timeout `authgate.Timeout` and a transport cloned from `http.DefaultTransport` with `MaxIdleConnsPerHost = 16`
- Modify: `cmd/portal/main.go:48`, `cmd/console/main.go:74,161` to use `authgate.NewHTTPClient()`
- Test: `internal/console/operator_test.go`, `internal/console/audit_test.go`, `internal/platform/authgate/client_test.go`

**Interfaces:**
- Consumes: `authgate.Client.GetOwners` (Task 8).
- **`Store.PutAudit`:** when `e.Action` is `tenant-suspend` or `user-suspend` and `e.Result` is `success` or `partial`, it writes the audit item and the item below in one `dynamo.TransactWrite` (ruling 2). Otherwise it writes the audit item alone, with one PutItem as today.
  - The item is `pk=LASTSUSPEND#<target>`, `sk=<action>`, with `reason`, `username` and `at`.
- **`Store.LastSuspension`:** `func (st *Store) LastSuspension(ctx context.Context, action, target string) (*suspensionView, error)` does one GetItem and returns nil when the item is absent.
  - Callers keep today's rule: a read error is logged and the field is left out.
- **`getTenant`:** an errgroup runs `Portal.GetTenant`, `AuthGate.GetOwner`, `AuthGate.ListClientsOwned` and `Store.LastSuspension`.
  - The error mapping per branch is unchanged: a Portal error is `portalError`; an AuthGate error is `webapi.AuthGateError`.
  - When several branches fail, the Portal error wins, as in today's order.
- **`findUser`:** uses `Store.LastSuspension(ctx, "user-suspend", uid)`.
- **`listTenants`:** one `AuthGate.GetOwners` call for the page's valid tenant ids, under the existing `ownerEnrichTimeout`.
  - A failure leaves every row without counts, as today's per-row failure does.
  - `ownerConcurrency` and the semaphore go.

- [ ] **Step 1: Write the failing tests**

- `TestSuspendWritesLastSuspension`: a successful tenant suspend through the HTTP route stores the item. `GET /api/tenants/{tid}` returns `lastSuspension` with the reason. The counter shows one GetItem and no Query on `AUDIT#` for it.
- `TestRefusedSuspendWritesNoLastSuspension`: a suspend refused for a missing reason writes no item.
- `TestTenantPageBranchesOverlap`: the Portal and AuthGate fakes each delay 50 ms; `getTenant` answers in under 120 ms.
- `TestTenantListOneOwnersCall`: with a page of 50 tenants, the AuthGate fake sees exactly one `GET /api/owners?ids=` and no `GET /api/owners/{id}`.
- `TestNewHTTPClientIdleConns`: `NewHTTPClient().Transport.(*http.Transport).MaxIdleConnsPerHost == 16`.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/console/... ./internal/platform/authgate/`
Expected: FAIL.

- [ ] **Step 3: Implement**

Existing Console tests that seed audit entries to produce `lastSuspension` must now go through the suspend route, or call `PutAudit` with a suspension entry, which writes the item. Say so in the commit message; this follows from ruling 2 and is not an assertion change.

- [ ] **Step 4: Run the Console, Portal and platform packages**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test -race ./internal/console/... ./internal/portal/... ./internal/platform/...`
Expected: PASS.

- [ ] **Step 5: Commit**

`perf(console): tenant pages read concurrently, owners in one call, last suspension from one item`

---

### Task 14: Rate limits of the Portal's and the Console's AuthGate clients

**Files:**
- Modify: `scripts/portal/register-client.sh`, `scripts/console/register-client.sh`: the create body gains `"rateLimit":{"burst":1000,"perSecond":500}`
- Modify: their tests, if any exist under `scripts/*/test/`; `scripts/domain/test/register-client.sh` covers the Portal script
- Modify: `docs/reference/deploy.md`: the one-off stg command

**Interfaces:**
- The one-off command for an existing stage, run under the admin profile, reads the two client ids from the `AuthGateClientId` outputs of the Portal stack and the Console stack (the stack names `scripts/console/deploy.sh` uses as `$PORTAL_STACK` and `$STACK`). It then PATCHes `{"rateLimit":{"burst":1000,"perSecond":500}}` with the admin key from SSM, through `curl --data-binary @-`, so the key never appears in argv.
- Write the command as `scripts/perf/raise-app-limits.sh`, with the same `prod`-allowed behaviour as the register scripts (prod needs it too). Its test, `scripts/perf/test/raise-app-limits.sh`, stubs `aws` and `curl` and asserts two PATCH bodies and that the key never reaches argv. Add it to `package.json` `test`.

- [ ] **Step 1: Write the failing shell test**

- [ ] **Step 2: Run it to see it fail**

Run: `bash scripts/perf/test/raise-app-limits.sh`
Expected: FAIL.

- [ ] **Step 3: Implement the script, the register-body change and the deploy.md section**

- [ ] **Step 4: Run lint and the shell tests**

Run: `pnpm run lint && bash scripts/perf/test/raise-app-limits.sh && bash scripts/domain/test/register-client.sh`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(perf): Portal and Console AuthGate clients get 1000 burst and 500 per second`

---

### Task 15: Access line in the verify role

**Files:**
- Create: `internal/auth/handler/access.go`, `internal/auth/handler/access_test.go`
- Modify: `internal/auth/handler/verify.go` (wrap the verify handler outermost, so 401 and 429 answers are logged too)

**Interfaces:**
- Produces: `func accessLog(next http.Handler) http.Handler`. It writes one `slog.Info("access", "route", <pattern>, "status", <code>, "ms", <int64 ms>)` per request. Nothing else is logged: no subject, key, client id, IP, path value or query.
  - `route` is `r.Pattern` from the inner mux, carried out through a small mutable holder in the context, since the outer middleware's `r` has no pattern. An unmatched request logs `route` as `unmatched`.
  - The default `slog` handler on Lambda is JSON (check `cmd/auth-gate/main.go`; if it is text, set a JSON handler there for the Lambda roles only), so Logs Insights reads `route`, `status` and `ms` as fields.

- [ ] **Step 1: Write the failing tests**

- `TestAccessLineFields`: capture `slog` into a buffer with a JSON handler and call `POST /api/challenges/{id}/verify` with a wrong PIN. The line has `route=="POST /api/challenges/{challengeId}/verify"`, `status==400` and a numeric `ms`.
- `TestAccessLineNeverCarriesIdentifiers`: for a factors call on subject `subj-SECRET` with the client key, the captured log contains neither `subj-SECRET`, the key, nor the client id.
- `TestAccessLineOn401`: a missing key logs `status==401` with `route=="unmatched"` or the matched pattern, whichever the wiring gives; assert it is one of the two.

- [ ] **Step 2: Run them to see them fail**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/handler/ -run AccessLine`
Expected: FAIL, `accessLog` is undefined.

- [ ] **Step 3: Implement and wire it into `NewVerify`**

- [ ] **Step 4: Run the handler package**

Run: `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/...`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(auth): one access line per verify-role request`

---

### Task 16: Docs and the gate

**Files:**
- Create: `docs/reference/performance.md`, `docs/memo/performance-pass.md`
- Modify: `README.md` (one line), `docs/reference/console.md` (the last-suspension source), `docs/reference/portal.md` (the deletion budget), `docs/infra/00-overview.md` only if it names a function memory size

**Interfaces:**
- **`performance.md`** has these sections:
  1. "Running the load test": `loadtest.sh` usage, the caps, `--memory`, `-cleanup`, and the cost estimate.
  2. "Results": a table with one row per memory and rate, and columns for begin and verify p50/p95/p99 per factor, 429, 5xx and dropped. The cells are `pending (baseline)` and `pending (after)`, filled by the owner's runs.
  3. "argon2 on arm64 and amd64": the two benchmark numbers from Task 4's report, and the ratio.
  5. "Reading the access line": the Logs Insights query from Task 4.
  4. "Before prod":
     - Lambda concurrent executions quota: from 40 to 1000.
     - KMS request quota for ECC signing.
     - CloudWatch alarms on `Throttles` for each function and on KMS `ThrottlingException`.
     - The raise-app-limits script.
     - `00-deployer.sh` after boundary changes.
- **`performance-pass.md`** is a memo covering:
  - why there is no new index;
  - why the three security promises were kept;
  - why x86 is a benchmark;
  - why the last suspension became an item;
  - why the load test is open-model.

- [ ] **Step 1: Write the docs**

- [ ] **Step 2: Run the full gate**

Run: `pnpm run check && make test-store`
Expected: both pass. Paste the last lines of each into the report.

- [ ] **Step 3: Commit**

`docs: performance pass, load test and prod checklist`

---

## After the branch (the owner's steps, not tasks)

1. **Baseline:** `scripts/perf/loadtest.sh --memory 256,1024,1769 -- -ramp`, against stg while it still runs `main`, under the admin profile.
2. **Before merge:** `scripts/setup-and-deploy/00-deployer.sh` under the admin profile, for the boundary's `BatchGetItem`.
3. **Merge**, then let CI deploy stg. Then run `scripts/perf/raise-app-limits.sh`.
4. **After run:** the same command again. Fill in the Results tables in a docs commit. If verify p99 at 10 per second is still at or above 1 s, bring the three security trade-offs back to the owner.
