package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Auth persistence for DUC-37. The adapter stores exactly what it is given: a
// normalized username, a precomputed salted password hash and the digest of an
// opaque session token. Hashing, token generation and the wire contract live
// outside this package. No GORM type crosses this file's exported API.
//
// Statements run through database/sql, never GORM: a GORM logger at Info level
// prints bound arguments, which here would be password hashes and digests.

var (
	// ErrUsernameTaken reports that the normalized username already exists.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrInvalidUsername reports a username that is not normalized or out of range.
	ErrInvalidUsername = errors.New("invalid username")
	// ErrInvalidPasswordHash reports a value that is not a salted PHC hash string.
	ErrInvalidPasswordHash = errors.New("invalid password hash")
	// ErrInvalidBusinessDay reports a business day that is not a real YYYY-MM-DD date.
	ErrInvalidBusinessDay = errors.New("invalid business day")
	// ErrInvalidCatalog reports a category catalog with duplicate or dangling ids.
	ErrInvalidCatalog = errors.New("invalid category catalog")
	// ErrUnknownUser reports that no account has that id or username.
	ErrUnknownUser = errors.New("unknown user")
	// ErrInvalidDigest reports a session digest that is not exactly 32 bytes.
	ErrInvalidDigest = errors.New("invalid session digest")
	// ErrInvalidSessionTime reports an expiry at or before creation.
	ErrInvalidSessionTime = errors.New("invalid session time")
	// ErrSessionExists reports that this digest already has a session.
	ErrSessionExists = errors.New("session already exists")
	// ErrSessionInvalid reports a session that is missing, expired or revoked.
	// It is deliberately one value so callers cannot distinguish the cases.
	ErrSessionInvalid = errors.New("session invalid")
	// ErrStore reports an unexpected database failure. What the caller receives
	// unwraps to it and its message never carries driver detail.
	ErrStore = errors.New("auth store failure")
)

const (
	maxUsernameBytes   = 64
	maxPasswordHashLen = 512
	// digestBytes is the size of a SHA-256 digest, the only session digest stored.
	digestBytes = 32
)

// AuthError is an unexpected database failure. Its message names only the
// operation: driver detail can contain failing row values, so it is not printed.
type AuthError struct {
	Op  string // static operation name, never an argument
	err error
}

func (e *AuthError) Error() string { return ErrStore.Error() + ": " + e.Op }
func (e *AuthError) Unwrap() error { return ErrStore }

// ValidUsername accepts an already-normalized username: 1–64 bytes, equal to its
// lower-case form, without whitespace or control characters. The exact charset
// and the normalization itself belong to the signup use case.
func ValidUsername(username string) bool {
	if username == "" || len(username) > maxUsernameBytes || username != strings.ToLower(username) {
		return false
	}
	for _, r := range username {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ValidPasswordHash accepts a PHC string whose salt segment is not empty, so an
// unsalted value (or a plain password) can never reach the database. It does
// not pin an algorithm; verification belongs to the hashing component.
func ValidPasswordHash(hash string) bool {
	if hash == "" || len(hash) > maxPasswordHashLen || hash[0] != '$' || strings.ContainsAny(hash, " \t\r\n") {
		return false
	}
	parts := strings.Split(hash, "$") // "", algorithm, version, params, salt, output
	return len(parts) >= 6 && parts[1] != "" && parts[4] != "" && parts[5] != ""
}

// ValidDigest accepts exactly one SHA-256 digest.
func ValidDigest(digest []byte) bool { return len(digest) == digestBytes }

// AuthStore is one auth store over one database pool. It is safe for concurrent use.
type AuthStore struct {
	db    *gorm.DB
	hooks authHooks
}

// authHooks are set only by in-package tests, like testHooks.
type authHooks struct {
	// beforeUserInsert runs before the users row is written.
	beforeUserInsert func(ctx context.Context)
	// afterUserInsert runs after the users row is written, inside the transaction;
	// a non-nil error aborts and rolls back the whole provisioning.
	afterUserInsert func(ctx context.Context) error
}

func NewAuthStore(db *gorm.DB) *AuthStore { return &AuthStore{db: db} }

func (s *AuthStore) pool() (*sql.DB, error) {
	conn, err := s.db.DB()
	if err != nil {
		return nil, &AuthError{Op: "pool", err: err}
	}
	return conn, nil
}

// failed hides driver detail unless the caller needs it to classify the outcome.
func failed(op string, err error) error {
	if err == nil {
		return nil
	}
	return &AuthError{Op: op, err: err}
}

// SQLSTATE classes of the two constraint outcomes the adapter classifies.
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
)

// isConstraint reports that err is the given PostgreSQL constraint violation on
// exactly that constraint. It reads the typed driver error, never its text.
func isConstraint(err error, code, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code && pgErr.ConstraintName == constraint
}

// validCatalog checks ids are unique and every parent is in the same catalog.
func validCatalog(catalog []domain.Category) bool {
	ids := make(map[string]struct{}, len(catalog))
	for _, c := range catalog {
		if !domain.ValidID(c.ID) {
			return false
		}
		if _, dup := ids[c.ID]; dup {
			return false
		}
		ids[c.ID] = struct{}{}
	}
	for _, c := range catalog {
		if c.ParentID != nil {
			if _, ok := ids[*c.ParentID]; !ok {
				return false
			}
		}
	}
	return true
}

func userPrincipal(accountID string) string { return "user:" + accountID }

// Provision creates the account, its principal and its one private ledger in a
// single transaction. catalog is copied into the ledger as given (nil or empty
// means no categories); no balance or transaction is ever seeded here.
// A concurrent signup of the same username yields exactly one ErrUsernameTaken.
func (s *AuthStore) Provision(ctx context.Context, username, passwordHash, businessDay string, catalog []domain.Category) (accountID, ledgerID string, err error) {
	switch {
	case !ValidUsername(username):
		return "", "", ErrInvalidUsername
	case !ValidPasswordHash(passwordHash):
		return "", "", ErrInvalidPasswordHash
	case !domain.ValidDate(businessDay):
		return "", "", ErrInvalidBusinessDay
	case !validCatalog(catalog):
		return "", "", ErrInvalidCatalog
	}
	if s.hooks.beforeUserInsert != nil {
		s.hooks.beforeUserInsert(ctx)
	}
	conn, err := s.pool()
	if err != nil {
		return "", "", err
	}
	const op = "provision"
	err = func() error {
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return failed(op+".begin", err)
		}
		defer tx.Rollback() // no-op after commit; the returned error is never used
		err = tx.QueryRowContext(ctx, `INSERT INTO users (username, password_hash) VALUES ($1, $2) RETURNING id`,
			username, passwordHash).Scan(&accountID)
		if err != nil {
			if isConstraint(err, codeUniqueViolation, "users_username_key") {
				return ErrUsernameTaken
			}
			return failed(op+".insert_user", err)
		}
		if s.hooks.afterUserInsert != nil {
			if err := s.hooks.afterUserInsert(ctx); err != nil {
				return err
			}
		}
		// The principal id derives from the account id; the ledger is private to it.
		if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id) VALUES ($1)`, userPrincipal(accountID)); err != nil {
			return failed(op+".insert_principal", err)
		}
		// next_account_serial starts at 1: a registered ledger owns no demo accounts.
		err = tx.QueryRowContext(ctx, `INSERT INTO ledgers (owner_id, business_day, next_account_serial) VALUES ($1, $2::date, 1) RETURNING id`,
			userPrincipal(accountID), businessDay).Scan(&ledgerID)
		if err != nil {
			return failed(op+".insert_ledger", err)
		}
		if len(catalog) > 0 {
			if err := insertCatalog(ctx, tx, ledgerID, catalog); err != nil {
				return failed(op+".insert_catalog", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return failed(op+".commit", err)
		}
		return nil
	}()
	if err != nil {
		return "", "", err
	}
	return accountID, ledgerID, nil
}

// insertCatalog writes the whole catalog in one statement; parents may appear in any order.
func insertCatalog(ctx context.Context, tx *sql.Tx, ledgerID string, catalog []domain.Category) error {
	var b strings.Builder
	args := make([]any, 0, len(catalog)*8)
	b.WriteString(`INSERT INTO categories (ledger_id, id, type, parent_id, value, icon, tone, "order") VALUES `)
	for i, c := range catalog {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "($%d::uuid, $%d, $%d, $%d, $%d, $%d, $%d, $%d)", i*8+1, i*8+2, i*8+3, i*8+4, i*8+5, i*8+6, i*8+7, i*8+8)
		args = append(args, ledgerID, c.ID, c.Type, c.ParentID, c.Value, c.Icon, c.Tone, c.Order)
	}
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

// Credential returns the stored salted hash and private ledger of a normalized
// username. Verification of the hash is the caller's job.
func (s *AuthStore) Credential(ctx context.Context, username string) (accountID, passwordHash, ledgerID string, err error) {
	if !ValidUsername(username) {
		return "", "", "", ErrUnknownUser
	}
	conn, err := s.pool()
	if err != nil {
		return "", "", "", err
	}
	row := conn.QueryRowContext(ctx, `SELECT u.id, u.password_hash, l.id
		FROM users u JOIN ledgers l ON l.owner_id = 'user:' || u.id::text
		WHERE u.username = $1`, username)
	if err := row.Scan(&accountID, &passwordHash, &ledgerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", ErrUnknownUser
		}
		return "", "", "", failed("credential.select", err)
	}
	return accountID, passwordHash, ledgerID, nil
}

// CreateSession stores one session digest for an account. now and expires come
// from the caller's clock; the session is valid while expires is after now.
func (s *AuthStore) CreateSession(ctx context.Context, accountID string, digest []byte, now, expires time.Time) error {
	switch {
	case !ValidDigest(digest):
		return ErrInvalidDigest
	case !expires.After(now):
		return ErrInvalidSessionTime
	}
	conn, err := s.pool()
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO auth_sessions (digest, user_id, created_at, expires_at) VALUES ($1, $2::uuid, $3, $4)`,
		digest, accountID, now.UTC(), expires.UTC())
	switch {
	case err == nil:
		return nil
	case isConstraint(err, codeUniqueViolation, "auth_sessions_pkey"):
		return ErrSessionExists
	case isConstraint(err, codeForeignKeyViolation, "auth_sessions_user_id_fkey"):
		return ErrUnknownUser
	}
	return failed("session.create", err)
}

// Session resolves a live session digest to its account and private ledger.
// Missing, expired and revoked sessions all return ErrSessionInvalid.
func (s *AuthStore) Session(ctx context.Context, digest []byte, now time.Time) (accountID, ledgerID string, err error) {
	if !ValidDigest(digest) {
		return "", "", ErrSessionInvalid
	}
	conn, err := s.pool()
	if err != nil {
		return "", "", err
	}
	row := conn.QueryRowContext(ctx, `SELECT u.id, l.id
		FROM auth_sessions s
		JOIN users u ON u.id = s.user_id
		JOIN ledgers l ON l.owner_id = 'user:' || u.id::text
		WHERE s.digest = $1 AND s.revoked_at IS NULL AND s.expires_at > $2`, digest, now.UTC())
	if err := row.Scan(&accountID, &ledgerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrSessionInvalid
		}
		return "", "", failed("session.select", err)
	}
	return accountID, ledgerID, nil
}

// RevokeSession marks one session revoked and reports whether this call did it.
// A missing or already revoked session returns (false, nil).
func (s *AuthStore) RevokeSession(ctx context.Context, digest []byte, now time.Time) (bool, error) {
	if !ValidDigest(digest) {
		return false, nil
	}
	conn, err := s.pool()
	if err != nil {
		return false, err
	}
	result, err := conn.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = $1
		WHERE digest = $2 AND revoked_at IS NULL`, now.UTC(), digest)
	if err != nil {
		return false, failed("session.revoke", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, failed("session.revoke", err)
	}
	return affected == 1, nil
}
