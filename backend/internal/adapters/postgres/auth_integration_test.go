package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/adapters/httpapi"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// DUC-37 auth persistence against a real, disposable PostgreSQL (same DSN gate as
// the ledger tests). All values are synthetic; nothing here is a real credential.

// synthHash is shaped like a salted PHC string. It is not a real password hash.
const synthHash = "$argon2id$v=19$m=19456,t=2,p=1$c3ludGhldGljLXNhbHQ$c3ludGhldGljLW91dHB1dA"

// digestOf is unique per call: digests are primary keys that survive a test run.
var digestSeq int64

func digestOf(seed string) []byte {
	sum := sha256.Sum256([]byte(fmt.Sprintf("synthetic session %d-%d-%d %s", time.Now().UnixNano(), atomic.AddInt64(&digestSeq, 1), os.Getpid(), seed)))
	return sum[:]
}

var authSeq int64

func freshUsername(t *testing.T) string {
	t.Helper()
	authSeq++
	return fmt.Sprintf("it-%d-%d", time.Now().UnixNano(), authSeq)
}

// openAgain is the restart: a second pool over the same database.
func openAgain(t *testing.T) *AuthStore {
	t.Helper()
	db, err := Open(os.Getenv(testDSNEnv), 8, 4)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return NewAuthStore(db)
}

func catalogFixture() []domain.Category {
	return []domain.Category{
		{ID: "x-exp", Type: "expense", Value: "Chi tiêu", Icon: "Wallet", Tone: "oat", Order: 0},
		{ID: "x-food", Type: "expense", ParentID: ptr("x-exp"), Value: "Ăn uống", Icon: "Utensils", Tone: "amber", Order: 0},
		{ID: "x-inc", Type: "income", Value: "Thu nhập", Icon: "Briefcase", Tone: "green", Order: 1},
	}
}

func ptr(s string) *string { return &s }

// emptySnapshot is the exact v1 snapshot of a freshly registered ledger.
func emptySnapshot(day string) string {
	return `{"version":"v1","revision":0,"businessDay":"` + day + `","accounts":[],"categories":[],"transactions":[],"rules":[],"budgets":[],"recurringErrors":[],"balances":{},"totals":{"income":0,"expense":0}}`
}

func TestProvisionCreatesEmptyPrivateLedger(t *testing.T) {
	db := testDB(t)
	store := NewAuthStore(db)
	ctx := context.Background()
	username := freshUsername(t)

	accountID, ledgerID, err := store.Provision(ctx, username, synthHash, "2026-12-16", nil)
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	for _, v := range []string{accountID, ledgerID} {
		if len(v) != 36 {
			t.Fatalf("expected a uuid, got %q", v)
		}
	}

	// One account, one principal, one private ledger, nothing inside it.
	checks := []struct {
		name, query string
		want        int64
	}{
		{"users by username", `SELECT count(*) FROM users WHERE username = ? AND password_hash = ? AND id = ?::uuid`, 1},
		{"principal", `SELECT count(*) FROM principals WHERE id = ?`, 1},
		{"ledgers for account", `SELECT count(*) FROM ledgers WHERE owner_id = ? AND id = ?::uuid AND revision = 0 AND business_day = DATE '2026-12-16'`, 1},
		{"accounts", `SELECT count(*) FROM accounts WHERE ledger_id = ?::uuid`, 0},
		{"categories", `SELECT count(*) FROM categories WHERE ledger_id = ?::uuid`, 0},
		{"entries", `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, 0},
		{"receipts", `SELECT count(*) FROM command_receipts WHERE ledger_id = ?::uuid`, 0},
		{"sessions", `SELECT count(*) FROM auth_sessions WHERE user_id = ?::uuid`, 0},
	}
	for _, c := range checks {
		args := []any{ledgerID}
		switch c.name {
		case "users by username":
			args = []any{username, synthHash, accountID}
		case "principal":
			args = []any{"user:" + accountID}
		case "ledgers for account":
			args = []any{"user:" + accountID, ledgerID}
		case "sessions":
			args = []any{accountID}
		}
		if got := scalar(t, db, c.query, args...); got != c.want {
			t.Errorf("%s = %d, want %d", c.name, got, c.want)
		}
	}

	// The stored hash is exactly the supplied salted hash, never a password.
	var stored string
	db.Raw(`SELECT password_hash FROM users WHERE id = ?::uuid`, accountID).Scan(&stored)
	if stored != synthHash {
		t.Fatalf("stored hash differs from the supplied hash")
	}

	// A fresh ledger is a contract-valid snapshot with empty arrays, never null.
	svc := usecase.NewService(NewStore(db), fixedDay("2026-12-16"))
	snapshot, body, err := svc.Snapshot(ctx, ledgerID)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if string(body) != emptySnapshot("2026-12-16") {
		t.Fatalf("fresh snapshot is not the empty contract shape:\n%s", body)
	}
	if snapshot.Accounts == nil || snapshot.Categories == nil || snapshot.Transactions == nil {
		t.Fatalf("fresh snapshot has nil arrays: %+v", snapshot)
	}
	router, err := httpapi.NewRouter(httpapi.Dependencies{Service: svc, Identity: testIdentity{ledgerID: ledgerID}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	status, raw, _ := (&api{Server: server}).do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if status != http.StatusOK || string(raw) != emptySnapshot("2026-12-16") {
		t.Fatalf("fresh ledger over HTTP = %d %s", status, raw)
	}

	// Credential lookup returns the same hash and ledger.
	gotID, gotHash, gotLedger, err := store.Credential(ctx, username)
	if err != nil || gotID != accountID || gotHash != synthHash || gotLedger != ledgerID {
		t.Fatalf("credential = %q %v", gotID, err)
	}
	if _, _, _, err := store.Credential(ctx, freshUsername(t)); !errors.Is(err, ErrUnknownUser) {
		t.Fatalf("unknown user = %v", err)
	}

	// The same normalized username again: taken, without a second account or ledger.
	_, _, err = store.Provision(ctx, username, synthHash, "2026-12-17", nil)
	if !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("duplicate = %v", err)
	}
	if strings.Contains(err.Error(), synthHash) || strings.Contains(err.Error(), username) {
		t.Fatal("duplicate error carries credential material")
	}
	if got := scalar(t, db, `SELECT count(*) FROM users WHERE username = ?`, username); got != 1 {
		t.Fatalf("users with the username = %d", got)
	}
	if got := scalar(t, db, `SELECT count(*) FROM ledgers WHERE owner_id = ?`, "user:"+accountID); got != 1 {
		t.Fatalf("ledgers for the account = %d", got)
	}
}

func TestProvisionRejectsInvalidInputBeforeTouchingTheDatabase(t *testing.T) {
	db := testDB(t)
	store := NewAuthStore(db)
	username := freshUsername(t)
	cases := []struct {
		name     string
		username string
		hash     string
		day      string
		catalog  []domain.Category
		want     error
	}{
		{"not normalized", "Ann", synthHash, "2026-12-16", nil, ErrInvalidUsername},
		{"empty", "", synthHash, "2026-12-16", nil, ErrInvalidUsername},
		{"too long", strings.Repeat("a", 65), synthHash, "2026-12-16", nil, ErrInvalidUsername},
		{"whitespace", "an na", synthHash, "2026-12-16", nil, ErrInvalidUsername},
		{"plain password", username, "password123", "2026-12-16", nil, ErrInvalidPasswordHash},
		{"empty hash", username, "", "2026-12-16", nil, ErrInvalidPasswordHash},
		{"unsalted", username, "$argon2id$v=19$m=19456,t=2,p=1$$out", "2026-12-16", nil, ErrInvalidPasswordHash},
		{"bad day", username, synthHash, "2026-13-01", nil, ErrInvalidBusinessDay},
		{"duplicate catalog id", username, synthHash, "2026-12-16", []domain.Category{{ID: "a", Type: "expense"}, {ID: "a", Type: "expense"}}, ErrInvalidCatalog},
		{"dangling parent", username, synthHash, "2026-12-16", []domain.Category{{ID: "a", Type: "expense", ParentID: ptr("missing")}}, ErrInvalidCatalog},
	}
	for _, c := range cases {
		name := username
		if c.username != username {
			name = c.username
		}
		t.Run(c.name, func(t *testing.T) {
			_, _, err := store.Provision(context.Background(), name, c.hash, c.day, c.catalog)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	if got := scalar(t, db, `SELECT count(*) FROM users WHERE username = ?`, username); got != 0 {
		t.Fatal("a rejected signup wrote an account")
	}
}

func TestDatabaseRejectsWhatTheAdapterRefuses(t *testing.T) {
	db := testDB(t)
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `INSERT INTO users (username, password_hash) VALUES ($1, $2)`, freshUsername(t), "plaintext"); err == nil || !strings.Contains(err.Error(), "users_password_hash_check") {
		t.Fatalf("password instead of hash = %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), `INSERT INTO users (username, password_hash) VALUES ($1, $2)`, "Upper-Case", synthHash); err == nil || !strings.Contains(err.Error(), "users_username_normalized") {
		t.Fatalf("uppercase username = %v", err)
	}
	store := NewAuthStore(db)
	accountID, _, err := store.Provision(context.Background(), freshUsername(t), synthHash, "2026-12-16", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{16, 31, 33, 64} {
		if err := store.CreateSession(context.Background(), accountID, make([]byte, size), time.Now(), time.Now().Add(time.Hour)); !errors.Is(err, ErrInvalidDigest) {
			t.Fatalf("digest of %d bytes = %v", size, err)
		}
	}
	if _, err := conn.ExecContext(context.Background(), `INSERT INTO auth_sessions (digest, user_id, created_at, expires_at) VALUES ($1, $2::uuid, now(), now() + interval '1 hour')`, make([]byte, 16), accountID); err == nil || !strings.Contains(err.Error(), "auth_sessions_digest_check") {
		t.Fatalf("16-byte digest = %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), `INSERT INTO auth_sessions (digest, user_id, created_at, expires_at) VALUES ($1, $2::uuid, now(), now())`, digestOf("no-life"), accountID); err == nil || !strings.Contains(err.Error(), "auth_sessions_expiry") {
		t.Fatalf("zero lifetime = %v", err)
	}
	if got := scalar(t, db, `SELECT count(*) FROM auth_sessions WHERE user_id = ?::uuid`, accountID); got != 0 {
		t.Fatalf("sessions for the account = %d, want 0", got)
	}
}

// TestConcurrentDuplicateSignupYieldsOneAccount uses a barrier: A has written its
// users row and holds the transaction until B is about to insert the same name.
func TestConcurrentDuplicateSignupYieldsOneAccount(t *testing.T) {
	db := testDB(t)
	store := NewAuthStore(db)
	username := freshUsername(t)
	roleKey := struct{}{}
	written := make(chan struct{})
	arriving := make(chan struct{})
	release := make(chan struct{})
	store.hooks.beforeUserInsert = func(ctx context.Context) {
		if ctx.Value(roleKey) == "B" {
			close(arriving)
		}
	}
	store.hooks.afterUserInsert = func(ctx context.Context) error {
		if ctx.Value(roleKey) == "A" {
			close(written)
			<-release
		}
		return nil
	}
	type reply struct {
		account, ledger string
		err             error
	}
	signup := func(role string) reply {
		ctx := context.WithValue(context.Background(), roleKey, role)
		account, ledger, err := store.Provision(ctx, username, synthHash, "2026-12-16", nil)
		return reply{account, ledger, err}
	}
	var a, b reply
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a = signup("A") }()
	<-written
	go func() { defer wg.Done(); b = signup("B") }()
	<-arriving // B is now blocked on the unique index until A commits
	close(release)
	wg.Wait()

	winner, loser := a, b
	if a.err != nil {
		winner, loser = b, a
	}
	if winner.err != nil || !errors.Is(loser.err, ErrUsernameTaken) {
		t.Fatalf("A err=%v B err=%v", a.err, b.err)
	}
	if a.account == b.account && a.account != "" {
		t.Fatal("both signups returned an account")
	}
	if got := scalar(t, db, `SELECT count(*) FROM users WHERE username = ?`, username); got != 1 {
		t.Fatalf("users with the username = %d", got)
	}
	if got := scalar(t, db, `SELECT count(*) FROM ledgers WHERE owner_id = ?`, "user:"+winner.account); got != 1 {
		t.Fatalf("ledgers for the winner = %d", got)
	}
	if scalar(t, db, `SELECT count(*) FROM users`) != scalar(t, db, `SELECT count(*) FROM ledgers WHERE owner_id LIKE 'user:%'`) {
		t.Fatal("accounts and registered ledgers are not one to one")
	}
}

// TestFailedProvisionLeavesNothingAndFreesTheUsername forces a failure after the
// users row is written while a second signup of the same name is waiting.
func TestFailedProvisionLeavesNothingAndFreesTheUsername(t *testing.T) {
	db := testDB(t)
	store := NewAuthStore(db)
	username := freshUsername(t)
	before := scalar(t, db, `SELECT count(*) FROM ledgers`)
	beforeUsers := scalar(t, db, `SELECT count(*) FROM users`)
	roleKey := struct{}{}
	written := make(chan struct{})
	arriving := make(chan struct{})
	release := make(chan struct{})
	forced := errors.New("forced failure after users insert")
	store.hooks.beforeUserInsert = func(ctx context.Context) {
		if ctx.Value(roleKey) == "B" {
			close(arriving)
		}
	}
	store.hooks.afterUserInsert = func(ctx context.Context) error {
		if ctx.Value(roleKey) == "A" {
			close(written)
			<-release
			return forced
		}
		return nil
	}
	var (
		wg                      sync.WaitGroup
		accountB, ledgerB       string
		errA, errB              error
		ledgersAfterA, usersMid int64
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, errA = store.Provision(context.WithValue(context.Background(), roleKey, "A"), username, synthHash, "2026-12-16", catalogFixture())
	}()
	<-written
	go func() {
		defer wg.Done()
		accountB, ledgerB, errB = provisionRole(store, roleKey, "B", username)
	}()
	<-arriving // B is blocked on A's uncommitted users row
	ledgersAfterA = scalar(t, db, `SELECT count(*) FROM ledgers`)
	usersMid = scalar(t, db, `SELECT count(*) FROM users`)
	close(release)
	wg.Wait()

	if !errors.Is(errA, forced) {
		t.Fatalf("A = %v", errA)
	}
	if errB != nil || accountB == "" || ledgerB == "" {
		t.Fatalf("B could not take the freed username: %v", errB)
	}
	// From outside, A's uncommitted rows were never visible.
	if ledgersAfterA != before || usersMid != beforeUsers {
		t.Fatalf("uncommitted rows visible: ledgers=%d users=%d", ledgersAfterA, usersMid)
	}
	if got := scalar(t, db, `SELECT count(*) FROM users WHERE username = ?`, username); got != 1 {
		t.Fatalf("users = %d, want exactly B", got)
	}
	if got := scalar(t, db, `SELECT count(*) FROM users WHERE username = ? AND id = ?::uuid`, username, accountB); got != 1 {
		t.Fatal("the surviving account is not B's")
	}
	if scalar(t, db, `SELECT count(*) FROM ledgers`) != before+1 {
		t.Fatal("a failed provisioning left a ledger behind")
	}
	principals := scalar(t, db, `SELECT count(*) FROM principals`)
	wantPrincipals := scalar(t, db, `SELECT count(*) FROM users`) + scalar(t, db, `SELECT count(*) FROM ledgers WHERE owner_id NOT LIKE 'user:%'`)
	if principals != wantPrincipals {
		t.Fatalf("principals = %d, want %d: a failed provisioning left one behind", principals, wantPrincipals)
	}
	// A's rolled-back catalog is gone; B's supplied catalog is present.
	for _, c := range []struct {
		name, query string
		want        int64
	}{
		{"accounts", `SELECT count(*) FROM accounts WHERE ledger_id = ?::uuid`, 0},
		{"categories", `SELECT count(*) FROM categories WHERE ledger_id = ?::uuid`, 3},
		{"entries", `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, 0},
	} {
		if got := scalar(t, db, c.query, ledgerB); got != c.want {
			t.Errorf("%s = %d, want %d", c.name, got, c.want)
		}
	}
	store.hooks = authHooks{}
	got, _, _, err := store.Credential(context.Background(), username)
	if err != nil || got != accountB {
		t.Fatalf("credential after rollback = %q %v", got, err)
	}
}
func provisionRole(store *AuthStore, key struct{}, role, username string) (string, string, error) {
	ctx := context.WithValue(context.Background(), key, role)
	return store.Provision(ctx, username, synthHash, "2026-12-16", catalogFixture())
}

// TestSessionPersistExpireRevokeAndLedgerMapping covers restart, expiry and
// revocation, and that a session can only ever resolve to its owner's ledger.
func TestSessionPersistExpireRevokeAndLedgerMapping(t *testing.T) {
	db := testDB(t)
	store := NewAuthStore(db)
	ctx := context.Background()
	accountA, ledgerA, err := store.Provision(ctx, freshUsername(t), synthHash, "2026-12-16", nil)
	if err != nil {
		t.Fatal(err)
	}
	accountB, ledgerB, err := store.Provision(ctx, freshUsername(t), synthHash, "2026-12-16", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ledgerA == ledgerB || accountA == accountB {
		t.Fatal("two accounts share an identity")
	}
	// Private content only in A's ledger, written directly (no account command exists yet).
	if err := db.Exec(`INSERT INTO accounts (ledger_id, id, serial, label, type, opening_balance, icon, tone, note) VALUES (?::uuid, 'private-a', 1, 'Riêng', 'cash', 7000, 'Banknote', 'green', '')`, ledgerA).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	expires := now.Add(24 * time.Hour)
	digestA := digestOf("A")
	if err := store.CreateSession(ctx, accountA, digestA, now, expires); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := store.CreateSession(ctx, accountA, digestA, now, expires); err == nil {
		t.Fatal("the same digest was stored twice")
	}
	if err := store.CreateSession(ctx, accountA, digestOf("short-life"), now, now); !errors.Is(err, ErrInvalidSessionTime) {
		t.Fatalf("zero lifetime = %v", err)
	}
	if err := store.CreateSession(ctx, "00000000-0000-0000-0000-000000000000", digestOf("ghost"), now, expires); !errors.Is(err, ErrUnknownUser) {
		t.Fatalf("unknown account session = %v", err)
	}

	// Restart: a new pool resolves the same persisted session.
	restarted := openAgain(t)
	gotAccount, gotLedger, err := restarted.Session(ctx, digestA, now)
	if err != nil || gotAccount != accountA || gotLedger != ledgerA {
		t.Fatalf("session after restart = %q %q %v", gotAccount, gotLedger, err)
	}
	// Still valid one nanosecond before expiry, invalid at expiry.
	if _, _, err := restarted.Session(ctx, digestA, expires.Add(-time.Nanosecond)); err != nil {
		t.Fatalf("session expired early: %v", err)
	}
	if _, _, err := restarted.Session(ctx, digestA, expires); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("session at expiry = %v", err)
	}
	// Unknown, malformed and other-shaped digests are indistinguishable.
	for _, d := range [][]byte{digestOf("unknown"), make([]byte, 32), digestOf("A")[:31], nil} {
		if _, _, err := restarted.Session(ctx, d, now); !errors.Is(err, ErrSessionInvalid) {
			t.Fatalf("digest %x = %v, want %v", d, err, ErrSessionInvalid)
		}
	}
	// The stored row holds the digest only: no token value column exists.
	var columns []string
	db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'auth_sessions' ORDER BY ordinal_position`).Scan(&columns)
	if strings.Join(columns, ",") != "digest,user_id,created_at,expires_at,revoked_at" {
		t.Fatalf("auth_sessions columns = %v", columns)
	}

	// Revoke: exactly one caller wins, and the session stops resolving at once.
	revoked, err := restarted.RevokeSession(ctx, digestA, now.Add(time.Hour))
	if err != nil || !revoked {
		t.Fatalf("revoke = %v %v", revoked, err)
	}
	if again, err := store.RevokeSession(ctx, digestA, now.Add(2*time.Hour)); err != nil || again {
		t.Fatalf("second revoke = %v %v", again, err)
	}
	if _, _, err := store.Session(ctx, digestA, now); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("revoked session still valid: %v", err)
	}
	if got := scalar(t, db, `SELECT count(*) FROM auth_sessions WHERE digest = ? AND revoked_at = ?`, digestA, now.Add(time.Hour).UTC()); got != 1 {
		t.Fatal("revocation was not persisted with the supplied time")
	}
	if got, err := store.RevokeSession(ctx, digestOf("unknown"), now); err != nil || got {
		t.Fatalf("revoking an unknown digest = %v %v", got, err)
	}

	// Two users: each session maps to its own ledger only.
	digestB := digestOf("B")
	if err := store.CreateSession(ctx, accountB, digestB, now, expires); err != nil {
		t.Fatal(err)
	}
	svc := usecase.NewService(NewStore(db), fixedDay("2026-12-16"))
	for _, c := range []struct {
		name, wantAccount, wantLedger string
		digest                        []byte
		wantErr                       error
	}{
		{"revoked A", "", "", digestA, ErrSessionInvalid},
		{"live B", accountB, ledgerB, digestB, nil},
	} {
		gotAccount, gotLedger, err := restarted.Session(ctx, c.digest, now)
		if !errors.Is(err, c.wantErr) || gotAccount != c.wantAccount || gotLedger != c.wantLedger {
			t.Fatalf("%s = %q %q %v, want %q %q %v", c.name, gotAccount, gotLedger, err, c.wantAccount, c.wantLedger, c.wantErr)
		}
	}
	if got := scalar(t, db, `SELECT count(*) FROM auth_sessions WHERE user_id = ?::uuid AND digest = ?`, accountB, digestB); got != 1 {
		t.Fatal("B's session is not stored under B")
	}
	// Knowing A's account id does not put it into B's snapshot.
	if got := scalar(t, db, `SELECT count(*) FROM accounts WHERE ledger_id = ?::uuid`, ledgerB); got != 0 {
		t.Fatal("A's account is in B's ledger")
	}
	_, bodyB, err := svc.Snapshot(ctx, ledgerB)
	if err != nil || string(bodyB) != emptySnapshot("2026-12-16") {
		t.Fatalf("B's snapshot exposes A's data: %v %s", err, bodyB)
	}
	_, bodyA, err := svc.Snapshot(ctx, ledgerA)
	if err != nil || !bytes.Contains(bodyA, []byte(`"private-a":7000`)) || bytes.Contains(bodyA, []byte("null")) {
		t.Fatalf("A's snapshot = %v %s", err, bodyA)
	}
	// Database backstop: B's ledger cannot reference A's account even without a filter.
	if err := db.Exec(`INSERT INTO entries (ledger_id, id, kind, account_id, amount, name, icon, entry_date) VALUES (?::uuid, 'forged', 'expense', 'private-a', -1, 'x', 'Wallet', DATE '2026-12-16')`, ledgerB).Error; err == nil {
		t.Fatal("B's ledger linked to A's account")
	}
	if hex.EncodeToString(digestA) == hex.EncodeToString(digestB) {
		t.Fatal("test digests collide")
	}
}

// TestAuthStoreWritesNothingToLogs runs every auth call, including failing ones,
// on a pool whose GORM logger prints SQL and bound arguments at Info level.
// Username, hash, digest and DSN must appear in neither that output nor any
// returned error text.
func TestAuthStoreWritesNothingToLogs(t *testing.T) {
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("set %s to run PostgreSQL integration tests", testDSNEnv)
	}
	var logs bytes.Buffer
	loud, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.New(log.New(&logs, "", 0), gormlogger.Config{LogLevel: gormlogger.Info}),
	})
	if err != nil {
		t.Fatal(err)
	}
	loudSQL, err := loud.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = loudSQL.Close() })
	if err := Migrate(context.Background(), loud); err != nil {
		t.Fatal(err)
	}
	logs.Reset()

	store := NewAuthStore(loud)
	ctx := context.Background()
	username := freshUsername(t)
	digest := digestOf("log")
	now := time.Now()
	later := now.Add(time.Hour)
	accountID, _, err := store.Provision(ctx, username, synthHash, "2026-12-16", catalogFixture())
	if err != nil {
		t.Fatal(err)
	}
	// Happy paths.
	_, _, _, _ = store.Credential(ctx, username)
	_ = store.CreateSession(ctx, accountID, digest, now, later)
	_, _, _ = store.Session(ctx, digest, now)
	// Failing paths: taken username, duplicate digest, unknown user, expired
	// session, and a driver failure (not a uuid) that must be wrapped.
	_, _, errTaken := store.Provision(ctx, username, synthHash, "2026-12-16", nil)
	errExists := store.CreateSession(ctx, accountID, digest, now, later)
	errUnknown := store.CreateSession(ctx, "00000000-0000-0000-0000-000000000000", digestOf("ghost"), now, later)
	errDriver := store.CreateSession(ctx, "not-a-uuid", digestOf("ghost"), now, later)
	_, _, errExpired := store.Session(ctx, digest, now.Add(2*time.Hour))
	_, _, _, errNoUser := store.Credential(ctx, freshUsername(t))
	_, _ = store.RevokeSession(ctx, digest, later)
	_, _, errRevoked := store.Session(ctx, digest, now)
	for _, c := range []struct {
		name string
		err  error
		want error
	}{
		{"taken", errTaken, ErrUsernameTaken},
		{"exists", errExists, ErrSessionExists},
		{"unknown", errUnknown, ErrUnknownUser},
		{"driver failure", errDriver, ErrStore},
		{"expired", errExpired, ErrSessionInvalid},
		{"no user", errNoUser, ErrUnknownUser},
		{"revoked", errRevoked, ErrSessionInvalid},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.err, c.want)
		}
		for _, secret := range []string{synthHash, "not-a-uuid"} {
			if strings.Contains(c.err.Error(), secret) {
				t.Errorf("%s error text carries an argument", c.name)
			}
		}
	}
	var authErr *AuthError
	if !errors.As(errDriver, &authErr) || authErr.Op != "session.create" {
		t.Fatalf("driver failure was not wrapped: %v", errDriver)
	}
	for _, secret := range []string{synthHash, hex.EncodeToString(digest), dsn, username} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log output contains credential material")
		}
	}
	if got := scalar(t, loud, `SELECT count(*) FROM auth_sessions WHERE digest = ?`, digest); got != 1 {
		t.Fatalf("failing session calls wrote rows: %d", got)
	}
}

// The migration itself is additive: 0002 changes no 0001 object.
func TestMigration0002IsAdditive(t *testing.T) {
	db := testDB(t)
	rows, err := db.Raw(`SELECT version FROM schema_migrations ORDER BY version`).Rows()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var versions []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	if strings.Join(versions, ",") != "0001_init.sql,0002_auth.sql" {
		t.Fatalf("applied versions = %v", versions)
	}
	var seeded string
	if err := db.Raw(`SELECT moneko_seed_ledger('additive-check', '2026-12-16')`).Scan(&seeded).Error; err != nil || seeded == "" {
		t.Fatalf("0001 seed function changed: %q %v", seeded, err)
	}
	if got := scalar(t, db, `SELECT next_account_serial FROM ledgers WHERE owner_id = 'additive-check'`); got != 4 {
		t.Fatalf("0001 default changed: next_account_serial = %d", got)
	}
	// Build 0001 alone in a scratch schema and diff it against the migrated
	// public schema: columns, constraints and indexes of every 0001 table.
	const scratch = "additive_check_0001"
	cleanup := func() { db.Exec(`DROP SCHEMA IF EXISTS ` + scratch + ` CASCADE`) }
	cleanup()
	t.Cleanup(cleanup)
	if err := db.Exec(`CREATE SCHEMA ` + scratch).Error; err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := conn.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The embedded 0001 file runs on one pinned connection, inside the scratch schema.
	if _, err := raw.ExecContext(context.Background(), `SET search_path TO `+scratch); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(context.Background(), migrationFiles[0].sql); err != nil {
		t.Fatalf("0001 alone: %v", err)
	}
	catalog := func(schema string) string {
		return `(
			SELECT table_name || ': column ' || column_name || ' ' || data_type || ' nullable=' || is_nullable || ' default=' || coalesce(column_default, '')
			FROM information_schema.columns WHERE table_schema = '` + schema + `' AND table_name <> 'schema_migrations'
			UNION ALL
			SELECT c.relname || ': constraint ' || replace(pg_get_constraintdef(t.oid), '` + schema + `.', '')
			FROM pg_constraint t JOIN pg_class c ON c.oid = t.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = '` + schema + `' AND c.relname <> 'schema_migrations'
			UNION ALL
			SELECT tablename || ': ' || regexp_replace(indexdef, 'INDEX \S+ ON \S+', 'INDEX ON')
			FROM pg_indexes WHERE schemaname = '` + schema + `' AND tablename <> 'schema_migrations'
		)`
	}
	var onlyPublic, onlyScratch []string
	if err := db.Raw(`SELECT * FROM ` + catalog("public") + ` EXCEPT SELECT * FROM ` + catalog(scratch)).Scan(&onlyPublic).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`SELECT * FROM ` + catalog(scratch) + ` EXCEPT SELECT * FROM ` + catalog("public")).Scan(&onlyScratch).Error; err != nil {
		t.Fatal(err)
	}
	// 0002 legitimately adds the users and auth_sessions tables to public.
	var unexpected []string
	for _, row := range onlyPublic {
		if !strings.HasPrefix(row, "users:") && !strings.HasPrefix(row, "auth_sessions:") {
			unexpected = append(unexpected, row)
		}
	}
	if len(unexpected) != 0 || len(onlyScratch) != 0 {
		t.Fatalf("0001 objects differ after 0002: changed=%v removed=%v", unexpected, onlyScratch)
	}
}

// TestIsConstraintReadsTheTypedDriverError needs no database: classification
// depends on SQLSTATE and constraint name only, never on error text.
func TestIsConstraintReadsTheTypedDriverError(t *testing.T) {
	base := &pgconn.PgError{Code: "23505", ConstraintName: "users_username_key", Message: `duplicate key value violates unique constraint "users_username_key"`}
	lookalike := errors.New(`ERROR: duplicate key value violates unique constraint "users_username_key" (SQLSTATE 23505)`)
	fk := &pgconn.PgError{Code: "23503", ConstraintName: "auth_sessions_user_id_fkey"}
	for _, c := range []struct {
		name             string
		err              error
		code, constraint string
		want             bool
	}{
		{"match", base, "23505", "users_username_key", true},
		{"wrapped", fmt.Errorf("tx: %w", base), "23505", "users_username_key", true},
		{"other unique constraint", base, "23505", "auth_sessions_pkey", false},
		{"other code", base, "23503", "users_username_key", false},
		{"foreign key", fk, "23503", "auth_sessions_user_id_fkey", true},
		{"foreign key is not unique", fk, "23505", "auth_sessions_user_id_fkey", false},
		{"text only", lookalike, "23505", "users_username_key", false},
		{"nil", nil, "23505", "users_username_key", false},
	} {
		if got := isConstraint(c.err, c.code, c.constraint); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
}
