package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huy090202/auth-gate/internal/auth/challenge"
	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/auth/factor"
	"github.com/huy090202/auth-gate/internal/auth/service"
	"github.com/huy090202/auth-gate/internal/auth/token"
	"github.com/huy090202/auth-gate/internal/platform/dynamo/dynamotest"
)

type fixture struct {
	svc    *service.Service
	client client.Client
	signer *token.LocalSigner
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f, _ := newCountingFixture(t)
	return f
}

// newCountingFixture is newFixture with a counter on every DynamoDB call. The counter also
// sees the setup calls, so tests Reset it before the call they measure.
func newCountingFixture(t *testing.T) (*fixture, *dynamotest.Counter) {
	t.Helper()
	base, table := dynamotest.NewTable(t)
	db, counter := dynamotest.Counting(t, base)
	now := time.Now().UTC().Truncate(time.Second)
	clients := &client.Service{Store: client.NewDynamoStore(db, table), Now: func() time.Time { return now }}
	c, _, err := clients.Create(context.Background(), client.CreateInput{
		Name: "shop", RPID: "shop.example", Origins: []string{"https://shop.example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := token.NewLocalSigner("test-kid")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{client: c, signer: signer, now: now}
	f.svc = &service.Service{
		Clients:    clients,
		Factors:    factor.NewDynamoStore(db, table),
		Challenges: challenge.NewDynamoStore(db, table),
		Signer:     signer,
		Issuer:     "https://auth.example",
		Now:        func() time.Time { return f.now },
	}
	return f, counter
}

func TestPINVerifyIssuesTokenOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	ch, pk, err := f.svc.BeginChallenge(ctx, f.client, "u1", "transfer", challenge.FactorPIN)
	if err != nil || pk != nil {
		t.Fatalf("begin: pk=%v err=%v", pk, err)
	}
	tok, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "493817")
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(ctx, f.signer)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := token.VerifyWithJWKS(tok.Token, jwks)
	if err != nil {
		t.Fatal(err)
	}
	if cl.Audience != f.client.ID || cl.Subject != "u1" || cl.Purpose != "transfer" || cl.JTI != ch.ID ||
		len(cl.AMR) != 1 || cl.AMR[0] != "pin" || cl.ExpiresAt.Sub(cl.IssuedAt) != 300*time.Second {
		t.Fatalf("claims = %+v", cl)
	}
	if _, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "493817"); !errors.Is(err, challenge.ErrGone) {
		t.Fatalf("second verify err = %v, want ErrGone", err)
	}
}

func TestPINLockoutThroughService(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	ch, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "transfer", challenge.FactorPIN)
	if err != nil || ch.MaxAttempts != 5 {
		t.Fatalf("begin: max=%d err=%v", ch.MaxAttempts, err)
	}
	for want := 4; want >= 1; want-- {
		_, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "111222")
		var vf service.VerificationFailed
		if !errors.As(err, &vf) || vf.AttemptsRemaining != want {
			t.Fatalf("want remaining %d, got %v", want, err)
		}
	}
	_, err = f.svc.VerifyPIN(ctx, f.client, ch.ID, "111222")
	var locked service.Locked
	if !errors.As(err, &locked) || !locked.Until.Equal(f.now.Add(15*time.Minute)) {
		t.Fatalf("5th wrong: err = %v", err)
	}
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "transfer", challenge.FactorPIN); !errors.As(err, &locked) {
		t.Fatalf("begin while locked: err = %v, want Locked", err)
	}
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "transfer", challenge.FactorPIN); err != nil {
		t.Fatalf("begin after re-enroll: %v", err)
	}
}

func TestWrongFactorAndMissingFactor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorWebAuthn); !errors.Is(err, service.ErrFactorNotFound) {
		t.Fatalf("webauthn without credentials: err = %v", err)
	}
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	ch, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.VerifyWebAuthn(ctx, f.client, ch.ID, json.RawMessage(`{}`)); !errors.Is(err, service.ErrWrongFactor) {
		t.Fatalf("webauthn body on pin challenge: err = %v", err)
	}
}

// newRecovery generates a set for u1 and returns it.
func (f *fixture) newRecovery(t *testing.T) []string {
	t.Helper()
	codes, err := f.svc.GenerateRecoveryCodes(context.Background(), f.client, "u1")
	if err != nil || len(codes) != 10 {
		t.Fatalf("generate: %d codes, err=%v", len(codes), err)
	}
	return codes
}

func (f *fixture) recoveryChallenge(t *testing.T, purpose string) challenge.Challenge {
	t.Helper()
	ch, _, err := f.svc.BeginChallenge(context.Background(), f.client, "u1", purpose, challenge.FactorRecoveryCode)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// Why: the code is typed by a person. If lower case, spaces or a missing dash stopped matching
// the stored hash, a user with a valid code would be locked out; the token claims are what
// the integrator trusts, so amr and purpose are checked too.
func TestRecoveryCodeVerifies(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	codes := f.newRecovery(t)
	code := codes[0]
	typed := strings.ToLower(code[:3] + " " + code[3:5] + code[6:])
	ch := f.recoveryChallenge(t, "login")
	tok, left, err := f.svc.VerifyRecoveryCode(ctx, f.client, ch.ID, typed)
	if err != nil {
		t.Fatal(err)
	}
	if left != 9 || tok.Factor != challenge.FactorRecoveryCode {
		t.Fatalf("left=%d factor=%s", left, tok.Factor)
	}
	jwks, err := token.JWKS(ctx, f.signer)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := token.VerifyWithJWKS(tok.Token, jwks)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.AMR) != 1 || cl.AMR[0] != "recovery_code" || cl.Purpose != "login" || cl.Subject != "u1" {
		t.Fatalf("claims = %+v", cl)
	}
}

// Why: a recovery code is a bearer secret. If it worked twice, one leaked code would be a
// permanent key.
func TestRecoveryCodeSingleUse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.newRecovery(t)[0]
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, code); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, code)
	var vf service.VerificationFailed
	if !errors.As(err, &vf) {
		t.Fatalf("reuse err = %v, want VerificationFailed", err)
	}
}

// Why: two people with the same leaked code, racing on two challenges, must not both get a
// token. Only the conditional delete decides the winner.
func TestRecoveryCodeRaceOneToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.newRecovery(t)[0]
	a, b := f.recoveryChallenge(t, "login"), f.recoveryChallenge(t, "login")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, ch := range []challenge.Challenge{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = f.svc.VerifyRecoveryCode(ctx, f.client, ch.ID, code)
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		var vf service.VerificationFailed
		switch {
		case err == nil:
			won++
		case !errors.As(err, &vf):
			t.Fatalf("loser err = %v, want VerificationFailed", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d tokens, want exactly 1 (errs %v)", won, errs)
	}
}

// Why: a subject with no codes must look like a subject with no PIN, and a deleted set must
// stop being a way in.
func TestRecoveryChallengeNoCodes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorRecoveryCode); !errors.Is(err, service.ErrFactorNotFound) {
		t.Fatalf("before generate: err = %v", err)
	}
	f.newRecovery(t)
	if err := f.svc.DeleteRecoveryCodes(ctx, f.client, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorRecoveryCode); !errors.Is(err, service.ErrFactorNotFound) {
		t.Fatalf("after delete: err = %v", err)
	}
}

// Why: guessing codes must lock the codes, but a wrong code must never lock the user out of
// the PIN, and a wrong PIN must never lock the codes.
func TestRecoveryLockoutSeparate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	codes := f.newRecovery(t)
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	for i := range f.client.PinPolicy.MaxAttempts - 1 {
		ch := f.recoveryChallenge(t, "login")
		var vf service.VerificationFailed
		if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, ch.ID, "AAAAA-AAAAA"); !errors.As(err, &vf) {
			t.Fatalf("wrong code err = %v", err)
		}
		if i == 0 && vf.AttemptsRemaining != ch.MaxAttempts-1 {
			t.Fatalf("attemptsRemaining = %d, want %d", vf.AttemptsRemaining, ch.MaxAttempts-1)
		}
	}
	ch := f.recoveryChallenge(t, "login")
	var locked service.Locked
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, ch.ID, "AAAAA-AAAAA"); !errors.As(err, &locked) {
		t.Fatalf("last wrong code err = %v, want Locked", err)
	}
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorRecoveryCode); !errors.As(err, &locked) {
		t.Fatalf("begin while locked: err = %v", err)
	}
	// The PIN still works.
	pc, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.VerifyPIN(ctx, f.client, pc.ID, "493817"); err != nil {
		t.Fatalf("pin while codes locked: %v", err)
	}
	// And the reverse: lock the PIN, the codes (after the lock passes) are not touched by it.
	f.now = f.now.Add(time.Duration(f.client.PinPolicy.LockoutSec)*time.Second + time.Second)
	for range f.client.PinPolicy.MaxAttempts {
		pc, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
		if err != nil {
			break
		}
		_, _ = f.svc.VerifyPIN(ctx, f.client, pc.ID, "000000")
	}
	if _, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN); !errors.As(err, &locked) {
		t.Fatalf("pin should be locked: %v", err)
	}
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, codes[0]); err != nil {
		t.Fatalf("code while pin locked: %v", err)
	}
}

// Why: regenerating is how a user revokes leaked codes; an old code that still worked would
// defeat it.
func TestRegenerateInvalidates(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old := f.newRecovery(t)[0]
	f.newRecovery(t)
	var vf service.VerificationFailed
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, old); !errors.As(err, &vf) {
		t.Fatalf("old code err = %v, want VerificationFailed", err)
	}
}

// Why: a locked-out attacker holding a valid code must not bypass the lockout through a
// challenge opened before the lock, and the refused code must not be consumed.
func TestRecoveryLockedRefusesBeforeConsuming(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.newRecovery(t)[0]
	x := f.recoveryChallenge(t, "login")
	var locked service.Locked
	for range f.client.PinPolicy.MaxAttempts {
		_, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, "AAAAA-AAAAA")
		if err == nil {
			t.Fatal("wrong code accepted")
		}
	}
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, x.ID, code); !errors.As(err, &locked) {
		t.Fatalf("correct code while locked: err = %v, want Locked", err)
	}
	f.now = f.now.Add(time.Duration(f.client.PinPolicy.LockoutSec)*time.Second + time.Second)
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, code); err != nil {
		t.Fatalf("code after the lock passed: %v (it must not have been consumed)", err)
	}
}

// Why: a recovery code must never complete a PIN challenge (the token would claim amr pin),
// and a PIN must never complete a recovery challenge. The refused call must not spend the code
// or touch the codes' failure counter.
func TestRecoveryFactorBinding(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.newRecovery(t)[0]
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	pc, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, pc.ID, code); !errors.Is(err, service.ErrWrongFactor) {
		t.Fatalf("code on pin challenge: err = %v, want ErrWrongFactor", err)
	}
	st, err := f.svc.Factors.RecoveryState(ctx, f.client.ID, "u1")
	if err != nil || st.FailedCount != 0 || st.Left != 10 {
		t.Fatalf("state = %+v err=%v, want untouched", st, err)
	}
	rc := f.recoveryChallenge(t, "login")
	if _, err := f.svc.VerifyPIN(ctx, f.client, rc.ID, "493817"); !errors.Is(err, service.ErrWrongFactor) {
		t.Fatalf("pin on recovery challenge: err = %v, want ErrWrongFactor", err)
	}
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, f.recoveryChallenge(t, "login").ID, code); err != nil {
		t.Fatalf("code after refused cross-factor calls: %v", err)
	}
}

// Why: codes are bound to their client and subject. A code leaked from one subject, or from
// the same subjectId under another client, must not open anything else.
func TestRecoveryCodesBoundToClientAndSubject(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.newRecovery(t)[0]
	if _, err := f.svc.GenerateRecoveryCodes(ctx, f.client, "u2"); err != nil {
		t.Fatal(err)
	}
	other, _, err := f.svc.Clients.Create(ctx, client.CreateInput{Name: "bank", RPID: "bank.example", Origins: []string{"https://bank.example"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GenerateRecoveryCodes(ctx, other, "u1"); err != nil {
		t.Fatal(err)
	}
	u2, _, err := f.svc.BeginChallenge(ctx, f.client, "u2", "login", challenge.FactorRecoveryCode)
	if err != nil {
		t.Fatal(err)
	}
	var vf service.VerificationFailed
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, u2.ID, code); !errors.As(err, &vf) {
		t.Fatalf("u1's code on u2: err = %v, want VerificationFailed", err)
	}
	oc, _, err := f.svc.BeginChallenge(ctx, other, "u1", "login", challenge.FactorRecoveryCode)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.VerifyRecoveryCode(ctx, other, oc.ID, code); !errors.As(err, &vf) {
		t.Fatalf("client A's code under client B: err = %v, want VerificationFailed", err)
	}
}

// Why: ListFactors is called on every sign-in screen; one Query per subject, not one call per factor.
func TestListFactorsOneCall(t *testing.T) {
	f, counter := newCountingFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	f.newRecovery(t)
	counter.Reset()
	view, err := f.svc.ListFactors(ctx, f.client, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if !view.PIN || view.RecoveryCodesLeft != 10 || len(view.WebAuthn) != 0 {
		t.Fatalf("view = %+v", view)
	}
	if n := counter.Total(); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
}

// Why: the state is read once before use; a second read after use only repeated the answer
// (left-1) at the cost of a Query on every verify.
func TestVerifyRecoveryCodeReadsStateOnce(t *testing.T) {
	f, counter := newCountingFixture(t)
	code := f.newRecovery(t)[0]
	ch := f.recoveryChallenge(t, "login")
	counter.Reset()
	_, left, err := f.svc.VerifyRecoveryCode(context.Background(), f.client, ch.ID, code)
	if err != nil {
		t.Fatal(err)
	}
	if left != 9 {
		t.Fatalf("left = %d, want 9", left)
	}
	if n := counter.Count("Query"); n != 1 {
		t.Fatalf("Query calls = %d, want 1", n)
	}
}

// raceOneToken runs verify twice at once and checks that exactly one call returned a token
// and the other returned an error and no token.
func raceOneToken(t *testing.T, verify func(i int) (service.Token, error)) {
	t.Helper()
	var wg sync.WaitGroup
	toks := make([]service.Token, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			toks[i], errs[i] = verify(i)
		}()
	}
	wg.Wait()
	won := 0
	for i := range 2 {
		switch {
		case errs[i] == nil && toks[i].Token != "":
			won++
		case errs[i] == nil || toks[i].Token != "":
			t.Fatalf("call %d: token=%t err=%v, want a token or an error, not both or neither", i, toks[i].Token != "", errs[i])
		}
	}
	if won != 1 {
		t.Fatalf("%d tokens, want exactly 1 (errs %v)", won, errs)
	}
}

// Why: the challenge is completed, reset and signed concurrently. Two callers holding the
// same challenge and the right PIN must still get one token between them.
func TestVerifyPINOneTokenUnderRace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	ch, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	raceOneToken(t, func(int) (service.Token, error) {
		return f.svc.VerifyPIN(ctx, f.client, ch.ID, "493817")
	})
}

// Why: two different valid codes on one challenge both get past the code check, so only the
// challenge completion stands between the challenge and a second token.
func TestVerifyRecoveryCodeOneTokenUnderRace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	codes := f.newRecovery(t)
	ch := f.recoveryChallenge(t, "login")
	raceOneToken(t, func(i int) (service.Token, error) {
		tok, _, err := f.svc.VerifyRecoveryCode(ctx, f.client, ch.ID, codes[i])
		return tok, err
	})
}

// failingComplete is the real challenge store whose Complete always fails, as when a racing
// caller completed the challenge between this caller's Attempt and Complete.
type failingComplete struct {
	challenge.Store
}

func (failingComplete) Complete(context.Context, string, string, time.Time) error {
	return challenge.ErrGone
}

// Why: signing runs alongside Complete, so a token exists before we know the challenge was
// ours. If Complete fails, that token must be dropped.
func TestVerifyPINNoTokenWhenCompleteFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	ch, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.Challenges = failingComplete{f.svc.Challenges}
	tok, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "493817")
	if !errors.Is(err, challenge.ErrGone) || tok.Token != "" {
		t.Fatalf("token=%t err=%v, want no token and ErrGone", tok.Token != "", err)
	}
}

// pinUpdates enrolls subject, optionally fails one PIN attempt, then counts the UpdateItem
// calls of one correct verify.
func pinUpdates(t *testing.T, f *fixture, counter *dynamotest.Counter, subject string, failOnce bool) int {
	t.Helper()
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, subject, "493817"); err != nil {
		t.Fatal(err)
	}
	if failOnce {
		ch, _, err := f.svc.BeginChallenge(ctx, f.client, subject, "login", challenge.FactorPIN)
		if err != nil {
			t.Fatal(err)
		}
		var vf service.VerificationFailed
		if _, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "111222"); !errors.As(err, &vf) {
			t.Fatalf("wrong pin err = %v", err)
		}
	}
	ch, _, err := f.svc.BeginChallenge(ctx, f.client, subject, "login", challenge.FactorPIN)
	if err != nil {
		t.Fatal(err)
	}
	counter.Reset()
	if _, err := f.svc.VerifyPIN(ctx, f.client, ch.ID, "493817"); err != nil {
		t.Fatal(err)
	}
	return counter.Count("UpdateItem")
}

// Why: almost every verify is by a subject with no failures; resetting a counter that is
// already 0 cost a write on each of them.
func TestVerifyPINSkipsResetWhenClean(t *testing.T) {
	f, counter := newCountingFixture(t)
	clean := pinUpdates(t, f, counter, "u1", false)
	dirty := pinUpdates(t, f, counter, "u2", true)
	if clean != dirty-1 {
		t.Fatalf("UpdateItem clean=%d after-failure=%d, want clean one fewer", clean, dirty)
	}
}

// Why: the reset now runs beside the signing; it must still land, or failures from before
// a success would count towards the next lockout.
func TestVerifyPINResetsAfterFailure(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.EnrollPIN(ctx, f.client, "u1", "493817"); err != nil {
		t.Fatal(err)
	}
	for i, p := range []string{"111222", "493817"} {
		ch, _, err := f.svc.BeginChallenge(ctx, f.client, "u1", "login", challenge.FactorPIN)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.svc.VerifyPIN(ctx, f.client, ch.ID, p)
		if (err == nil) != (i == 1) {
			t.Fatalf("verify %d: err = %v", i, err)
		}
	}
	rec, err := f.svc.Factors.GetPIN(ctx, f.client.ID, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.FailedCount != 0 || rec.LockedUntil != nil {
		t.Fatalf("failedCount=%d lockedUntil=%v, want reset", rec.FailedCount, rec.LockedUntil)
	}
}
