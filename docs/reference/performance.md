# Performance

How to measure the verify role, what the last run showed, and what to raise before real traffic.
The reasons behind the choices are in the [memo](../memo/performance-pass.md).

## Running the load test

`scripts/perf/loadtest.sh` runs `cmd/loadtest` against a stage's `BaseUrl`. It is owner-only and
costs money. Stage `prod` is always refused.

```sh
ADMIN_PROFILE=default scripts/perf/loadtest.sh --memory 256,1024,1769 -- -ramp
```

- The load test is open-model: it starts verifications on a clock and does not wait for earlier
  ones. It creates its own client and subjects and removes them on every exit path. The admin key
  is read from SSM and goes to the child process only; nothing secret is printed.
- Default rates are 5, 10 and 20 verifications a second, 3 minutes each (`-rates`, `-step`).
  `-ramp` then adds 5 a second each minute until the server degrades or a cap is reached.
- Caps: at most 50 verifications a second, 5 minutes per rate, and 200000 verifications per run, and the run is repeated for each `--memory` value.
  `--i-know` lifts them. The script refuses `-max-*`, `-base-url`, `-out` and `-cleanup` after `--`.
- `--memory a,b,c` sets the verify function's memory to each size in turn, runs the whole plan
  for each, prints the Lambda duration and the access line numbers for that window, and restores
  the original size on every exit path. If the restore fails, the script prints the
  `update-function-configuration` command to run by hand.
- The script prints a plan and an estimate (0.00005 USD per verification, per memory value) and
  asks for a typed confirmation before it starts. With `-ramp` the estimate counts the fixed
  rates only; the ramp adds more, bounded by the verification cap.
- A run killed hard can leave a client named `loadtest-*`. Remove it with
  `ADMIN_KEY=... go run ./cmd/loadtest -base-url <url> -cleanup`.

## Results

Filled from the owner's runs against stg. `pending` means not run yet. Each latency cell reads
`p50 / p95 / p99` in milliseconds; 429, 5xx and Dropped are counts.

| Memory | Rate | Begin PIN | Begin passkey | Verify PIN | Verify passkey | 429 | 5xx | Dropped |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 MB | 5/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 256 MB | 10/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 256 MB | 20/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1024 MB | 5/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1024 MB | 10/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1024 MB | 20/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1769 MB | 5/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1769 MB | 10/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |
| 1769 MB | 20/s | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) | pending (baseline) |

After the performance pass (verify at 1024 MB, the code changes deployed):

| Memory | Rate | Begin PIN | Begin passkey | Verify PIN | Verify passkey | 429 | 5xx | Dropped |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1024 MB | 5/s | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) |
| 1024 MB | 10/s | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) |
| 1024 MB | 20/s | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) | pending (after) |

## argon2 on arm64 and amd64

`go test -run x -bench Hash ./internal/auth/pin/` hashes one PIN at the current parameters. Lambda
runs arm64, and Go's `argon2` has an assembly path on amd64 only, so the arm64 build runs the
portable code. `-tags purego` forces that code on x86, which gives a comparable number
([memo](../memo/performance-pass.md#why-x86-is-only-a-benchmark)).

| Build (amd64, 12 threads) | Time per hash | Memory per hash |
| --- | --- | --- |
| assembly | 137.0 ms | 64 MiB |
| `purego` | 234.8 ms | 64 MiB |

The `purego` build is 1.71 times slower. Treat the arm64 cost of a PIN check as the `purego`
number or worse, and let the stg run decide.

## Reading the access line

The verify role writes one JSON line per request. It carries only `route` (the mux pattern, so
ids stay out), `status` and `ms`. It never carries a key, a PIN, a subject id or a client id.

Run this in CloudWatch Logs Insights on `/aws/lambda/auth-gate-<stage>-verify`:

```text
filter ispresent(route) | stats pct(ms,50), pct(ms,95), pct(ms,99), count(*) by route
```

`loadtest.sh` runs the same query for each window it measures.

## Before prod

Do these before real users send traffic:

- **Lambda concurrent executions.** This account's quota is 40. Ask for 1000 with Service
  Quotas; every role and both apps share it.
- **KMS request quota for ECC signing.** Every token is one `Sign` call. Check the account's
  quota for the asymmetric ECC request rate in the region and raise it above the peak you expect.
- **CloudWatch alarms.** One on `Throttles` for each function (verify, admin, jwks, Portal,
  Console), and one on KMS `ThrottlingException`.
- **App client limits.** The register scripts set the Portal and Console clients' rate limit
  to burst 1000, 500 a second with a `PATCH` right after create. For a stage registered before
  this change, run `ADMIN_PROFILE=default STAGE=stg scripts/perf/raise-app-limits.sh`. It is safe
  to run again.
- **Deployer boundary.** The Console now reads owners in a batch (`GET /api/owners?ids=`, see
  [API](api.md#admin-api)) and AuthGate reads with `BatchGetItem`. Run
  `scripts/setup-and-deploy/00-deployer.sh` under the admin profile after boundary changes, before
  the merge, so CI may deploy it.

Related changes that show up in operation:

- The Console's last suspension comes from one `LASTSUSPEND#<target>` item. It has no ttl. A
  suspension made before this deploy shows no reason until the next suspend.
- Organisation deletion skips audit entries that are already handled and expires the rest 16 at a
  time. `GET /api/tenants` resumes it within a 2 s budget.
