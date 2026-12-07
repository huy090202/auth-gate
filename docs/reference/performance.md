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
  for each, and restores the original size on every exit path. If the restore fails, the script
  prints the `update-function-configuration` command to run by hand.
- For each run (each memory size when you sweep), the script prints:
  - the Lambda duration;
  - the access line numbers for that window;
  - the verify route per minute.

  The whole-window numbers mix every rate. Read the target from the per-minute rows: a row's
  `n / 60` is its rate.
- The windows come from your machine's clock. Before it asks for confirmation, the script compares
  that clock with the server's `Date` header. It refuses to run if they differ by more than 5 s.
  On WSL the clock drifts after a sleep; `wsl --shutdown` resets it.
- The `unexpected:` lines printed under a rate's table belong to the next rate. They are printed
  while that next rate runs.
- The script prints a plan and an estimate (0.00005 USD per verification, per memory value) and
  asks for a typed confirmation before it starts. With `-ramp` the estimate counts the fixed
  rates only; the ramp adds more, bounded by the verification cap.
- A run killed hard can leave a client named `loadtest-*`. Remove it with
  `ADMIN_KEY=... go run ./cmd/loadtest -base-url <url> -cleanup`.

## Results

Both runs were made on 2026-12-07 from the owner's machine against stg with
`--memory 256,1024,1769 -- -ramp`. The baseline ran while stg still served the code from before
this pass. The after run ran once the pass was deployed.

**How the target is read.** The target is a verify p99 under 1 s at 10 verifications a second,
with no 5xx. It is read on the server, from the access line, because:

- that is the time the code and the memory size control;
- it is the only time the
  [security trade-offs](../memo/performance-pass.md#why-the-three-security-promises-were-kept)
  could shorten.

The client tables below are for reference only. They include the owner's home network, which
added about 1 s at p99. DNS lookups on that machine also stalled during the after run.

**Result: met.** At 1024 MB and 10/s, the verify route's p99 was 518 ms and 504 ms in the two full
minutes at that rate, and no request failed with a 5xx.

### Server side after the pass, 1024 MB

This table shows the verify route from the access line, per minute. The minutes are in UTC.
`n / 60` gives the rate the server received. The ramp minutes received less than the rate the
client offered, because the client got Lambda throttles instead.

| Minute | Offered rate | n | p50 | p99 | max |
| --- | --- | --- | --- | --- | --- |
| 04:10 | 5/s | 295 | 396 | 495 | 503 |
| 04:13 | 10/s | 568 | 407 | 518 | 604 |
| 04:14 | 10/s | 578 | 399 | 504 | 577 |
| 04:16 | 20/s | 1141 | 399 | 520 | 601 |
| 04:17 | 20/s | 1143 | 397 | 507 | 589 |
| 04:19 | 25/s | 1532 | 393 | 505 | 874 |
| 04:20 | 30/s | 1732 | 389 | 496 | 529 |
| 04:21 | 35/s | 1943 | 389 | 494 | 529 |
| 04:22 | 40/s | 2061 | 391 | 485 | 537 |

The verify route over each whole pass, from the access line, in milliseconds:

| Memory | p50 | p95 | p99 | Note |
| --- | --- | --- | --- | --- |
| 256 MB | 1651 | 1967 | 2182 | |
| 1024 MB | 393 | 484 | 1623 | Wrong; see below. The p99 also includes the last minute of the 256 MB pass. |
| 1769 MB | 260 | 314 | 454 | The window can include up to a minute of the 1024 MB pass. |

The run before the pass had no access line yet. To compare the two runs, use the p99 of the Lambda
`REPORT` duration. It covers every invocation of the verify function, `begin` included:

| Memory | Before | After |
| --- | --- | --- |
| 256 MB | 2034 ms | 2034 ms |
| 1024 MB | 542 ms | 529 ms |
| 1769 MB | 394 ms | 382 ms |

What the numbers say:

- **At the same memory size, the code changes moved latency very little.** The argon2id PIN check
  dominates the verify route.
- **The gain comes from memory.** From 256 MB to 1024 MB, the verify p50 fell from about 1.65 s to
  0.39 s.
- **1024 MB stays.** 1769 MB saves about 130 ms more at p50, but each millisecond costs 73% more.
- **Every 429 came from Lambda, not from the app's limiter.** In both runs the reason was
  `ConcurrentInvocationLimitExceeded`: this account allowed 40 concurrent executions when this was measured (the
  quota is 1000 now: see [Before prod](#before-prod)). At 1024 MB that quota was the ceiling above about 30/s.
- **The few 429s at 20/s in the after run came from bursts.** Concurrency reached 40 even though the
  mean need is about 8. The baseline at the same point had none. The stalled DNS lookups on the
  client most likely released requests together.

### Why the whole-pass 1024 MB number is wrong

The owner's WSL clock was about one minute behind during the after run. The script builds its log
windows from that clock. So the 1024 MB window started a minute early and caught the last minute
of the 256 MB pass, whose PIN checks took about 1.6 s. The per-minute table above leaves those
minutes out.

Since then, the script:

- compares its clock with the server's `Date` header;
- refuses to run when they differ by more than 5 s;
- prints the verify route per minute itself.

### Client side

These latencies were measured on the owner's machine and include the network. Each cell is
`p50 / p95 / p99` in milliseconds. The 429, 5xx and Dropped columns are counts over all routes.

Before the pass:

| Memory | Rate | Begin PIN | Begin passkey | Verify PIN | Verify passkey | 429 | 5xx | Dropped |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 MB | 5/s | 175 / 649 / 944 | 292 / 627 / 971 | 1953 / 2276 / 2596 | 233 / 371 / 597 | 0 | 0 | 0 |
| 256 MB | 10/s | 292 / 640 / 894 | 172 / 621 / 899 | 1905 / 2290 / 2617 | 139 / 537 / 643 | 0 | 1 | 2 |
| 256 MB | 20/s | 317 / 1592 / 5579 | 173 / 1687 / 6127 | 1878 / 2593 / 3966 | 154 / 953 / 2007 | 288 | 0 | 48 |
| 1024 MB | 5/s | 311 / 701 / 1104 | 283 / 623 / 773 | 591 / 923 / 1262 | 269 / 507 / 611 | 0 | 0 | 0 |
| 1024 MB | 10/s | 299 / 815 / 1347 | 295 / 876 / 1373 | 595 / 994 / 1626 | 282 / 642 / 1015 | 0 | 0 | 0 |
| 1024 MB | 20/s | 275 / 630 / 841 | 288 / 637 / 833 | 578 / 870 / 1049 | 240 / 538 / 729 | 0 | 0 | 5 |
| 1769 MB | 5/s | 287 / 612 / 948 | 259 / 628 / 848 | 365 / 666 / 954 | 118 / 375 / 666 | 0 | 0 | 0 |
| 1769 MB | 10/s | 287 / 631 / 929 | 264 / 609 / 806 | 356 / 679 / 972 | 174 / 589 / 714 | 0 | 0 | 0 |
| 1769 MB | 20/s | 273 / 665 / 931 | 264 / 753 / 983 | 372 / 760 / 1051 | 190 / 643 / 924 | 0 | 0 | 2 |

The one 5xx at 256 MB and 10/s was a PIN check that hit the function's 10 s timeout.

After the pass:

| Memory | Rate | Begin PIN | Begin passkey | Verify PIN | Verify passkey | 429 | 5xx | Dropped |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 MB | 5/s | 320 / 723 / 1749 | 304 / 832 / 2307 | 1955 / 2471 / 2776 | 290 / 682 / 915 | 0 | 0 | 0 |
| 256 MB | 10/s | 313 / 877 / 1373 | 313 / 731 / 1018 | 1996 / 2556 / 2917 | 217 / 721 / 1214 | 0 | 0 | 0 |
| 256 MB | 20/s | 333 / 833 / 1237 | 314 / 831 / 1081 | 1972 / 2466 / 2788 | 206 / 698 / 1193 | 234 | 0 | 22 |
| 1024 MB | 5/s | 313 / 698 / 1248 | 301 / 684 / 997 | 592 / 943 / 1828 | 221 / 628 / 1191 | 0 | 0 | 0 |
| 1024 MB | 10/s | 315 / 757 / 999 | 293 / 746 / 988 | 602 / 1004 / 1329 | 199 / 672 / 1002 | 0 | 0 | 0 |
| 1024 MB | 20/s | 297 / 872 / 1215 | 299 / 885 / 1418 | 600 / 1205 / 1656 | 257 / 952 / 1301 | 5 | 0 | 5 |
| 1769 MB | 5/s | 327 / 1161 / 2320 | 365 / 1222 / 2342 | 424 / 1142 / 1565 | 266 / 923 / 1384 | 0 | 0 | 0 |
| 1769 MB | 10/s | 358 / 995 / 1633 | 371 / 975 / 1515 | 410 / 969 / 1430 | 279 / 886 / 1296 | 0 | 0 | 1 |
| 1769 MB | 20/s | 354 / 1450 / 2495 | 403 / 1464 / 2669 | 425 / 1213 / 1936 | 277 / 1238 / 1698 | 68 | 0 | 8 |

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

Prod exists now ([the prod runbook](../runbooks/rollout-prod.md)). What was on this list, and what
is left:

- **Done: Lambda concurrent executions.** The account's quota is 1000, and every role and both
  stages share it. Prod reserves 100 for verify and 10 each for admin, jwks, the Portal and the
  Console, so a stg load test cannot starve it; stg keeps the rest.
- **Done: CloudWatch alarms.** The stack `auth-gate-ops-prod` has a throttles alarm on each function
  (verify, admin, jwks, Portal, Console) and one on KMS `ThrottlingException`, plus errors, 5xx and
  DynamoDB throttling, notifying `support@authgatehq.com` ([Prod](deploy.md#prod)).
- **Done: App client limits.** The register scripts set the Portal and Console clients' rate limit
  to burst 1000, 500 a second with a `PATCH` right after create, on prod from the start. A stg stage
  registered before this change got it once from `scripts/perf/raise-app-limits.sh`, which refuses
  prod.
- **Standing rule: the deployer boundary.** The Console reads owners in a batch (`GET /api/owners?ids=`, see
  [API](api.md#admin-api)) and AuthGate reads with `BatchGetItem`. After boundary changes run
  `scripts/setup-and-deploy/00-deployer.sh` under the admin profile, before the merge, so CI may
  deploy it.
- **Still open: KMS request quota for ECC signing.** Every token is one `Sign` call. Check the
  account's quota for the asymmetric ECC request rate in the region and raise it above the peak you
  expect. The KMS throttling alarm tells you if it is hit.

Related changes that show up in operation:

- The Console's last suspension comes from one `LASTSUSPEND#<target>` item. It has no ttl. A
  suspension made before this deploy shows no reason until the next suspend.
- Organisation deletion skips audit entries that are already handled and expires the rest 16 at a
  time. `GET /api/tenants` resumes it within a 2 s budget.
