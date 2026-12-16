package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"golang.org/x/crypto/argon2"
)

// saltB64 and keyB64 render fixed 16- and 32-byte values as PHC segments.
func saltB64(s string) string { return base64.RawStdEncoding.EncodeToString([]byte(s)) }

func keyB64() string {
	return base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", hashKeyBytes)))
}

// fakeStore is an in-memory Store that records exactly what the service hands
// to persistence. Session validity mirrors the PostgreSQL contract.
type fakeStore struct {
	mu sync.Mutex

	users map[string]string // username -> accountID
	hash  map[string]string // accountID -> PHC hash
	// recorded is every PHC hash passed to Provision, in order.
	recorded []string

	sessions map[[32]byte]fakeSession

	// failWith, when set, is returned by the next store call.
	failWith error
	// lookups counts Credential calls.
	lookups int
	// revoked counts RevokeSession calls.
	revoked int
}

type fakeSession struct {
	accountID string
	expires   time.Time
	revoked   bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{users: map[string]string{}, hash: map[string]string{}, sessions: map[[32]byte]fakeSession{}}
}

func (f *fakeStore) fail(err error) error {
	if f.failWith != nil {
		err, f.failWith = f.failWith, nil
		return err
	}
	return err
}

func (f *fakeStore) Provision(_ context.Context, username, passwordHash, _ string, _ []domain.Category) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail(nil); err != nil {
		return "", "", err
	}
	if _, taken := f.users[username]; taken {
		return "", "", ErrUsernameTaken
	}
	accountID, ledgerID := "acct-"+username, "ledger-"+username
	f.users[username] = accountID
	f.hash[accountID] = passwordHash
	f.recorded = append(f.recorded, passwordHash)
	return accountID, ledgerID, nil
}

func (f *fakeStore) Credential(_ context.Context, username string) (string, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if err := f.fail(nil); err != nil {
		return "", "", "", err
	}
	accountID, ok := f.users[username]
	if !ok {
		return "", "", "", ErrUnknownUser
	}
	return accountID, f.hash[accountID], "ledger-" + username, nil
}

func (f *fakeStore) CreateSession(_ context.Context, accountID string, digest []byte, now, expires time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail(nil); err != nil {
		return err
	}
	f.sessions[*(*[32]byte)(digest)] = fakeSession{accountID: accountID, expires: expires}
	return nil
}

func (f *fakeStore) Session(_ context.Context, digest []byte, now time.Time) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail(nil); err != nil {
		return "", "", err
	}
	session, ok := f.sessions[*(*[32]byte)(digest)]
	if !ok || session.revoked || !session.expires.After(now) {
		return "", "", ErrSessionInvalid
	}
	return session.accountID, "ledger-" + strings.TrimPrefix(session.accountID, "acct-"), nil
}

func (f *fakeStore) RevokeSession(_ context.Context, digest []byte, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail(nil); err != nil {
		return false, err
	}
	f.revoked++
	key := *(*[32]byte)(digest)
	session, ok := f.sessions[key]
	if !ok || session.revoked {
		return false, nil
	}
	session.revoked = true
	f.sessions[key] = session
	return true, nil
}

const (
	validPassword = "correct horse battery"
	businessDay   = "2026-12-16"
)

var fixedTime = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func newService(t *testing.T, store Store) *Service {
	t.Helper()
	s, err := New(store, func(context.Context) time.Time { return fixedTime }, Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func register(t *testing.T, s *Service, username, password string) Account {
	t.Helper()
	account, err := s.Register(context.Background(), username, password, businessDay, nil)
	if err != nil {
		t.Fatalf("Register %q: %v", username, err)
	}
	return account
}

func TestNormalizeUsername(t *testing.T) {
	cases := []struct {
		in, want string
		wantErr  error
	}{
		{in: "Ada", want: "ada"},
		{in: "Moneko_User_9", want: "moneko_user_9"},
		{in: "abc", want: "abc"},
		{in: strings.Repeat("a", UsernameMaxLength), want: strings.Repeat("a", UsernameMaxLength)},
		{in: "ab", wantErr: ErrInvalidUsername},
		{in: strings.Repeat("a", UsernameMaxLength+1), wantErr: ErrInvalidUsername},
		{in: "", wantErr: ErrInvalidUsername},
		{in: " ada", wantErr: ErrInvalidUsername},
		{in: "ada ", wantErr: ErrInvalidUsername},
		{in: "nguyễn", wantErr: ErrInvalidUsername},
		{in: "Đạt", wantErr: ErrInvalidUsername},
		{in: "ada-smith", wantErr: ErrInvalidUsername},
		{in: "ada.smith", wantErr: ErrInvalidUsername},
		{in: "ada\n", wantErr: ErrInvalidUsername},
		{in: "ada１", wantErr: ErrInvalidUsername}, // full-width digit is not folded
		{in: "ﬁx", wantErr: ErrInvalidUsername},   // ligature is not folded
		{in: "İ", wantErr: ErrInvalidUsername},    // Turkish dotted capital has no ASCII mapping
	}
	for _, c := range cases {
		got, err := NormalizeUsername(c.in)
		if c.wantErr != nil {
			if !errors.Is(err, c.wantErr) {
				t.Errorf("NormalizeUsername(%q) error = %v, want %v", c.in, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("NormalizeUsername(%q) = %q, %v; want %q, nil", c.in, got, err, c.want)
		}
	}
}

func TestValidPassword(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"under minimum", strings.Repeat("a", PasswordMinRunes-1), false},
		{"at minimum", strings.Repeat("a", PasswordMinRunes), true},
		{"spaces are characters", "a bcdefgh i jkl", true},
		{"leading and trailing spaces", "  abcdefghijklm  ", true},
		{"unicode runes count, not bytes", strings.Repeat("ệ", PasswordMinRunes), true},
		{"unicode under minimum", strings.Repeat("ệ", PasswordMinRunes-1), false},
		{"at byte ceiling", strings.Repeat("a", PasswordMaxBytes), true},
		{"over byte ceiling", strings.Repeat("a", PasswordMaxBytes+1), false},
		{"empty", "", false},
	}
	for _, c := range cases {
		if got := ValidPassword(c.in); got != c.want {
			t.Errorf("%s: ValidPassword = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRegister(t *testing.T) {
	t.Run("creates account and ledger with normalized username and no session", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		account := register(t, s, "Ada_01", validPassword)

		if account.Username != "ada_01" || account.ID != "acct-ada_01" || account.LedgerID != "ledger-ada_01" {
			t.Fatalf("account = %+v", account)
		}
		if len(store.recorded) != 1 {
			t.Fatalf("Provision called with %d hashes, want 1", len(store.recorded))
		}
		stored := store.recorded[0]
		if !strings.HasPrefix(stored, "$argon2id$v=19$m=65536,t=3,p=4$") {
			t.Errorf("stored hash has unexpected prefix %q", stored)
		}
		if strings.Contains(stored, validPassword) {
			t.Error("stored hash contains the password")
		}
		if len(store.sessions) != 0 {
			t.Error("Register created a session")
		}
	})

	t.Run("hash is salted per account", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "first", validPassword)
		register(t, s, "second", validPassword)
		if store.recorded[0] == store.recorded[1] {
			t.Error("two accounts with the same password got the same hash")
		}
	})

	t.Run("same username differing in case is one account", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "Taken", validPassword)
		if _, err := s.Register(context.Background(), "TAKEN", "another password!", businessDay, nil); !errors.Is(err, ErrUsernameTaken) {
			t.Fatalf("second Register error = %v, want ErrUsernameTaken", err)
		}
		if len(store.recorded) != 1 {
			t.Errorf("Provision called %d times, want 1", len(store.recorded))
		}
	})

	t.Run("rejects input before hashing or persisting", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		cases := []struct {
			username, password string
			wantErr            error
		}{
			{"ab", validPassword, ErrInvalidUsername},
			{"bad name", validPassword, ErrInvalidUsername},
			{"ada", "short", ErrInvalidPassword},
		}
		for _, c := range cases {
			_, err := s.Register(context.Background(), c.username, c.password, businessDay, nil)
			if !errors.Is(err, c.wantErr) {
				t.Errorf("Register(%q) error = %v, want %v", c.username, err, c.wantErr)
			}
			if strings.Contains(err.Error(), c.password) || strings.Contains(err.Error(), c.username) {
				t.Errorf("error %q echoes input", err)
			}
		}
		if len(store.recorded) != 0 || len(store.users) != 0 {
			t.Error("invalid register reached the store")
		}
	})

	t.Run("store failure is wrapped, not mistaken for taken", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		store.failWith = errors.New("connection reset")
		_, err := s.Register(context.Background(), "ada", validPassword, businessDay, nil)
		if !errors.Is(err, ErrStore) || errors.Is(err, ErrUsernameTaken) || !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("Register error = %v, want wrapped ErrStore", err)
		}
	})
}

func TestLogin(t *testing.T) {
	t.Run("returns an opaque token and stores only its digest", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		account := register(t, s, "ada", validPassword)

		session, err := s.Login(context.Background(), "ADA", validPassword)
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if session.AccountID != account.ID || session.LedgerID != account.LedgerID {
			t.Errorf("session = %+v, account = %+v", session, account)
		}
		if want := fixedTime.Add(DefaultSessionTTL); !session.ExpiresAt.Equal(want) {
			t.Errorf("ExpiresAt = %v, want %v", session.ExpiresAt, want)
		}
		raw, ok := parseToken(session.Token)
		if !ok {
			t.Fatalf("token %q is not 32 bytes of unpadded URL-safe base64", session.Token)
		}
		digest := sha256.Sum256(raw)
		stored, ok := store.sessions[digest]
		if !ok {
			t.Fatal("store holds no session for the token digest")
		}
		if stored.accountID != account.ID || !stored.expires.Equal(session.ExpiresAt) {
			t.Errorf("stored session = %+v", stored)
		}
		for _, secret := range []string{session.Token, validPassword} {
			for _, h := range store.recorded {
				if strings.Contains(h, secret) {
					t.Error("a stored value contains a token or password")
				}
			}
		}
	})

	t.Run("tokens are unique and unpredictable", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		first, _ := s.Login(context.Background(), "ada", validPassword)
		second, _ := s.Login(context.Background(), "ada", validPassword)
		if first.Token == second.Token {
			t.Fatal("two logins produced the same token")
		}
		if len(store.sessions) != 2 {
			t.Fatalf("stored %d sessions, want 2", len(store.sessions))
		}
	})

	t.Run("wrong password and unknown username are the same error", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)

		wrong, errWrong := s.Login(context.Background(), "ada", "not the password")
		unknown, errUnknown := s.Login(context.Background(), "nobody", validPassword)
		if !errors.Is(errWrong, ErrInvalidCredentials) || !errors.Is(errUnknown, ErrInvalidCredentials) {
			t.Fatalf("errors = %v, %v; want ErrInvalidCredentials for both", errWrong, errUnknown)
		}
		if errWrong != errUnknown || wrong != unknown || unknown != (Session{}) {
			t.Errorf("failures differ: %+v / %+v", wrong, unknown)
		}
		if len(store.sessions) != 0 {
			t.Error("a failed login created a session")
		}
	})

	t.Run("malformed input fails like unknown username", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		// A well-formed username with a bad password looks up the account, then
		// takes the dummy pass instead of verifying.
		for _, c := range [][2]string{{"ab", validPassword}, {"ada", "short"}, {"bad name", "short"}} {
			_, err := s.Login(context.Background(), c[0], c[1])
			if !errors.Is(err, ErrInvalidCredentials) {
				t.Errorf("Login(%q) error = %v, want ErrInvalidCredentials", c[0], err)
			}
		}
		if store.lookups != 1 {
			t.Errorf("Credential called %d times, want 1", store.lookups)
		}
	})

	t.Run("a stored hash the service could not have written never logs in", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		for _, hostile := range []string{
			"$argon2i$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=18$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=1048576,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=10,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=16$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$t=3,m=65536,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4,x=1$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4,m=65536$" + saltB64("0123456789abcdef") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4",
			"$argon2id$v=19$m=65536,t=3,p=4$$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("short") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdefg") + "$" + keyB64(),
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$",
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64()[:43],
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64() + "AAAA",
			"$argon2id$v=19$m=65536,t=3,p=4$" + saltB64("0123456789abcdef") + "$" + keyB64() + "$x",
			"plaintext-password",
			"",
			strings.Repeat("$", 200),
		} {
			store.hash["acct-ada"] = hostile
			if _, err := s.Login(context.Background(), "ada", validPassword); !errors.Is(err, ErrInvalidCredentials) {
				t.Errorf("Login with hostile hash %q error = %v", hostile, err)
			}
		}
	})

	t.Run("store failure is not reported as bad credentials", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		store.failWith = errors.New("connection reset")
		if _, err := s.Login(context.Background(), "ada", validPassword); !errors.Is(err, ErrStore) || errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("Login error = %v, want wrapped ErrStore", err)
		}
	})
}

func TestAuthenticateAndLogout(t *testing.T) {
	setup := func(t *testing.T) (*fakeStore, *Service, Session) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		session, err := s.Login(context.Background(), "ada", validPassword)
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		return store, s, session
	}
	_ = setup

	t.Run("resolves the owner's ledger", func(t *testing.T) {
		store, s, session := setup(t)
		got, err := s.Authenticate(context.Background(), session.Token)
		if want := (Account{ID: "acct-ada", LedgerID: "ledger-ada"}); err != nil || got != want {
			t.Fatalf("Authenticate = %+v, %v; want %+v", got, err, want)
		}
		if len(store.users) != 1 {
			t.Error("unexpected users")
		}
	})

	t.Run("expiry is exclusive", func(t *testing.T) {
		store := newFakeStore()
		now := fixedTime
		s, err := New(store, func(context.Context) time.Time { return now }, Options{})
		if err != nil {
			t.Fatal(err)
		}
		register(t, s, "ada", validPassword)
		session, _ := s.Login(context.Background(), "ada", validPassword)
		now = session.ExpiresAt.Add(-time.Nanosecond)
		if _, err := s.Authenticate(context.Background(), session.Token); err != nil {
			t.Errorf("just before expiry: %v", err)
		}
		now = session.ExpiresAt
		if _, err := s.Authenticate(context.Background(), session.Token); !errors.Is(err, ErrSessionInvalid) {
			t.Errorf("at expiry error = %v, want ErrSessionInvalid", err)
		}
	})

	t.Run("custom TTL is honoured", func(t *testing.T) {
		store := newFakeStore()
		s, err := New(store, func(context.Context) time.Time { return fixedTime }, Options{SessionTTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		register(t, s, "ada", validPassword)
		session, _ := s.Login(context.Background(), "ada", validPassword)
		if want := fixedTime.Add(time.Hour); !session.ExpiresAt.Equal(want) {
			t.Errorf("ExpiresAt = %v, want %v", session.ExpiresAt, want)
		}
	})

	t.Run("malformed and unknown tokens are invalid without reaching the store", func(t *testing.T) {
		store, s, session := setup(t)
		raw, _ := parseToken(session.Token)
		other := make([]byte, 32)
		copy(other, raw)
		other[31]++
		for _, token := range []string{
			"",
			session.Token + "=",
			session.Token[:42],
			session.Token + "A",
			// Decodes to 32 bytes but not with trailing zero bits, so strict decoding rejects it.
			session.Token[:42] + "B",
			"Bearer " + session.Token,
		} {
			if _, err := s.Authenticate(context.Background(), token); !errors.Is(err, ErrSessionInvalid) {
				t.Errorf("Authenticate(%q) error = %v, want ErrSessionInvalid", token, err)
			}
			if err := s.Logout(context.Background(), token); err != nil {
				t.Errorf("Logout(%q) = %v, want nil", token, err)
			}
		}
		// The unpadded base64 of a different 32-byte value is well-formed but unknown.
		if _, err := s.Authenticate(context.Background(), base64.RawURLEncoding.EncodeToString(other)); !errors.Is(err, ErrSessionInvalid) {
			t.Errorf("unknown token error = %v, want ErrSessionInvalid", err)
		}
		if store.revoked != 0 {
			t.Errorf("RevokeSession called %d times for malformed tokens, want 0", store.revoked)
		}
	})

	t.Run("logout revokes once and is idempotent", func(t *testing.T) {
		store, s, session := setup(t)
		for i := 0; i < 3; i++ {
			if err := s.Logout(context.Background(), session.Token); err != nil {
				t.Fatalf("Logout #%d: %v", i+1, err)
			}
		}
		if _, err := s.Authenticate(context.Background(), session.Token); !errors.Is(err, ErrSessionInvalid) {
			t.Errorf("after logout error = %v, want ErrSessionInvalid", err)
		}
		if store.revoked != 3 {
			t.Errorf("RevokeSession called %d times, want 3", store.revoked)
		}
	})

	t.Run("logout does not end other sessions", func(t *testing.T) {
		_, s, session := setup(t)
		other, _ := s.Login(context.Background(), "ada", validPassword)
		if err := s.Logout(context.Background(), other.Token); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Authenticate(context.Background(), session.Token); err != nil {
			t.Errorf("first session after logging out the second: %v", err)
		}
	})

	t.Run("store failures are wrapped", func(t *testing.T) {
		store, s, session := setup(t)
		store.failWith = errors.New("connection reset")
		if _, err := s.Authenticate(context.Background(), session.Token); !errors.Is(err, ErrStore) || errors.Is(err, ErrSessionInvalid) {
			t.Errorf("Authenticate error = %v, want wrapped ErrStore", err)
		}
		store.failWith = errors.New("connection reset")
		if err := s.Logout(context.Background(), session.Token); !errors.Is(err, ErrStore) {
			t.Errorf("Logout error = %v, want wrapped ErrStore", err)
		}
	})
}

func TestHashSlots(t *testing.T) {
	fill := func(s *Service) {
		for i := 0; i < HashSlots; i++ {
			s.slots <- struct{}{}
		}
	}
	t.Run("saturated process fails fast and writes nothing", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		fill(s)
		if _, err := s.Register(context.Background(), "bob", validPassword, businessDay, nil); !errors.Is(err, ErrHashBusy) {
			t.Errorf("Register error = %v, want ErrHashBusy", err)
		}
		if _, err := s.Login(context.Background(), "ada", validPassword); !errors.Is(err, ErrHashBusy) {
			t.Errorf("Login error = %v, want ErrHashBusy", err)
		}
		if _, err := s.Login(context.Background(), "nobody", validPassword); !errors.Is(err, ErrHashBusy) {
			t.Errorf("unknown Login error = %v, want ErrHashBusy", err)
		}
		if _, err := s.Login(context.Background(), "no one", "short"); !errors.Is(err, ErrHashBusy) {
			t.Errorf("malformed Login error = %v, want ErrHashBusy", err)
		}
		if len(store.users) != 1 || len(store.sessions) != 0 {
			t.Error("a busy call changed the store")
		}
	})

	t.Run("reads do not need a hash slot", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		register(t, s, "ada", validPassword)
		session, _ := s.Login(context.Background(), "ada", validPassword)
		fill(s)
		if _, err := s.Authenticate(context.Background(), session.Token); err != nil {
			t.Errorf("Authenticate while busy: %v", err)
		}
		if err := s.Logout(context.Background(), session.Token); err != nil {
			t.Errorf("Logout while busy: %v", err)
		}
	})

	t.Run("concurrent hashing never exceeds the slots", func(t *testing.T) {
		store := newFakeStore()
		s := newService(t, store)
		for i := 0; i < HashSlots+3; i++ {
			register(t, s, "user"+strings.Repeat("x", i+1), validPassword)
		}
		var busy atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < HashSlots*4; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				name := "user" + strings.Repeat("x", i%(HashSlots+3)+1)
				_, err := s.Login(context.Background(), name, validPassword)
				if errors.Is(err, ErrHashBusy) {
					busy.Add(1)
				} else if err != nil {
					t.Errorf("Login %q: %v", name, err)
				}
			}(i)
		}
		wg.Wait()
		// Every call either created a session or was rejected with ErrHashBusy;
		// contention decides which, so only the total is deterministic.
		if got := len(store.sessions) + int(busy.Load()); got != HashSlots*4 {
			t.Errorf("%d sessions + %d busy = %d, want %d", len(store.sessions), busy.Load(), got, HashSlots*4)
		}
	})
}

func TestNew(t *testing.T) {
	clock := func(context.Context) time.Time { return fixedTime }
	if _, err := New(nil, clock, Options{}); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("New(nil store) error = %v", err)
	}
	if _, err := New(newFakeStore(), nil, Options{}); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("New(nil clock) error = %v", err)
	}
	s, err := New(newFakeStore(), clock, Options{SessionTTL: -time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if s.ttl != DefaultSessionTTL {
		t.Errorf("negative TTL gave %v, want the default", s.ttl)
	}
}

type failingRandom struct{ err error }

func (f failingRandom) Read([]byte) (int, error) { return 0, f.err }

func TestRandomFailure(t *testing.T) {
	boom := errors.New("entropy unavailable")
	if _, err := New(newFakeStore(), func(context.Context) time.Time { return fixedTime }, Options{}); err != nil {
		t.Fatal(err)
	}
	// Construction derives the dummy hash; registration salts a password; login mints a token.
	store := newFakeStore()
	s := newService(t, store)
	register(t, s, "ada", validPassword)
	s.random = failingRandom{boom}
	if _, err := s.Register(context.Background(), "bob", validPassword, businessDay, nil); !errors.Is(err, boom) {
		t.Errorf("Register error = %v, want the randomness error", err)
	}
	if _, err := s.Login(context.Background(), "ada", validPassword); !errors.Is(err, boom) {
		t.Errorf("Login error = %v, want the randomness error", err)
	}
	if len(store.users) != 1 || len(store.sessions) != 0 {
		t.Error("a failed random source still changed the store")
	}
	for _, err := range []error{boom} {
		if strings.Contains(err.Error(), validPassword) {
			t.Error("error carries the password")
		}
	}
}

func TestVerifyPassword(t *testing.T) {
	salt := []byte("0123456789abcdef")
	derive := func(password string, salt []byte) []byte {
		return argon2.IDKey([]byte(password), salt, hashTime, hashMemoryKiB, hashThreads, hashKeyBytes)
	}
	known := encodePHC(salt, derive(validPassword, salt))
	if !verifyPassword(validPassword, known) {
		t.Error("correct password rejected")
	}
	for _, wrong := range []string{"", validPassword + " ", " " + validPassword, validPassword + "x", "Correct horse battery"} {
		if verifyPassword(wrong, known) {
			t.Errorf("%q accepted", wrong)
		}
	}
	if verifyPassword(validPassword, encodePHC([]byte("fedcba9876543210"), derive(validPassword, salt))) {
		t.Error("accepted a hash whose salt does not match its key")
	}
}

// shortRandom fills one byte per call, like a source that returns early.
type shortRandom struct{ calls int }

func (r *shortRandom) Read(p []byte) (int, error) {
	r.calls++
	p[0] = byte(r.calls)
	return 1, nil
}

// emptyRandom never returns entropy.
type emptyRandom struct{}

func (emptyRandom) Read([]byte) (int, error) { return 0, io.EOF }

func TestContextCanceled(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	store := newFakeStore()
	s := newService(t, store)
	register(t, s, "ada", validPassword)

	// A canceled request must not hash or touch the store, whichever path it takes.
	if _, err := s.Register(context.Background(), "bob", validPassword, businessDay, nil); err != nil {
		t.Fatalf("sanity Register: %v", err)
	}
	registered := len(store.recorded)
	for name, call := range map[string]func() error{
		"Register": func() error {
			_, err := s.Register(canceled, "carol", validPassword, businessDay, nil)
			return err
		},
		"Login known": func() error {
			_, err := s.Login(canceled, "ada", validPassword)
			return err
		},
		"Login unknown": func() error {
			_, err := s.Login(canceled, "nobody", validPassword)
			return err
		},
		"Login malformed username": func() error {
			_, err := s.Login(canceled, "ab", validPassword)
			return err
		},
		"Login short password": func() error {
			_, err := s.Login(canceled, "ada", "short")
			return err
		},
	} {
		if !errors.Is(call(), context.Canceled) {
			t.Errorf("%s with canceled context error = %v, want context.Canceled", name, call())
		}
	}
	if len(store.recorded) != registered || len(store.users) != 2 || len(store.sessions) != 0 {
		t.Errorf("canceled calls changed the store: %d hashes, %d users, %d sessions", len(store.recorded), len(store.users), len(store.sessions))
	}
	if len(s.slots) != 0 {
		t.Errorf("%d hash slots still held after canceled calls", len(s.slots))
	}
	// Cancellation loses to input validation, which runs first and hashes nothing.
	if _, err := s.Register(canceled, "x", validPassword, businessDay, nil); !errors.Is(err, ErrInvalidUsername) {
		t.Errorf("invalid Register with canceled context error = %v", err)
	}
	// Reads take no slot and are unaffected by the hash guard.
	session, err := s.Login(context.Background(), "ada", validPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(canceled, session.Token); err != nil {
		t.Errorf("Authenticate with canceled context: %v", err)
	}
}

func TestShortRandomSource(t *testing.T) {
	store := newFakeStore()
	source := &shortRandom{}
	// New derives the dummy hash from crypto/rand; only the calls under test
	// read from the short source.
	s := newService(t, store)
	s.random = source
	register(t, s, "ada", validPassword)
	if len(store.recorded) != 1 {
		t.Fatalf("Provision called %d times", len(store.recorded))
	}
	salt, _, ok := decodePHC(store.recorded[0])
	if !ok {
		t.Fatal("hash from a short-reading source does not parse")
	}
	for i, b := range salt {
		if b == 0 {
			t.Errorf("salt byte %d was left zero by a short read", i)
		}
	}
	session, err := s.Login(context.Background(), "ada", validPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	raw, ok := parseToken(session.Token)
	if !ok {
		t.Fatalf("token %q is malformed", session.Token)
	}
	for i, b := range raw {
		if b == 0 {
			t.Errorf("token byte %d was left zero by a short read", i)
		}
	}
	if digest := sha256.Sum256(raw); len(store.sessions) != 1 {
		t.Errorf("stored %d sessions, want 1", len(store.sessions))
	} else if _, stored := store.sessions[digest]; !stored {
		t.Error("stored digest does not match the returned token")
	}

	// ReadFull reports io.EOF when a source returns nothing at all, and
	// io.ErrUnexpectedEOF after a partial fill.
	s.random = emptyRandom{}
	if _, err := s.Register(context.Background(), "bob", validPassword, businessDay, nil); !errors.Is(err, io.EOF) {
		t.Errorf("Register with empty source error = %v, want io.EOF", err)
	}
	if _, err := s.Login(context.Background(), "ada", validPassword); !errors.Is(err, io.EOF) {
		t.Errorf("Login with empty source error = %v, want io.EOF", err)
	}
	if len(store.users) != 1 || len(store.sessions) != 1 {
		t.Error("an entropy failure created an account or session")
	}
}
