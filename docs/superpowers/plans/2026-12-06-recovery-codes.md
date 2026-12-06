# Recovery codes in the AuthGate API — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** integrators can give their end users single-use recovery codes. AuthGate stores and
checks them as a third factor, through the existing challenge flow, with a token whose `amr` is
`["recovery_code"]`.

**Architecture:**
- The Portal's code generator and normaliser move to `internal/platform/recoverycode`, and the
  Portal and AuthGate share it.
- AuthGate stores one item per code, `RC#<sha256>`, and an `RCMETA` item. Both live in the
  subject's partition in the factor table.
- Using a code is one conditional delete. Replacing a set is one versioned transaction.
- The service and handler add a `recovery_code` factor beside `pin` and `webauthn`.

**Tech Stack:** Go and DynamoDB (aws-sdk-go-v2), tested on DynamoDB Local; Bruno; `cmd/smoke`;
React (portal-web) for one hint line.

**Spec:** `docs/superpowers/specs/2026-12-06-recovery-codes-design.md`. The owner kept the
Portal sign-in hint.

## Global Constraints

- **Code format:** 10 codes per set. Each code is 10 characters of Crockford base32
  (`0123456789ABCDEFGHJKMNPQRSTVWXYZ`), shown as `XXXXX-XXXXX`.
- **Normalising:** uppercase the input, drop spaces and dashes, then put the dash back after the
  fifth character. This is the Portal's `normaliseCode`, unchanged.
- **Hash:** `hex(sha256(clientId + "|" + subjectId + "|" + normalised))`.
- **Items,** in the subject's partition `S#<clientId>#<subjectId>`:
  - `RC#<hash>`, one per code;
  - `RCMETA`, holding `version` (a number), `failedCount` (a number) and `lockedUntil` (a time, or
    absent).
- **Routes,** under the client key on the verify role:
  - `POST /api/factors/recovery-codes`, body `{subjectId}`. It answers
    `201 {codes, recoveryCodesLeft: 10}`.
  - `DELETE /api/factors/recovery-codes/{subjectId}`. It answers `204`.
  - `GET /api/factors/{subjectId}` gains `recoveryCodesLeft`.
  - Challenge `factor: "recovery_code"`.
  - Verify body `{recoveryCode}`. It must hold exactly one of `pin`, `credential` and
    `recoveryCode`, otherwise `400 bad_json`.
  - A successful verify answers
    `200 {token, expiresAt, factor: "recovery_code", recoveryCodesLeft}`.
- **Token:** `amr` is `["recovery_code"]` and `purpose` is the one the challenge was opened with.
- **Errors** reuse the existing ones:
  - `400 verification_failed {attemptsRemaining}`;
  - `423 locked {lockedUntil}`;
  - `404 factor_not_found` for no codes left;
  - `410 challenge_gone`;
  - `400 wrong_factor`.
  - New: a lost regeneration race answers `409 conflict`.
- **Lockout:** the client's `pinPolicy` (`maxAttempts`, `lockoutSec`) applies to the codes' own
  counter on `RCMETA`. The PIN's counter is never touched by codes, and the reverse also holds.
  A correct code resets the codes' counter.
- **Never exposed:** no code and no hash appears in a log, an error or an audit entry.
- **Portal hint,** under the sign-in form:
  - EN: `Lost your PIN or passkey? Sign in with your password, then choose a recovery code.`
  - VI: `Mất PIN hoặc passkey? Đăng nhập bằng mật khẩu, rồi chọn mã khôi phục.`
- **Engineering rules:**
  - Tests only where a failure would do real harm, each with a `// Why:` comment.
  - English. Conventional Commits with the trailer
    `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  - Go tests need `docker compose up -d dynamodb` and `DYNAMO_ENDPOINT=http://localhost:8000`.
  - Gate: `PATH="$HOME/go/bin:$PATH" pnpm run check` exits 0.
  - The Portal and AuthGate share code only through `internal/platform` (`make check`).

## Review Focus

1. **Codes typed loosely:** lower case, spaces, missing or extra dashes, such as `abcde fghij`.
   These are accepted when the characters match. Tested in Task 3.
2. **The same code sent twice at once,** for example a double-clicked button. Exactly one token is
   issued and the other request gets `verification_failed`. Tested in Task 2 (store) and Task 3
   (service).
3. **Two regenerations at once,** for example an integrator's retry. Exactly ten codes are live
   afterwards, and the loser answers `409`. Tested in Task 2.
4. **A subject whose codes are all used,** or who never had any. Opening a challenge answers
   `404 factor_not_found`, the same as a subject with no PIN. Tested in Task 3.
5. **Wrong codes lock only the codes,** and a correct PIN still works. Wrong PINs lock only the
   PIN, and a code still works. Tested in Task 3.

---

### Task 1: The shared code generator

**Files:**
- Create:
  - `internal/platform/recoverycode/recoverycode.go`, with `New() ([]string, error)` (10 codes),
    `Normalise(s string) string`, and the constants `Count = 10` and `Len = 10`;
  - `internal/platform/recoverycode/recoverycode_test.go`.
- Modify: `internal/portal/recovery.go` (~25-60). Remove `newRecoveryCodes` and `normaliseCode`
  and call the package instead. Also update every call site in `internal/portal`, and the
  `normaliseCode` test at `internal/portal/auth_test.go:~460`, which moves into the new package.

- [ ] **Step 1:** move the code with no behaviour change. The existing normalise cases now live
  in `recoverycode_test.go`. Add `TestNewCodesShape`: 10 codes, each matching
  `^[0-9A-HJKMNP-TV-Z]{5}-[0-9A-HJKMNP-TV-Z]{5}$`, all distinct.
- [ ] **Step 2:** `go test ./internal/platform/... ./internal/portal/...` passes, using DynamoDB
  Local for the Portal tests. `pnpm run check` exits 0.
- [ ] **Step 3: Commit** `refactor(platform): recovery code generation and normalising shared by Portal and AuthGate`.

### Task 2: The factor store

**Files:**
- Modify:
  - `internal/auth/factor/factor.go`: the `Store` interface (~40-60), plus `ErrConflict` and a
    `RecoveryState` type;
  - `internal/auth/factor/store.go`: the dynamo implementation.
- Test: `internal/auth/factor/factor_test.go`.

**Interfaces (Produces):**

```go
var ErrConflict = errors.New("factor: conflict")

type RecoveryState struct {
	Left        int
	FailedCount int
	LockedUntil *time.Time
}

// ReplaceRecoveryCodes deletes every RC# item and puts one per hash, bumping RCMETA.version
// in one transaction conditioned on the version read; a lost race returns ErrConflict.
// It also zeroes failedCount and clears lockedUntil.
ReplaceRecoveryCodes(ctx context.Context, clientID, subjectID string, hashes []string) error
// DeleteRecoveryCodes removes every RC# item and RCMETA; idempotent.
DeleteRecoveryCodes(ctx context.Context, clientID, subjectID string) error
// UseRecoveryCode deletes RC#<hash> on attribute_exists; false when it was not there.
UseRecoveryCode(ctx context.Context, clientID, subjectID, hash string) (bool, error)
// RecoveryState counts RC# items (Select COUNT, begins_with) and reads RCMETA.
RecoveryState(ctx context.Context, clientID, subjectID string) (RecoveryState, error)
// RecordRecoveryFailure mirrors RecordPINFailure on RCMETA: post-increment count; reaching
// maxAttempts sets lockedUntil = now+lockout and resets the count to 0.
RecordRecoveryFailure(ctx context.Context, clientID, subjectID string, maxAttempts int, lockout time.Duration, now time.Time) (failedCount int, lockedUntil *time.Time, err error)
// ResetRecoveryFailures zeroes failedCount and clears lockedUntil on RCMETA (no-op if absent).
ResetRecoveryFailures(ctx context.Context, clientID, subjectID string) error
```

- [ ] **Step 1: failing tests:**
  - `TestUseRecoveryCodeOnce`: use the same hash twice. The first call returns true and the second
    false.
  - `TestUseRecoveryCodeRace`: 20 goroutines use the same hash, and exactly one gets true.
  - `TestReplaceRecoveryCodesRace`: two goroutines replace concurrently with disjoint sets. One
    succeeds, the other gets `ErrConflict`, and `RecoveryState.Left == 10`.
  - `TestReplaceInvalidatesOld`: after a replace, every old hash returns false.
  - `TestRecoveryFailuresSeparateFromPIN`: lock the codes, and the PIN record's counter is
    untouched.
  - `TestPurgeRemovesRecoveryCodes`: after `PurgeSubject`, `RecoveryState` reads
    `{Left: 0, FailedCount: 0, LockedUntil: nil}`.

  Each test gets a `// Why:` comment.
- [ ] **Step 2:** the tests fail. Implement, following the existing PIN item patterns in
  `store.go`.
- [ ] **Step 3:** `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/factor/...` passes,
  and `pnpm run check` exits 0.
- [ ] **Step 4: Commit** `feat(auth): recovery code items, single use and a versioned replace`.

### Task 3: The service and the routes

**Files:**
- Modify:
  - `internal/auth/challenge/challenge.go` (~14): `FactorRecoveryCode Factor = "recovery_code"`;
  - `internal/auth/service/service.go`;
  - `internal/auth/service/errors.go`;
  - `internal/auth/handler/verify.go` (routes ~22-29, `verifyChallenge` ~173);
  - `internal/auth/handler/respond.go`: `factor.ErrConflict` maps to `409 conflict`.
- Test:
  - `internal/auth/service/service_test.go`;
  - `internal/auth/handler/handler_test.go`.

**Interfaces (Produces):**

```go
func (s *Service) GenerateRecoveryCodes(ctx context.Context, c client.Client, subjectID string) ([]string, error)
func (s *Service) DeleteRecoveryCodes(ctx context.Context, c client.Client, subjectID string) error
func (s *Service) VerifyRecoveryCode(ctx context.Context, c client.Client, challengeID, code string) (Token, int, error) // int = codes left
```

- `FactorsView` gains `RecoveryCodesLeft int` with the JSON name `recoveryCodesLeft`.
- `BeginChallenge` for `recovery_code` returns:
  - `ErrFactorNotFound` when `Left == 0`;
  - `Locked` when `LockedUntil` is in the future.

  Otherwise `MaxAttempts = c.PinPolicy.MaxAttempts`.
- `VerifyRecoveryCode` has the same structure as `VerifyPIN`:
  1. `Challenges.Attempt`, then check the factor.
  2. If locked, return `Locked`.
  3. Hash the normalised code and call `UseRecoveryCode`.
  4. On false, call `RecordRecoveryFailure`, then return `Locked` or `VerificationFailed`.
  5. On true, `Complete` the challenge and `ResetRecoveryFailures`; a reset error is only logged.
     Issue the token with `AMR ["recovery_code"]`, which `issue` already derives from
     `ch.Factor`. Return the codes left.

- [ ] **Step 1: failing tests:**
  - **Service:**
    - `TestRecoveryCodeVerifies`: generate, open a challenge with `purpose` `"login"`, verify with
      the code in lower case, with spaces and without its dash (Review Focus 1). The token's
      `amr == ["recovery_code"]` and `purpose == "login"`, and left is 9.
    - `TestRecoveryCodeSingleUse`: the same code on a new challenge gives `VerificationFailed`.
    - `TestRecoveryCodeRaceOneToken` (Review Focus 2): two challenges, the same code, concurrent
      verifies, and exactly one token.
    - `TestRecoveryChallengeNoCodes` (Review Focus 4): before generating, and after deleting,
      opening a challenge gives `ErrFactorNotFound`.
    - `TestRecoveryLockoutSeparate` (Review Focus 5):
      1. `maxAttempts` wrong codes lock the codes.
      2. A PIN challenge and the correct PIN still verify.
      3. The reverse also holds.
    - `TestRegenerateInvalidates`: an old code fails after a regeneration.
  - **Handler:**
    - `TestVerifyBodyExactlyOne`: `{pin, recoveryCode}` answers `400 bad_json`.
    - `TestRecoveryRoutes`:
      - POST answers 201 with 10 codes in the format;
      - GET factors shows `recoveryCodesLeft: 10`;
      - DELETE answers 204;
      - GET then shows 0.
- [ ] **Step 2:** the tests fail. Implement.
- [ ] **Step 3:** `DYNAMO_ENDPOINT=http://localhost:8000 go test ./internal/auth/...` passes, and
  `pnpm run check` exits 0.
- [ ] **Step 4: Commit** `feat(auth): recovery codes as a third factor in the challenge flow`.

### Task 4: Bruno, smoke and docs

**Files:**
- `bruno/03-pin/`, or a new `bruno/08-recovery/` with a `folder.yml`. Add:
  - the no-key cases (`401`) for both new routes;
  - a round trip: generate, challenge, verify with `codes[0]`, verify `codes[0]` again on a new
    challenge (`400 verification_failed`), delete.

  Follow the existing `03-pin` style and the teardown in `99-teardown`.
- `cmd/smoke/main.go`: after the WebAuthn round trip, on the same smoke subject:
  1. Generate codes.
  2. Open a `recovery_code` challenge and verify `codes[0]`.
  3. Assert `amr == ["recovery_code"]`, using the existing claims check, and that
     `recoveryCodesLeft == 9`.
  4. Assert that verifying `codes[0]` again fails with `verification_failed`.

  The existing purge at the end removes the rest.
- `docs/reference/api.md`: the new routes, the verify body, the `amr` value and the `409 conflict`.
- `docs/memo/recovery-codes.md`: why there is one item per code, why sha256, why a separate
  counter, why an ordinary token, and why Portal and AuthGate share `recoverycode`.

- [ ] **Step 1:** make the changes. `go build ./cmd/smoke`, then `pnpm run check` exits 0. Bruno
  runs in CI smoke, not locally.
- [ ] **Step 2: Commit** `feat(smoke): recovery code round trip; docs: recovery codes`.

### Task 5: The Portal sign-in hint

**Files:**
- `portal-web/src/screens/SignIn.tsx`: one dimmed line under the form, with the text from
  Global Constraints.
- `portal-web/src/strings.ts`: EN and VI, in a `signIn` key such as `recoveryHint`.

- [ ] **Step 1:** add the line and the strings. No new test is needed: the strings test checks
  EN/VI parity.
- [ ] **Step 2:** `pnpm --filter portal-web test` and `pnpm run check` exit 0.
- [ ] **Step 3: Commit** `feat(portal): the sign-in screen says where a recovery code goes`.
