// Package service implements the verify use cases: PIN enrollment, factor
// listing, challenges and assertion tokens.
package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	gowa "github.com/go-webauthn/webauthn/webauthn"
	"golang.org/x/sync/errgroup"

	"github.com/huy090202/auth-gate/internal/auth/challenge"
	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/auth/factor"
	"github.com/huy090202/auth-gate/internal/auth/pin"
	"github.com/huy090202/auth-gate/internal/auth/token"
	"github.com/huy090202/auth-gate/internal/auth/webauthn"
	"github.com/huy090202/auth-gate/internal/platform/id"
	"github.com/huy090202/auth-gate/internal/platform/recoverycode"
)

const (
	challengeTTL = 5 * time.Minute
	// webauthnMaxAttempts bounds assertions per challenge; passkeys are not guessable.
	webauthnMaxAttempts = 3
)

// Service wires the stores and the signer behind the verify API.
type Service struct {
	Clients    *client.Service
	Factors    factor.Store
	Challenges challenge.Store
	Signer     token.Signer
	Issuer     string
	Now        func() time.Time
}

// Token is an issued assertion token.
type Token struct {
	Token     string
	ExpiresAt time.Time
	Factor    challenge.Factor
}

// FactorsView lists what a subject has enrolled. WebAuthn is never nil.
type FactorsView struct {
	PIN               bool             `json:"pin"`
	WebAuthn          []CredentialView `json:"webauthn"`
	RecoveryCodesLeft int              `json:"recoveryCodesLeft"`
}

// CredentialView is the public view of a passkey. LastUsedAt is null until first use.
type CredentialView struct {
	CredentialID string     `json:"credentialId"`
	CreatedAt    time.Time  `json:"createdAt"`
	LastUsedAt   *time.Time `json:"lastUsedAt"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func validateIDs(ids ...string) error {
	for _, v := range ids {
		if err := id.Validate(v); err != nil {
			return err
		}
	}
	return nil
}

// EnrollPIN sets or replaces the subject's PIN and clears any lockout.
func (s *Service) EnrollPIN(ctx context.Context, c client.Client, subjectID, p string) error {
	if err := validateIDs(subjectID); err != nil {
		return err
	}
	if err := pin.Validate(p, c.PinPolicy); err != nil {
		return ErrPINRejected
	}
	rec, err := pin.Hash(p)
	if err != nil {
		return err
	}
	return s.Factors.PutPIN(ctx, c.ID, subjectID, factor.PIN{Record: rec, FailedCount: 0, LockedUntil: nil, UpdatedAt: s.now()})
}

// DeletePIN removes the subject's PIN; it is idempotent.
func (s *Service) DeletePIN(ctx context.Context, c client.Client, subjectID string) error {
	if err := validateIDs(subjectID); err != nil {
		return err
	}
	return s.Factors.DeletePIN(ctx, c.ID, subjectID)
}

// ListFactors reports the subject's enrolled factors.
func (s *Service) ListFactors(ctx context.Context, c client.Client, subjectID string) (FactorsView, error) {
	if err := validateIDs(subjectID); err != nil {
		return FactorsView{}, err
	}
	sub, err := s.Factors.Subject(ctx, c.ID, subjectID)
	if err != nil {
		return FactorsView{}, err
	}
	view := FactorsView{PIN: sub.HasPIN, WebAuthn: []CredentialView{}, RecoveryCodesLeft: sub.Recovery.Left}
	for _, cr := range sub.Credentials {
		view.WebAuthn = append(view.WebAuthn, CredentialView{
			CredentialID: cr.ID, CreatedAt: cr.CreatedAt, LastUsedAt: cr.LastUsedAt,
		})
	}
	return view, nil
}

// recoveryHash is the stored form of a code: it binds the client and the subject, and it is
// computed on the normalised code so case, spaces and the dash do not matter.
func recoveryHash(clientID, subjectID, code string) string {
	sum := sha256.Sum256([]byte(clientID + "|" + subjectID + "|" + recoverycode.Normalise(code)))
	return hex.EncodeToString(sum[:])
}

// GenerateRecoveryCodes replaces the subject's recovery codes with a new set and returns it.
// The codes are shown only here; the old ones stop working at once. A lost race with another
// regeneration is factor.ErrConflict.
func (s *Service) GenerateRecoveryCodes(ctx context.Context, c client.Client, subjectID string) ([]string, error) {
	if err := validateIDs(subjectID); err != nil {
		return nil, err
	}
	codes, err := recoverycode.New()
	if err != nil {
		return nil, err
	}
	hashes := make([]string, len(codes))
	for i, code := range codes {
		hashes[i] = recoveryHash(c.ID, subjectID, code)
	}
	if err := s.Factors.ReplaceRecoveryCodes(ctx, c.ID, subjectID, hashes); err != nil {
		return nil, err
	}
	return codes, nil
}

// DeleteRecoveryCodes removes the subject's recovery codes; it is idempotent.
func (s *Service) DeleteRecoveryCodes(ctx context.Context, c client.Client, subjectID string) error {
	if err := validateIDs(subjectID); err != nil {
		return err
	}
	return s.Factors.DeleteRecoveryCodes(ctx, c.ID, subjectID)
}

// lockedPIN loads the subject's PIN and reports an active lock as Locked.
func (s *Service) lockedPIN(ctx context.Context, clientID, subjectID string, now time.Time) error {
	p, err := s.Factors.GetPIN(ctx, clientID, subjectID)
	if errors.Is(err, factor.ErrNotFound) {
		return ErrFactorNotFound
	}
	if err != nil {
		return err
	}
	if p.LockedUntil != nil && p.LockedUntil.After(now) {
		return Locked{Until: *p.LockedUntil}
	}
	return nil
}

// BeginChallenge opens a single-use challenge for purpose. The assertion
// options are returned only for webauthn; they are nil for pin.
func (s *Service) BeginChallenge(ctx context.Context, c client.Client, subjectID, purpose string, f challenge.Factor) (challenge.Challenge, *protocol.CredentialAssertion, error) {
	if err := validateIDs(subjectID, purpose); err != nil {
		return challenge.Challenge{}, nil, err
	}
	now := s.now()
	ch := challenge.Challenge{
		ID: id.New(), ClientID: c.ID, SubjectID: subjectID, Purpose: purpose, Factor: f,
		Status: challenge.StatusPending, Attempts: 0, ExpiresAt: now.Add(challengeTTL), CreatedAt: now,
	}
	switch f {
	case challenge.FactorPIN:
		if err := s.lockedPIN(ctx, c.ID, subjectID, now); err != nil {
			return challenge.Challenge{}, nil, err
		}
		ch.MaxAttempts = c.PinPolicy.MaxAttempts
	case challenge.FactorWebAuthn:
		creds, err := s.Factors.ListCredentials(ctx, c.ID, subjectID)
		if err != nil {
			return challenge.Challenge{}, nil, err
		}
		if len(creds) == 0 {
			return challenge.Challenge{}, nil, ErrFactorNotFound
		}
		wa, err := webauthn.For(c)
		if err != nil {
			return challenge.Challenge{}, nil, err
		}
		assertion, session, err := wa.BeginLogin(webauthn.NewUser(subjectID, "", creds))
		if err != nil {
			return challenge.Challenge{}, nil, fmt.Errorf("begin login: %w", err)
		}
		if ch.Session, err = json.Marshal(session); err != nil {
			return challenge.Challenge{}, nil, err
		}
		ch.MaxAttempts = webauthnMaxAttempts
		if err := s.Challenges.Create(ctx, ch); err != nil {
			return challenge.Challenge{}, nil, err
		}
		return ch, assertion, nil
	case challenge.FactorRecoveryCode:
		st, err := s.Factors.RecoveryState(ctx, c.ID, subjectID)
		if err != nil {
			return challenge.Challenge{}, nil, err
		}
		if st.Left == 0 {
			return challenge.Challenge{}, nil, ErrFactorNotFound
		}
		if st.LockedUntil != nil && st.LockedUntil.After(now) {
			return challenge.Challenge{}, nil, Locked{Until: *st.LockedUntil}
		}
		ch.MaxAttempts = c.PinPolicy.MaxAttempts
	default:
		return challenge.Challenge{}, nil, ErrWrongFactor
	}
	if err := s.Challenges.Create(ctx, ch); err != nil {
		return challenge.Challenge{}, nil, err
	}
	return ch, nil, nil
}

// VerifyPIN spends one attempt on the challenge and, on a correct PIN,
// completes it and issues the assertion token.
func (s *Service) VerifyPIN(ctx context.Context, c client.Client, challengeID, p string) (Token, error) {
	if err := validateIDs(challengeID); err != nil {
		return Token{}, err
	}
	now := s.now()
	ch, err := s.Challenges.Attempt(ctx, c.ID, challengeID, now)
	if err != nil {
		return Token{}, err
	}
	if ch.Factor != challenge.FactorPIN {
		return Token{}, ErrWrongFactor
	}
	rec, err := s.Factors.GetPIN(ctx, c.ID, ch.SubjectID)
	if errors.Is(err, factor.ErrNotFound) {
		return Token{}, ErrFactorNotFound
	}
	if err != nil {
		return Token{}, err
	}
	if rec.LockedUntil != nil && rec.LockedUntil.After(now) {
		return Token{}, Locked{Until: *rec.LockedUntil}
	}
	if !rec.Record.Verify(p) {
		lockout := time.Duration(c.PinPolicy.LockoutSec) * time.Second
		_, until, err := s.Factors.RecordPINFailure(ctx, c.ID, ch.SubjectID, c.PinPolicy.MaxAttempts, lockout, now)
		if errors.Is(err, factor.ErrNotFound) {
			return Token{}, ErrFactorNotFound
		}
		if err != nil {
			return Token{}, err
		}
		if until != nil {
			return Token{}, Locked{Until: *until}
		}
		return Token{}, VerificationFailed{AttemptsRemaining: ch.MaxAttempts - ch.Attempts}
	}
	var reset func(context.Context) error
	if rec.FailedCount != 0 || rec.LockedUntil != nil {
		reset = func(ctx context.Context) error { return s.Factors.ResetPINFailures(ctx, c.ID, ch.SubjectID) }
	}
	return s.finish(ctx, c, ch, now, reset, "reset pin failures")
}

// VerifyRecoveryCode spends one attempt on the challenge and, on a correct unused code,
// consumes the code, completes the challenge and issues the assertion token. It also returns
// how many codes the subject has left. The code is never logged or returned in an error.
func (s *Service) VerifyRecoveryCode(ctx context.Context, c client.Client, challengeID, code string) (Token, int, error) {
	if err := validateIDs(challengeID); err != nil {
		return Token{}, 0, err
	}
	now := s.now()
	ch, err := s.Challenges.Attempt(ctx, c.ID, challengeID, now)
	if err != nil {
		return Token{}, 0, err
	}
	if ch.Factor != challenge.FactorRecoveryCode {
		return Token{}, 0, ErrWrongFactor
	}
	st, err := s.Factors.RecoveryState(ctx, c.ID, ch.SubjectID)
	if err != nil {
		return Token{}, 0, err
	}
	if st.Left == 0 {
		return Token{}, 0, ErrFactorNotFound
	}
	if st.LockedUntil != nil && st.LockedUntil.After(now) {
		return Token{}, 0, Locked{Until: *st.LockedUntil}
	}
	ok, err := s.Factors.UseRecoveryCode(ctx, c.ID, ch.SubjectID, recoveryHash(c.ID, ch.SubjectID, code))
	if err != nil {
		return Token{}, 0, err
	}
	if !ok {
		lockout := time.Duration(c.PinPolicy.LockoutSec) * time.Second
		_, until, err := s.Factors.RecordRecoveryFailure(ctx, c.ID, ch.SubjectID, c.PinPolicy.MaxAttempts, lockout, now)
		if err != nil {
			return Token{}, 0, err
		}
		if until != nil {
			return Token{}, 0, Locked{Until: *until}
		}
		return Token{}, 0, VerificationFailed{AttemptsRemaining: ch.MaxAttempts - ch.Attempts}
	}
	// The code is spent. If Complete or issue fails from here on, the caller gets an error and
	// the code stays spent; the subject keeps the other codes. We do not put it back: a re-put
	// could resurrect a code across a regeneration.
	var reset func(context.Context) error
	if st.FailedCount != 0 || st.LockedUntil != nil {
		reset = func(ctx context.Context) error { return s.Factors.ResetRecoveryFailures(ctx, c.ID, ch.SubjectID) }
	}
	left := st.Left - 1
	tok, err := s.finish(ctx, c, ch, now, reset, "reset recovery failures")
	if err != nil {
		return Token{}, 0, err
	}
	return tok, left, nil
}

// VerifyWebAuthn spends one attempt on the challenge and, on a valid
// assertion, completes it, records the credential use and issues the token.
func (s *Service) VerifyWebAuthn(ctx context.Context, c client.Client, challengeID string, body []byte) (Token, error) {
	if err := validateIDs(challengeID); err != nil {
		return Token{}, err
	}
	now := s.now()
	ch, err := s.Challenges.Attempt(ctx, c.ID, challengeID, now)
	if err != nil {
		return Token{}, err
	}
	if ch.Factor != challenge.FactorWebAuthn {
		return Token{}, ErrWrongFactor
	}
	failed := VerificationFailed{AttemptsRemaining: ch.MaxAttempts - ch.Attempts}
	var session gowa.SessionData
	if err := json.Unmarshal(ch.Session, &session); err != nil {
		return Token{}, fmt.Errorf("challenge session: %w", err)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(body))
	if err != nil {
		return Token{}, failed
	}
	creds, err := s.Factors.ListCredentials(ctx, c.ID, ch.SubjectID)
	if err != nil {
		return Token{}, err
	}
	wa, err := webauthn.For(c)
	if err != nil {
		return Token{}, err
	}
	user := webauthn.NewUser(ch.SubjectID, "", creds)
	cred, err := wa.ValidateLogin(user, session, parsed)
	if err != nil || cred.Authenticator.CloneWarning {
		return Token{}, failed
	}
	use := func(ctx context.Context) error {
		return s.Factors.UpdateCredentialUse(ctx, c.ID, ch.SubjectID, webauthn.EncodeID(cred.ID), cred.Authenticator.SignCount, cred.Flags.BackupState, now)
	}
	return s.finish(ctx, c, ch, now, use, "update credential use")
}

// BeginRegistration opens a five-minute passkey registration. The subject's
// existing credentials are excluded.
func (s *Service) BeginRegistration(ctx context.Context, c client.Client, subjectID, displayName string) (challenge.Registration, *protocol.CredentialCreation, error) {
	if err := validateIDs(subjectID); err != nil {
		return challenge.Registration{}, nil, err
	}
	if len(subjectID) > webauthn.MaxUserIDLen {
		return challenge.Registration{}, nil, id.ErrInvalid
	}
	creds, err := s.Factors.ListCredentials(ctx, c.ID, subjectID)
	if err != nil {
		return challenge.Registration{}, nil, err
	}
	wa, err := webauthn.For(c)
	if err != nil {
		return challenge.Registration{}, nil, err
	}
	user := webauthn.NewUser(subjectID, displayName, creds)
	exclusions := gowa.Credentials(user.WebAuthnCredentials()).CredentialDescriptors()
	creation, session, err := wa.BeginRegistration(user, gowa.WithExclusions(exclusions))
	if err != nil {
		return challenge.Registration{}, nil, fmt.Errorf("begin registration: %w", err)
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return challenge.Registration{}, nil, err
	}
	reg := challenge.Registration{
		ID: id.New(), ClientID: c.ID, SubjectID: subjectID, DisplayName: displayName,
		Session: raw, ExpiresAt: s.now().Add(challengeTTL),
	}
	if err := s.Challenges.PutRegistration(ctx, reg); err != nil {
		return challenge.Registration{}, nil, err
	}
	return reg, creation, nil
}

// FinishRegistration consumes the registration and stores the verified
// credential, returning its base64url ID.
func (s *Service) FinishRegistration(ctx context.Context, c client.Client, registrationID string, body []byte) (string, error) {
	if err := validateIDs(registrationID); err != nil {
		return "", err
	}
	now := s.now()
	reg, err := s.Challenges.TakeRegistration(ctx, c.ID, registrationID, now)
	if err != nil {
		return "", err
	}
	var session gowa.SessionData
	if err := json.Unmarshal(reg.Session, &session); err != nil {
		return "", fmt.Errorf("registration session: %w", err)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRegistrationFailed, err)
	}
	wa, err := webauthn.For(c)
	if err != nil {
		return "", err
	}
	wc, err := wa.CreateCredential(webauthn.NewUser(reg.SubjectID, reg.DisplayName, nil), session, parsed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRegistrationFailed, err)
	}
	fc := webauthn.ToCredential(wc, reg.DisplayName, now)
	if len(fc.ID) > webauthn.MaxIDLen {
		return "", fmt.Errorf("%w: credential id too long", ErrRegistrationFailed)
	}
	if err := s.Factors.PutCredential(ctx, c.ID, reg.SubjectID, fc); err != nil {
		return "", err
	}
	return fc.ID, nil
}

// DeleteCredential removes one of the subject's passkeys; it is idempotent.
func (s *Service) DeleteCredential(ctx context.Context, c client.Client, subjectID, credentialID string) error {
	if err := validateIDs(subjectID, credentialID); err != nil {
		return err
	}
	return s.Factors.DeleteCredential(ctx, c.ID, subjectID, credentialID)
}

// finish runs the tail of a correct verify concurrently: it completes the challenge, runs side
// (a bookkeeping write; nil for none) and signs the token. The token is released only when
// Complete succeeded, so one challenge still yields at most one token. A side error is logged
// and never costs the caller the token. side gets a context detached from cancellation, so a
// caller that goes away once the challenge is consumed does not cut the write.
func (s *Service) finish(ctx context.Context, c client.Client, ch challenge.Challenge, now time.Time, side func(context.Context) error, sideName string) (Token, error) {
	var (
		g                     errgroup.Group
		tok                   Token
		completeErr, issueErr error
	)
	g.Go(func() error {
		completeErr = s.Challenges.Complete(ctx, c.ID, ch.ID, now)
		return nil
	})
	if side != nil {
		g.Go(func() error {
			if err := side(context.WithoutCancel(ctx)); err != nil {
				slog.Error(sideName, "client", c.ID, "err", err)
			}
			return nil
		})
	}
	g.Go(func() error {
		tok, issueErr = s.issue(ctx, c, ch, now)
		return nil
	})
	_ = g.Wait()
	if completeErr != nil {
		return Token{}, completeErr
	}
	if issueErr != nil {
		return Token{}, issueErr
	}
	return tok, nil
}

func (s *Service) issue(ctx context.Context, c client.Client, ch challenge.Challenge, now time.Time) (Token, error) {
	exp := now.Add(time.Duration(c.TokenTTLSec) * time.Second)
	tok, err := token.Issue(ctx, s.Signer, token.Claims{
		Issuer: s.Issuer, Subject: ch.SubjectID, Audience: c.ID, Purpose: ch.Purpose, JTI: ch.ID,
		AMR: []string{string(ch.Factor)}, IssuedAt: now, ExpiresAt: exp,
	})
	if err != nil {
		return Token{}, err
	}
	return Token{Token: tok, ExpiresAt: exp, Factor: ch.Factor}, nil
}

// CreateClient registers a client and returns it with its first raw access
// key. An invalid input wraps client.ErrInvalid.
func (s *Service) CreateClient(ctx context.Context, in client.CreateInput) (client.Client, string, error) {
	return s.Clients.Create(ctx, in)
}

// GetClient returns a client by id; an unknown id is client.ErrNotFound.
func (s *Service) GetClient(ctx context.Context, clientID string) (client.Client, error) {
	if err := validateIDs(clientID); err != nil {
		return client.Client{}, err
	}
	return s.Clients.Get(ctx, clientID)
}

// UpdateClient applies a patch to a client and returns the stored result.
func (s *Service) UpdateClient(ctx context.Context, clientID string, p client.Patch) (client.Client, error) {
	if err := validateIDs(clientID); err != nil {
		return client.Client{}, err
	}
	return s.Clients.Update(ctx, clientID, p)
}

// ListClients returns one page of client summaries and the next cursor.
func (s *Service) ListClients(ctx context.Context, cursor string) ([]client.Summary, string, error) {
	return s.Clients.List(ctx, cursor)
}

// ListOwnerClients returns one page of a tenant's clients and the next cursor.
// A tenant id that is not a canonical ULID is id.ErrInvalid.
func (s *Service) ListOwnerClients(ctx context.Context, tenantID, cursor string) ([]client.Summary, string, error) {
	if err := id.ValidateULID(tenantID); err != nil {
		return nil, "", err
	}
	return s.Clients.ListOwned(ctx, tenantID, cursor)
}

// DisableClient stops the client's keys from authenticating.
func (s *Service) DisableClient(ctx context.Context, clientID string) (client.Client, error) {
	if err := validateIDs(clientID); err != nil {
		return client.Client{}, err
	}
	return s.Clients.Disable(ctx, clientID, client.ByOperator)
}

// EnableClient lets the client's keys authenticate again.
func (s *Service) EnableClient(ctx context.Context, clientID string) (client.Client, error) {
	if err := validateIDs(clientID); err != nil {
		return client.Client{}, err
	}
	return s.Clients.Enable(ctx, clientID, client.ByOperator)
}

// RevokePreviousKeys ends the grace of every replaced key and returns how many were still valid.
func (s *Service) RevokePreviousKeys(ctx context.Context, clientID string) (int, error) {
	if err := validateIDs(clientID); err != nil {
		return 0, err
	}
	return s.Clients.RevokePreviousKeys(ctx, clientID)
}

// RotateClientKey issues a new access key; previous keys keep working for 24 h.
func (s *Service) RotateClientKey(ctx context.Context, clientID string) (string, error) {
	if err := validateIDs(clientID); err != nil {
		return "", err
	}
	return s.rotate(ctx, clientID)
}

// rotate runs client.Service.RotateKey. A delete that lands inside the rotate
// removes the key items the rotate is expiring, which fails with a generic
// error; a client that is gone afterwards is reported as client.ErrNotFound.
func (s *Service) rotate(ctx context.Context, clientID string) (string, error) {
	key, err := s.Clients.RotateKey(ctx, clientID)
	if err != nil && !errors.Is(err, client.ErrNotFound) {
		if _, gerr := s.Clients.Get(ctx, clientID); errors.Is(gerr, client.ErrNotFound) {
			return "", client.ErrNotFound
		}
	}
	return key, err
}

// DeleteClient soft-deletes any client: its keys stop at once and it leaves every list.
func (s *Service) DeleteClient(ctx context.Context, clientID string) error {
	if err := validateIDs(clientID); err != nil {
		return err
	}
	return s.Clients.Delete(ctx, clientID)
}

// GetOwner returns a tenant's counters; an unknown tenant has the defaults.
// A tenant id that is not a canonical ULID is id.ErrInvalid.
func (s *Service) GetOwner(ctx context.Context, tenantID string) (client.Owner, error) {
	if err := id.ValidateULID(tenantID); err != nil {
		return client.Owner{}, err
	}
	return s.Clients.GetOwner(ctx, tenantID)
}

// GetOwners returns the counters of up to 50 tenants, one per id in the order given;
// a tenant with no owner item has the defaults. A tenant id that is not a canonical ULID is id.ErrInvalid; a count
// outside 1 to 50 is client.ErrInvalid.
func (s *Service) GetOwners(ctx context.Context, ids []string) ([]client.Owner, error) {
	for _, t := range ids {
		if err := id.ValidateULID(t); err != nil {
			return nil, err
		}
	}
	return s.Clients.GetOwners(ctx, ids)
}

// SetQuota sets how many clients a tenant may own.
func (s *Service) SetQuota(ctx context.Context, tenantID string, quota int) (client.Owner, error) {
	if err := id.ValidateULID(tenantID); err != nil {
		return client.Owner{}, err
	}
	return s.Clients.SetQuota(ctx, tenantID, quota)
}

// SuspendOwner refuses the tenant's writes and, within the owner cache TTL, its keys.
func (s *Service) SuspendOwner(ctx context.Context, tenantID string) (client.Owner, error) {
	if err := id.ValidateULID(tenantID); err != nil {
		return client.Owner{}, err
	}
	return s.Clients.Suspend(ctx, tenantID)
}

// UnsuspendOwner lifts a suspension.
func (s *Service) UnsuspendOwner(ctx context.Context, tenantID string) (client.Owner, error) {
	if err := id.ValidateULID(tenantID); err != nil {
		return client.Owner{}, err
	}
	return s.Clients.Unsuspend(ctx, tenantID)
}

// PurgeSubject deletes the subject's PIN, every passkey and the recovery codes
// (with their RCMETA) of an existing client. Pending challenges die by TTL.
func (s *Service) PurgeSubject(ctx context.Context, clientID, subjectID string) error {
	if err := validateIDs(clientID, subjectID); err != nil {
		return err
	}
	if _, err := s.Clients.Get(ctx, clientID); err != nil {
		return err
	}
	return s.Factors.PurgeSubject(ctx, clientID, subjectID)
}
