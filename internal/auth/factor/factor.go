// Package factor stores a subject's second factors: one PIN and any number of
// WebAuthn credentials, all under the subject's partition.
package factor

import (
	"context"
	"errors"
	"time"

	"github.com/huy090202/auth-gate/internal/auth/pin"
)

// ErrNotFound is returned when a PIN or credential item does not exist.
var ErrNotFound = errors.New("factor: not found")

// ErrConflict is returned when a versioned write lost a race with another writer.
var ErrConflict = errors.New("factor: conflict")

// RecoveryState is what a subject has left of its recovery codes.
type RecoveryState struct {
	Left        int
	FailedCount int
	LockedUntil *time.Time
}

// SubjectFactors is everything a subject has enrolled, read from its partition in one query.
type SubjectFactors struct {
	HasPIN bool
	// Credentials is never nil.
	Credentials []Credential
	Recovery    RecoveryState
}

// PIN is a subject's stored PIN with its lockout state.
type PIN struct {
	Record      pin.Record
	FailedCount int
	LockedUntil *time.Time
	UpdatedAt   time.Time
}

// Credential is a registered WebAuthn passkey.
type Credential struct {
	ID          string
	PublicKey   []byte
	SignCount   uint32
	AAGUID      []byte
	Transports  []string
	DisplayName string
	// BackupEligible and BackupState are the authenticator flags go-webauthn checks on login.
	BackupEligible bool
	BackupState    bool
	CreatedAt      time.Time
	LastUsedAt     *time.Time
}

// Store persists PIN and credential items.
type Store interface {
	PutPIN(ctx context.Context, clientID, subjectID string, p PIN) error
	// GetPIN returns ErrNotFound when the subject has no PIN.
	GetPIN(ctx context.Context, clientID, subjectID string) (PIN, error)
	// DeletePIN is idempotent.
	DeletePIN(ctx context.Context, clientID, subjectID string) error
	// RecordPINFailure counts a failed attempt and returns the post-increment
	// count. Reaching maxAttempts sets lockedUntil to now+lockout and resets
	// the stored count to 0; lockedUntil is nil otherwise. It returns
	// ErrNotFound when the subject has no PIN.
	RecordPINFailure(ctx context.Context, clientID, subjectID string, maxAttempts int, lockout time.Duration, now time.Time) (failedCount int, lockedUntil *time.Time, err error)
	// ResetPINFailures zeroes the count and clears the lock.
	ResetPINFailures(ctx context.Context, clientID, subjectID string) error
	PutCredential(ctx context.Context, clientID, subjectID string, c Credential) error
	// ListCredentials never returns a nil slice on success.
	ListCredentials(ctx context.Context, clientID, subjectID string) ([]Credential, error)
	GetCredential(ctx context.Context, clientID, subjectID, credentialID string) (Credential, error)
	// UpdateCredentialUse records a login: the new sign count, backup state and time. The
	// stored count never goes down: a write with a count not above it is a no-op (nil), unless
	// the count is 0 (an authenticator without a counter), which always writes. It returns
	// ErrNotFound when the credential is gone.
	UpdateCredentialUse(ctx context.Context, clientID, subjectID, credentialID string, signCount uint32, backupState bool, now time.Time) error
	DeleteCredential(ctx context.Context, clientID, subjectID, credentialID string) error
	// ReplaceRecoveryCodes deletes every RC# item and puts one per hash, bumping RCMETA.version
	// in one transaction conditioned on the version read; a lost race returns ErrConflict.
	// It also zeroes failedCount and clears lockedUntil. The hashes are made by the caller.
	ReplaceRecoveryCodes(ctx context.Context, clientID, subjectID string, hashes []string) error
	// DeleteRecoveryCodes removes every RC# item and RCMETA in one transaction; idempotent.
	DeleteRecoveryCodes(ctx context.Context, clientID, subjectID string) error
	// UseRecoveryCode deletes RC#<hash> on attribute_exists; false when it was not there.
	UseRecoveryCode(ctx context.Context, clientID, subjectID, hash string) (bool, error)
	// CountRecoveryCodes counts RC# items only (Select COUNT); it does not read RCMETA.
	CountRecoveryCodes(ctx context.Context, clientID, subjectID string) (int, error)
	// Subject reads the whole partition with one paged Query: PIN presence, passkeys, and the
	// recovery state. An unknown subject is the zero value with empty Credentials.
	Subject(ctx context.Context, clientID, subjectID string) (SubjectFactors, error)
	// RecoveryState counts RC# items and reads RCMETA from one Query (begins_with "RC").
	RecoveryState(ctx context.Context, clientID, subjectID string) (RecoveryState, error)
	// RecordRecoveryFailure mirrors RecordPINFailure on RCMETA: post-increment count; reaching
	// maxAttempts sets lockedUntil = now+lockout and resets the count to 0.
	RecordRecoveryFailure(ctx context.Context, clientID, subjectID string, maxAttempts int, lockout time.Duration, now time.Time) (failedCount int, lockedUntil *time.Time, err error)
	// ResetRecoveryFailures zeroes failedCount and clears lockedUntil on RCMETA (no-op if absent).
	ResetRecoveryFailures(ctx context.Context, clientID, subjectID string) error
	// PurgeSubject deletes every item under the subject's partition.
	PurgeSubject(ctx context.Context, clientID, subjectID string) error
}
