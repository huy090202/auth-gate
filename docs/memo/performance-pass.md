# The performance pass: what changed and what did not

## Decision

The pass made the verify path shorter by overlapping reads and writes, reading in batches, and giving
`verify` more memory (1024 MB). It added no index, kept the three security promises, and measures with
an open-model load test. The commands and the numbers are in the
[performance reference](../reference/performance.md).

The stg run on 2026-12-07 met the target. At 1024 MB and 10 verifications a second, the verify p99
measured on the server was about 0.5 s, with no 5xx. The PIN check (argon2id) is still most of that
time, and the memory size is what moved it. The three trade-offs below stay closed.

## Why there is no new index

Every hot read is a key read: the client by its key hash, the bucket by `RL#<clientId>`, a subject's
factors by one query on its partition, a tenant or user by id. The slow parts were reads done one after
another and N reads where one batch will do, not a scan. An index costs a write on every item it covers
and needs a deploy to build, for a read the table can already answer by key. Lists use
`BatchGetItem` in chunks of 100 keys, and the Console reads owners with `GET /api/owners?ids=`.

## Why the three security promises were kept

Faster must not mean weaker, so the pass changes none of these:

- **argon2id for the PIN.** The cost parameters are unchanged. More memory gives the function more CPU,
  which is what the hash needs; the hash does not get cheaper.
- **No key-to-client cache.** A client key is still looked up by its hash on every request. A cache
  would keep a revoked or rotated key alive in warm instances. The bucket read now runs beside the
  client read instead.
- **The signing key never leaves KMS.** Every token is still one KMS `Sign` call. A local key would
  save that round trip but could leak with the function's memory or environment.

The concurrent tail keeps two older guarantees as well. Completing the challenge, resetting counters
and signing run at the same time after a correct factor, but a token is returned only when `Complete`
succeeded, so one challenge still yields at most one token. A passkey's stored sign count never goes
down, even when concurrent requests race to write it.

An HMAC pepper in place of argon2, a key cache, and a local signing key are revisited only if the
measured numbers still miss the target.

## Why x86 is only a benchmark

Lambda runs arm64. Go's `argon2` has an assembly path on amd64 only, so on arm64 it runs portable code.
A benchmark on the developer's x86 machine with the assembly path would flatter the PIN check. Running
it with `-tags purego` forces the portable code and gives a closer number: 137.0 ms against 234.8 ms,
1.71 times slower. It is still x86, so it shows the size of the gap, not the arm64 timing. The stg load
test is the real measure.

## Why the last suspension became an item

The tenant page and the user page used to search the audit for the latest `tenant-suspend` or
`user-suspend`: up to 10 audit pages in each of two months, on every view of one tenant or one user.
That search was not run per row of a list, but it was the slowest part of those two pages. Now each
suspension also writes one item, `LASTSUSPEND#<target>` with the action as sort key, and the page reads
it by key.

- The item has no ttl, so a suspension older than two months still shows its reason.
- A suspension made before this deploy has no item and shows no reason until the next suspend. There
  is no backfill and no fallback to the audit: the fallback would search the audit for every tenant that
  was never suspended, which is the cost this removes. Only stg has such suspensions.

## Why the load test is open-model

A closed-model test sends the next request when the last one returns, so a slow server slows the test
and hides its own latency. Real callers do not wait for each other. `cmd/loadtest` starts
verifications at a fixed rate on a clock and never waits, so queueing shows up as latency, `429` or
dropped starts. The caps (50 a second, 5 minutes a rate, 200000 requests) and the typed confirmation
bound the cost, and stage `prod` is refused.
