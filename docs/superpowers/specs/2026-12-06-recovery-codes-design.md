# Recovery codes in the AuthGate API — design

Date: 2026-12-06. Status: draft for the owner's review. Branch `feat/recovery-codes`.

## 1. Purpose

AuthGate verifies two factors for integrators' end users today: a PIN and a passkey. When a user
loses both, the integrator has to confirm the person some other way and then delete the old
factors. AuthGate offers that user no self-service way back.

Recovery codes become a third factor. AuthGate stores them, checks them, and lets each one be
used once. Most 2FA services offer them, and the owner is about to integrate a system that has
real users.

The Portal already has recovery codes, but only for its own accounts (`internal/portal/recovery.go`).
This feature is separate. It reuses the Portal's shape: ten codes, one item per code, a hash
lookup, and a conditional delete.

Decided by the owner on 2026-12-06:

- This ships before the production stage, so prod starts with it.
- A recovery-code check returns an ordinary token. Its `amr` is `["recovery_code"]` and its
  `purpose` is what the integrator asked for, so the integrator decides what it allows. The docs
  advise sending the user straight to enroll a new factor, as the Portal does.

Done means:

1. An integrator can, with its client key:
   - generate a set of ten codes for a subject;
   - delete the set;
   - see how many codes are left;
   - verify one through the existing challenge flow.
2. Each code works once, even when two requests race.
3. Wrong codes lock the factor under the client's PIN policy, with a counter separate from the
   PIN's.
4. Purging a subject removes its codes.
5. The stg smoke runs a full round trip of codes.

## 2. API

All routes are on the verify role, under the client key (`x-internal-access-key`), as the PIN
routes are.

| Route | Body | Result |
|---|---|---|
| `POST /api/factors/recovery-codes` | `{subjectId}` | `201 {codes: [10 × "XXXXX-XXXXX"], recoveryCodesLeft: 10}`. It replaces any existing set, so the old codes stop working at once. The codes appear in this answer only. |
| `DELETE /api/factors/recovery-codes/{subjectId}` | | `204`, whether or not a set existed. |
| `GET /api/factors/{subjectId}` | | The existing view gains `recoveryCodesLeft` (0 when there is no set). |
| `POST /api/challenges` | `{subjectId, purpose, factor: "recovery_code"}` | As for `pin`. A subject with no codes left answers `404`, the same answer as a subject with no PIN. |
| `POST /api/challenges/{id}/verify` | `{recoveryCode}` | The body must hold exactly one of `pin`, `credential` or `recoveryCode`, otherwise `400`. A correct code answers `200 {token, expiresAt, factor: "recovery_code", recoveryCodesLeft}`. The token's `amr` is `["recovery_code"]`. |

- **Code format:** 10 characters from the Portal's alphabet, shown as `XXXXX-XXXXX`. Each code
  holds about 50 random bits.
- **Normalising:** before hashing, input is uppercased and spaces and dashes are removed. This is
  the Portal's `normaliseCode`.
- **Wrong code:** the same shape as a wrong PIN, `attemptsRemaining` on the challenge. A
  challenge for this factor allows the client's `pinPolicy.maxAttempts`.
- **Lockout:** the client's `pinPolicy` sets it. After `maxAttempts` failures across challenges,
  the factor locks for `lockoutSec`, and the answer uses the existing locked error. The failure
  counter is the recovery codes' own: a wrong code never locks the PIN, and a wrong PIN never
  locks the codes.
- **Success clears the counter**, as a correct PIN does.
- **Generating needs nothing else:** a subject does not need a PIN or passkey first. The
  integrator decides when to issue codes, and the docs advise doing it with the first factor.

## 3. Storage

The codes live in the existing AuthGate table, under the subject's partition
`S#<clientId>#<subjectId>`:

- **One code:** `RC#<hash>`, where `hash = hex(sha256(clientId + "|" + subjectId + "|" + normalised))`.
  Each code holds about 50 random bits, so Argon2 is not needed per verify, but a fast hash does
  not stop an offline search of a stolen table: SHA-256 at about 2e10 hashes a second on one GPU
  needs roughly 15 GPU-hours per subject, and about 1.5 GPU-hours to the first of ten live
  codes. The ids in the hashed string only stop precomputation. It is still stronger than the
  argon2-hashed six-digit PIN beside it. An HMAC with a server-side pepper (SSM or KMS) is the
  follow-up that would make a table-only leak useless. Argon2 is kept for the short PIN.
- **The set's state:** `RCMETA`, holding `version`, `failedCount` and `lockedUntil`.
- **Using a code:** one `DeleteItem` on `RC#<hash>` with `attribute_exists(pk)`. Of two racing
  requests with the same code, exactly one wins. The loser gets the wrong-code answer.
- **Replacing a set:** read the current `RC#` keys and `RCMETA.version`, then one
  `TransactWriteItems`. It deletes every old `RC#`, puts the 10 new ones, and puts `RCMETA` with
  `version + 1`, on the condition that the version is still the one read. Two racing
  regenerations cannot leave 20 live codes. The loser answers `409 conflict` and may retry. The
  transaction holds at most 21 items, well under the limit.
- **Deleting a set:** delete every `RC#` and `RCMETA` in the same way.
- **Counting what is left:** a `Query` with `begins_with(sk, "RC#")` and `Select: COUNT`.
- **Purging a subject:** `PurgeSubject` already deletes every item in the partition, so codes and
  `RCMETA` go with it. A test proves it.
- **No ttl:** codes stay until they are used, replaced, deleted or purged.
- **Never exposed:** no code and no hash is written to a log, an error or an audit entry. No
  route returns them after the generation answer.

## 4. Docs and the Portal

- **This repo:**
  - `docs/reference/api.md` gains the routes, the error answers, and the `amr` value.
  - A short memo, `docs/memo/recovery-codes.md`. It says why one item per code, why sha256 and not
    argon2, why the counter is separate from the PIN's, and why the token is ordinary.
- **The auth-app docs** (separate repository, EN and VI) are a follow-up branch after this one
  merges, run as its own small plan. They gain:
  - a "Recovery" page covering both recovery codes and manual recovery (confirm who the person
    is, delete their factors, enroll again);
  - the new routes on the API page;
  - a line on the enroll page;
  - one point on that page made plain: a recovery code replaces the second factor, after the
    password, never the password.

## 5. Not in scope

- Recovery codes counting as two factors.
- A configurable number of codes, or a configurable format.
- Emailing the user. AuthGate never emails integrators' users; the integrator does.
- Showing a subject's codes in the Console or Portal. Neither shows a subject's factors today.
  "Clear factors" (purge) removes the codes.

## 6. Tests and checks

Go tests on DynamoDB Local, one for each harm:

- **Single use:**
  - A used code fails the second time.
  - Two concurrent verifies with the same code yield exactly one token.
- **Replacing a set:**
  - Regenerating invalidates every old code.
  - Two concurrent regenerations leave exactly ten live codes.
- **Lockout:**
  - `maxAttempts` wrong codes lock the codes.
  - The same subject's PIN still verifies, and the reverse also holds.
- **Normalising:** `abcde fghij` and `ABCDE-FGHIJ` both match a code `ABCDE-FGHIJ`.
- **Token and count:** the token's `amr` is `["recovery_code"]` with the requested `purpose`, and
  `recoveryCodesLeft` decreases.
- **Purge** removes the codes and `RCMETA`.
- **Validation:** a verify body with two of `pin`, `credential` and `recoveryCode` answers `400`.

Bruno and smoke:

- **`bruno`:** the new routes without a key answer `401`.
- **`cmd/smoke`, on stg:**
  1. Generate codes for a smoke subject.
  2. Verify one code.
  3. Expect `recoveryCodesLeft` to be 9.
  4. Expect the same code to fail.
  5. Purge.

The gate is `pnpm run check`.

**Fixed monthly cost:** none. This adds no infrastructure.
