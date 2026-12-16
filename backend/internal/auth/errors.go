package auth

import "errors"

// Typed errors of the auth service. Every outcome error is one of these
// values, or wraps one of them. No returned error carries user input, a
// password, a password hash or a session token.
var (
	// ErrInvalidUsername reports a username that is not 3–32 ASCII [a-z0-9_]
	// after case normalization.
	ErrInvalidUsername = errors.New("invalid username")
	// ErrInvalidPassword reports a password under 15 characters or over the byte ceiling.
	ErrInvalidPassword = errors.New("invalid password")
	// ErrUsernameTaken reports that the normalized username already exists.
	// It is the auth equivalent of the persistence store's taken-username sentinel.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrInvalidCredentials is the single login failure for an unknown username
	// and a wrong password, so login cannot enumerate accounts.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrHashBusy reports that both hashing slots of this process are in use.
	// Nothing was hashed or written; the caller may retry with backoff.
	ErrHashBusy = errors.New("hashing capacity busy")
	// ErrSessionInvalid reports a session that is missing, malformed, expired or
	// revoked. It is the auth equivalent of the persistence store's session sentinel.
	ErrSessionInvalid = errors.New("session invalid")
	// ErrStore reports a persistence failure that is not one of the known
	// auth outcomes. The underlying error is wrapped, never replaced.
	ErrStore = errors.New("auth store failed")
	// ErrInvalidConfig reports a Service built without a store or a clock.
	ErrInvalidConfig = errors.New("invalid auth config")
)
