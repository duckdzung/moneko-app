// Package auth holds the username/password account and session use cases:
// register, login, authenticate (resolve the owner's ledger) and logout.
//
// It owns the narrow persistence port Store and imports no HTTP framework,
// ORM or telemetry. The service never logs; passwords, password hashes and
// session tokens exist only inside a call and are never put in an error.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// DefaultSessionTTL is the session lifetime when Options.SessionTTL is unset.
const DefaultSessionTTL = 24 * time.Hour

// HashSlots is the number of Argon2id computations this process runs at once.
// Each slot holds hashMemoryKiB KiB while it runs.
const HashSlots = 2

// tokenBytes is the entropy of one opaque session token. Only its SHA-256
// digest is ever handed to the store.
const tokenBytes = 32

// Clock supplies the current instant; tests pass a fixed one.
type Clock func(ctx context.Context) time.Time

// randReader is the randomness source; production uses crypto/rand.
type randReader interface {
	Read(p []byte) (n int, err error)
}

// Store is the persistence port. The service passes only normalized usernames,
// PHC password hashes and 32-byte session digests. Implementations report
// known outcomes with sentinel errors matching the service's own values
// (ErrUsernameTaken, ErrUnknownUser, ErrSessionInvalid); any other error is
// treated as a store failure and wrapped with ErrStore.
//
// Session validity is half-open: a session is live while expires > now.
type Store interface {
	// Provision creates the account and its one private ledger atomically.
	// catalog is used as given; nil or empty means no categories.
	Provision(ctx context.Context, username, passwordHash, businessDay string, catalog []domain.Category) (accountID, ledgerID string, err error)
	// Credential returns the stored PHC hash and ledger of a normalized username.
	Credential(ctx context.Context, username string) (accountID, passwordHash, ledgerID string, err error)
	// CreateSession stores one session digest for an account.
	CreateSession(ctx context.Context, accountID string, digest []byte, now, expires time.Time) error
	// Session resolves a live session digest; missing, expired and revoked are one error.
	Session(ctx context.Context, digest []byte, now time.Time) (accountID, ledgerID string, err error)
	// RevokeSession revokes a session and reports whether this call did it.
	RevokeSession(ctx context.Context, digest []byte, now time.Time) (bool, error)
}

// ErrUnknownUser is the sentinel a Store returns from Credential for an
// unknown username. Login turns it into ErrInvalidCredentials.
var ErrUnknownUser = errors.New("unknown user")

// Options configure the service. The zero value is valid.
type Options struct {
	// SessionTTL is the session lifetime; <= 0 selects DefaultSessionTTL.
	SessionTTL time.Duration
}

// Account is a registered user and the private ledger that owns its data.
type Account struct {
	ID       string
	Username string
	LedgerID string
}

// Session is the result of a login. Token is the opaque credential to hand to
// the client exactly once; it is not stored and cannot be recovered.
type Session struct {
	Token     string
	AccountID string
	LedgerID  string
	ExpiresAt time.Time
}

// Service is the auth use cases over one Store. It is safe for concurrent use.
type Service struct {
	store  Store
	clock  Clock
	ttl    time.Duration
	random randReader
	slots  chan struct{}
	dummy  string
}

// New builds a Service. It derives one dummy password hash with a random
// salt, used to give unknown-username logins the same hashing work as real
// ones. A nil store or clock is ErrInvalidConfig; a randomness failure is
// returned as is. The dummy hash uses a random salt, so two processes never
// share it.
func New(store Store, clock Clock, opts Options) (*Service, error) {
	if store == nil || clock == nil {
		return nil, ErrInvalidConfig
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	random := rand.Reader
	dummy, err := hashPassword("", random)
	if err != nil {
		return nil, fmt.Errorf("auth: derive dummy hash: %w", err)
	}
	return &Service{
		store:  store,
		clock:  clock,
		ttl:    ttl,
		random: random,
		slots:  make(chan struct{}, HashSlots),
		dummy:  dummy,
	}, nil
}

// Register creates an account and its one private ledger. It never creates a
// session and seeds no balance or transaction. businessDay is the ledger's
// opening business day; catalog is optional and is not defaulted.
func (s *Service) Register(ctx context.Context, username, password, businessDay string, catalog []domain.Category) (Account, error) {
	normalized, err := NormalizeUsername(username)
	if err != nil {
		return Account{}, err
	}
	if !ValidPassword(password) {
		return Account{}, ErrInvalidPassword
	}
	passwordHash, err := hash(s, ctx, func() (string, error) { return hashPassword(password, s.random) })
	if err != nil {
		return Account{}, err
	}
	accountID, ledgerID, err := s.store.Provision(ctx, normalized, passwordHash, businessDay, catalog)
	switch {
	case errors.Is(err, ErrUsernameTaken):
		return Account{}, ErrUsernameTaken
	case err != nil:
		return Account{}, storeErr(err)
	}
	return Account{ID: accountID, Username: normalized, LedgerID: ledgerID}, nil
}

// Login verifies the credentials and creates one session. Unknown username and
// wrong password both return ErrInvalidCredentials after one hashing pass.
func (s *Service) Login(ctx context.Context, username, password string) (Session, error) {
	normalized, err := NormalizeUsername(username)
	if err != nil {
		// Same hashing work as any other failed login.
		if err := dummyPass(s, ctx); err != nil {
			return Session{}, err
		}
		return Session{}, ErrInvalidCredentials
	}
	accountID, stored, ledgerID, err := s.store.Credential(ctx, normalized)
	if err != nil && !errors.Is(err, ErrUnknownUser) {
		return Session{}, storeErr(err)
	}
	// An unknown username is never reported here; it only skips verification.
	known := err == nil
	if !ValidPassword(password) {
		known = false
	}
	// Exactly one Argon2id pass inside the slot, whichever the outcome is.
	if !known {
		if err := dummyPass(s, ctx); err != nil {
			return Session{}, err
		}
		return Session{}, ErrInvalidCredentials
	}
	ok, err := hash(s, ctx, func() (bool, error) { return verifyPassword(password, stored), nil })
	if err != nil {
		return Session{}, err
	}
	if !ok {
		return Session{}, ErrInvalidCredentials
	}
	return s.openSession(ctx, accountID, ledgerID)
}

// openSession mints the opaque token and stores only its digest.
func (s *Service) openSession(ctx context.Context, accountID, ledgerID string) (Session, error) {
	raw := make([]byte, tokenBytes)
	// ReadFull: a source that fills partially must not yield a partly zero token.
	if _, err := io.ReadFull(s.random, raw); err != nil {
		return Session{}, fmt.Errorf("auth: generate session token: %w", err)
	}
	now := s.clock(ctx)
	expires := now.Add(s.ttl)
	if err := s.store.CreateSession(ctx, accountID, digestOf(raw), now, expires); err != nil {
		return Session{}, storeErr(err)
	}
	return Session{
		Token:     base64.RawURLEncoding.EncodeToString(raw),
		AccountID: accountID,
		LedgerID:  ledgerID,
		ExpiresAt: expires,
	}, nil
}

// Authenticate resolves a session token to its account and private ledger.
// A missing, malformed, expired or revoked token is ErrSessionInvalid.
func (s *Service) Authenticate(ctx context.Context, token string) (Account, error) {
	raw, ok := parseToken(token)
	if !ok {
		return Account{}, ErrSessionInvalid
	}
	accountID, ledgerID, err := s.store.Session(ctx, digestOf(raw), s.clock(ctx))
	switch {
	case errors.Is(err, ErrSessionInvalid):
		return Account{}, ErrSessionInvalid
	case err != nil:
		return Account{}, storeErr(err)
	}
	return Account{ID: accountID, LedgerID: ledgerID}, nil
}

// Logout revokes the session of a token. It is idempotent: an unknown,
// malformed, expired or already revoked token returns nil, and it says
// nothing about whether a session existed.
func (s *Service) Logout(ctx context.Context, token string) error {
	raw, ok := parseToken(token)
	if !ok {
		return nil
	}
	if _, err := s.store.RevokeSession(ctx, digestOf(raw), s.clock(ctx)); err != nil {
		return storeErr(err)
	}
	return nil
}

// hash runs fn while holding one hashing slot and returns its result. With
// both slots busy it returns ErrHashBusy at once and runs nothing.
//
// A context that is already canceled returns ctx.Err() before the slot is
// taken, so a canceled request never starts an Argon2id pass. Once fn is
// running it cannot be interrupted: Argon2id takes no context, so the pass
// always runs to completion and then releases its slot.
func hash[T any](s *Service, ctx context.Context, fn func() (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	select {
	case s.slots <- struct{}{}:
	default:
		var zero T
		return zero, ErrHashBusy
	}
	defer func() { <-s.slots }()
	return fn()
}

// dummyPass runs one full Argon2id pass against the dummy hash, so a login
// that cannot be verified costs the same hashing work as a wrong password.
func dummyPass(s *Service, ctx context.Context) error {
	_, err := hash(s, ctx, func() (bool, error) { return verifyPassword("", s.dummy), nil })
	return err
}

// storeErr wraps an unrecognized store error. The service never returns an
// error it did not classify.
func storeErr(err error) error {
	return fmt.Errorf("%w: %w", ErrStore, err)
}

func digestOf(raw []byte) []byte {
	sum := sha256.Sum256(raw)
	return sum[:]
}

// parseToken decodes the token exactly as minted: unpadded URL-safe base64 of
// 32 bytes. Any other shape is rejected before the store is asked.
func parseToken(token string) ([]byte, bool) {
	if len(token) != base64.RawURLEncoding.EncodedLen(tokenBytes) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != tokenBytes {
		return nil, false
	}
	return raw, true
}
