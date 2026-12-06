# Recovery codes in the AuthGate API: one item per code, sha256, a separate counter, an ordinary token

## Decision

AuthGate offers recovery codes as a third factor, next to the PIN and the passkey.

- A subject's set is ten codes, each ten characters of Crockford base32 shown as `XXXXX-XXXXX`.
- Each code is its own item, `RC#<hash>`, in the subject's partition `S#<clientId>#<subjectId>`. A separate item, `RCMETA`, holds `version`, `failedCount` and `lockedUntil`.
- The hash is `hex(sha256(clientId + "|" + subjectId + "|" + normalised code))`.
- The codes keep their own failure counter, under the client's `pinPolicy`.
- A right code answers an ordinary token with `amr: ["recovery_code"]` and the `purpose` the challenge was opened with.
- The Portal and AuthGate share `internal/platform/recoverycode`, so a code is spelled and normalised the same way in both.

## Context

When a user loses both the PIN and the passkey, the integrator has to confirm the person some other way and delete the old factors. AuthGate gave that user no way back by themselves. The Portal already had recovery codes for its own accounts, so this feature reuses their shape for the integrators' end users. Routes and answers are in the [API reference](../reference/api.md#recovery-codes).

## Why one item per code

Using a code is one `DeleteItem` on `RC#<hash>` with `attribute_exists(pk)`. Of two requests racing with the same code, DynamoDB lets exactly one delete succeed, so a code cannot be spent twice and no lock or transaction is needed on the hot path. A single item holding a list of ten hashes would need a read-modify-write with a version check, and every use would contend with every other.

The code is spent before the challenge is completed and the token is signed. If one of those later steps fails, the caller gets an error and the code stays spent; the subject keeps its other codes. The code is not put back, because a re-put could resurrect a code across a regeneration.

Replacing a set is the one multi-item write. It is a single `TransactWriteItems`: delete every old `RC#`, put the ten new ones, and put `RCMETA` with `version + 1`, on the condition that the version is still the one read. Two racing regenerations cannot leave twenty live codes; the loser answers `409 conflict` and may retry. A code use that races a regeneration can lose in the same way and gets the same answer. The transaction holds at most 21 items. Purging a subject already deletes the whole partition, so codes and `RCMETA` go with it.

## Why sha256, not argon2

A PIN has about twenty bits, so it needs a slow hash. A code holds about fifty random bits. That does not make a stolen table safe against offline guessing: SHA-256 runs about 2e10 hashes a second on one GPU, so 2^50 guesses take roughly 15 GPU-hours per subject, and about 1.5 GPU-hours to hit the first of ten live codes. The client and subject ids in the hashed string act as a per-subject salt, which stops precomputation and cross-subject reuse, not a targeted search. It is still much stronger than the argon2-hashed six-digit PIN stored beside it, which falls in moments. The follow-up that would make a table-only leak useless is an HMAC with a server-side pepper held in SSM or KMS, so the hash cannot be computed without the key. Argon2 on every verify would cost Lambda time for no gain. No code and no hash appears in a log, an error or an audit entry, and the only place a code is ever returned is the generation answer.

## Why a separate counter

A wrong code counts against `RCMETA`, never against the PIN, and a wrong PIN never counts against the codes. Otherwise an attacker who can guess codes could lock the owner out of the PIN, or the reverse, and a lockout of one factor would hide the other. The limit is the client's `pinPolicy` (`maxAttempts`, `lockoutSec`), so there is no new setting to explain. A right code resets the codes' counter. A spent code and a wrong code look the same (`400 verification_failed`), so a response never tells which codes were ever valid.

## Why an ordinary token

The token is signed like any other, with `amr: ["recovery_code"]`. The integrator already checks `purpose` and now reads `amr`, so it decides what a recovery code may do. AuthGate does not model "recovery" as a special purpose, because it cannot know what the integrator's actions are. The advice to integrators is the Portal's: a recovery code replaces the second factor, never the password, and the next screen is "add a new factor".

## Why the Portal and AuthGate share `recoverycode`

Alphabet, length, formatting and `normaliseCode` have to match exactly, or a code typed from a printout would verify in one place and not the other. The package lives in `internal/platform`, the only place the two services may share code (`make check` enforces it). The storage and the hash differ on purpose: each service owns its own items.

## What it costs

- A set is shown once. A user who loses it needs a new set, which invalidates the old one.
- Ten live codes are ten bearer secrets at rest on the user's side. That is the nature of the factor.
- Codes do not count as two factors, and the number and format are fixed.
- Showing a subject's codes in the Console or Portal is not built; "clear factors" (purge) removes them.
