package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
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
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// These tests run against a real, disposable PostgreSQL and are skipped when
// MONEKO_TEST_DSN is unset. A unit-only run therefore never claims DB coverage.
const testDSNEnv = "MONEKO_TEST_DSN"

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("set %s to run PostgreSQL integration tests", testDSNEnv)
	}
	gin.SetMode(gin.TestMode)
	db, err := Open(dsn, 8, 4)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

var ownerSeq int64

// newLedger seeds a private ledger for a fresh synthetic owner, so tests never share data.
func newLedger(t *testing.T, db *gorm.DB, day string) string {
	t.Helper()
	owner := fmt.Sprintf("it-%d-%d", time.Now().UnixNano(), atomic.AddInt64(&ownerSeq, 1))
	id, err := EnsureSeeded(context.Background(), db, owner, day)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return id
}

func fixedDay(day string) usecase.Clock {
	return func(context.Context) time.Time {
		parsed, _ := time.Parse("2006-01-02", day)
		return parsed.In(domain.Location).Add(9 * time.Hour)
	}
}

// api is one "process": its own store, clock and identity. Building a second one
// over the same database is the restart test.
type api struct {
	*httptest.Server
	store *Store
}

func startAPI(t *testing.T, db *gorm.DB, day, ledgerID string) *api {
	t.Helper()
	store := NewStore(db)
	router, err := httpapi.NewRouter(httpapi.Dependencies{
		Service:  usecase.NewService(store, fixedDay(day)),
		Identity: testIdentity{ledgerID: ledgerID},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return &api{Server: server, store: store}
}

// testIdentity is injected only by this test file; the shipped binary has no equivalent.
type testIdentity struct{ ledgerID string }

func (i testIdentity) LedgerID(*gin.Context) (string, bool) { return i.ledgerID, true }

const transferBody = `{"type":"transaction.save","id":"tx-100","draft":{"kind":"transfer","amount":100000,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":5000,"feeCategory":"e101","note":"Nạp ví"}}`

func (a *api) do(t *testing.T, method, path, body string, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, a.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw, resp.Header
}

// commandData extracts the snapshot bytes from {"ok":true,"data":...}.
func commandData(t *testing.T, body []byte) []byte {
	t.Helper()
	const prefix, suffix = `{"ok":true,"data":`, `}`
	if !bytes.HasPrefix(body, []byte(prefix)) || !bytes.HasSuffix(body, []byte(suffix)) {
		t.Fatalf("not a success envelope: %s", body)
	}
	return body[len(prefix) : len(body)-len(suffix)]
}

func scalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var out int64
	if err := db.Raw(query, args...).Scan(&out).Error; err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return out
}

func TestMigrationAndSeedOnEmptyDatabase(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	// Applying again is a no-op: versioned migrations never re-run.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	// Every embedded version is applied exactly once, 0001 first.
	if got := scalar(t, db, `SELECT count(*) FROM schema_migrations`); got != int64(len(migrationFiles)) {
		t.Fatalf("applied migrations = %d, want %d", got, len(migrationFiles))
	}
	if migrationFiles[0].name != "0001_init.sql" || migrationFiles[1].name != "0002_auth.sql" || len(migrationFiles) != 2 {
		t.Fatalf("unexpected migration set: %v", []string{migrationFiles[0].name, migrationFiles[1].name})
	}

	ledgerID := newLedger(t, db, "2026-12-16")
	again, err := EnsureSeeded(ctx, db, ledgerOwner(t, db, ledgerID), "2030-01-01")
	if err != nil || again != ledgerID {
		t.Fatalf("seed not idempotent: %q %q %v", ledgerID, again, err)
	}
	if rev := scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID); rev != 0 {
		t.Fatalf("reseed changed revision to %d", rev)
	}

	api := startAPI(t, db, "2026-12-16", ledgerID)
	status, body, header := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if status != http.StatusOK || header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("GET = %d %s", status, body)
	}
	for _, want := range []string{`"version":"v1","revision":0,"businessDay":"2026-12-16"`, `"balances":{"cash-1":1500000,"bank-1":40000000,"wallet-1":2000000}`, `"totals":{"income":20000000,"expense":600000}`, `"rules":[]`, `"budgets":[]`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("seed snapshot missing %s", want)
		}
	}
	for table, want := range map[string]int64{"accounts": 3, "categories": 48, "entries": 5, "command_receipts": 0} {
		if got := scalar(t, db, `SELECT count(*) FROM `+table+` WHERE ledger_id = ?::uuid`, ledgerID); got != want {
			t.Errorf("%s = %d, want %d", table, got, want)
		}
	}
	t.Logf("seed snapshot bytes=%d", len(body))
}

func ledgerOwner(t *testing.T, db *gorm.DB, ledgerID string) string {
	t.Helper()
	var owner string
	db.Raw(`SELECT owner_id FROM ledgers WHERE id = ?::uuid`, ledgerID).Scan(&owner)
	return owner
}

func TestTransferWithFeeReadBackAfterRestart(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	before := startAPI(t, db, "2026-12-16", ledgerID)
	status, body, header := before.do(t, http.MethodPost, httpapi.PathCommands, transferBody, nil)
	if status != http.StatusOK {
		t.Fatalf("POST = %d %s", status, body)
	}
	if got := header.Get(httpapi.HeaderConflictKind); got != "" {
		t.Fatalf("unexpected conflict header %q", got)
	}
	result := commandData(t, body)
	if !strings.Contains(string(result), `"revision":1,"businessDay":"2026-12-16"`) ||
		!strings.Contains(string(result), `"balances":{"cash-1":1500000,"bank-1":39895000,"wallet-1":2100000}`) ||
		!strings.Contains(string(result), `"totals":{"income":20000000,"expense":605000}`) {
		t.Fatalf("unexpected snapshot: %s", result)
	}
	if !bytes.Contains(result, []byte(`"id":"tx-100","name":"Chuyển khoản","icon":"ArrowLeftRight","kind":"transfer","account":"bank-1","source":"bank-1","target":"wallet-1","amount":100000,"fee":5000,"feeCategoryId":"e101","note":"Nạp ví","date":"2026-12-16"`)) {
		t.Fatalf("transfer row shape: %s", result)
	}

	// Assert persisted state directly, not through HTTP.
	checks := []struct {
		name  string
		query string
		want  int64
	}{
		{"revision", `SELECT revision FROM ledgers WHERE id = ?::uuid`, 1},
		{"entries", `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, 6},
		{"receipts", `SELECT count(*) FROM command_receipts WHERE ledger_id = ?::uuid`, 0},
		{"stored fee", `SELECT fee FROM entries WHERE ledger_id = ?::uuid AND id = 'tx-100'`, 5000},
	}
	for _, c := range checks {
		if got := scalar(t, db, c.query, ledgerID); got != c.want {
			t.Errorf("%s = %d, want %d", c.name, got, c.want)
		}
	}
	var day string
	db.Raw(`SELECT to_char(business_day, 'YYYY-MM-DD') FROM ledgers WHERE id = ?::uuid`, ledgerID).Scan(&day)
	if day != "2026-12-16" {
		t.Fatalf("business day = %q", day)
	}

	// Restart: new process, same database. Identical revision, identical bytes.
	after := startAPI(t, db, "2026-12-20", ledgerID)
	status, read, _ := after.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET after restart = %d %s", status, read)
	}
	if !bytes.Equal(read, result) {
		t.Fatalf("snapshot after restart differs from the command result:\n%s\n%s", result, read)
	}

	// Same id again is a definitive conflict with no write.
	status, conflict, header := after.do(t, http.MethodPost, httpapi.PathCommands, transferBody, nil)
	if status != http.StatusConflict || !strings.Contains(string(conflict), `"code":"CONFLICT","message":"`+domain.MsgDuplicateID+`"`) {
		t.Fatalf("duplicate id = %d %s", status, conflict)
	}
	if scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID) != 1 {
		t.Fatal("duplicate id changed revision")
	}
}

func TestForcedFailureInsideTransactionRollsBackEverything(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	api := startAPI(t, db, "2026-12-17", ledgerID)
	_, before, _ := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)

	// Test-only fault: the entry row is written, then the transaction fails before commit.
	api.store.hooks.failAfterInsert = true
	status, body, _ := api.do(t, http.MethodPost, httpapi.PathCommands, transferBody,
		map[string]string{httpapi.HeaderIdempotencyKey: "rollback-key", httpapi.HeaderExpectedRevision: "0"})
	if status != http.StatusInternalServerError || !bytes.HasPrefix(body, []byte(`{"ok":false,"error":{"code":"INTERNAL"`)) {
		t.Fatalf("forced failure = %d %s", status, body)
	}
	if strings.Contains(string(body), "forced") {
		t.Fatalf("internal error text leaked: %s", body)
	}

	for _, c := range []struct {
		name, query string
		want        int64
	}{
		{"revision", `SELECT revision FROM ledgers WHERE id = ?::uuid`, 0},
		{"entries", `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, 5},
		{"receipts", `SELECT count(*) FROM command_receipts WHERE ledger_id = ?::uuid`, 0},
		{"business day", `SELECT count(*) FROM ledgers WHERE id = ?::uuid AND business_day = DATE '2026-12-16'`, 1},
	} {
		if got := scalar(t, db, c.query, ledgerID); got != c.want {
			t.Errorf("%s after rollback = %d, want %d", c.name, got, c.want)
		}
	}
	api.store.hooks.failAfterInsert = false
	_, after, _ := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(before, after) {
		t.Fatalf("snapshot changed after a rolled-back write:\n%s\n%s", before, after)
	}
	// The rolled-back command was never recorded: the same key is free to commit now.
	status, body, _ = api.do(t, http.MethodPost, httpapi.PathCommands, transferBody, map[string]string{httpapi.HeaderIdempotencyKey: "rollback-key"})
	if status != http.StatusOK || scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID) != 1 {
		t.Fatalf("retry after certain rollback = %d %s", status, body)
	}
}

func TestLostReplyAfterCommitIsRecoveredByIdempotentReplay(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	api := startAPI(t, db, "2026-12-16", ledgerID)

	// Test-only fault: COMMIT succeeds, then the connection "drops" before the reply.
	api.store.hooks.failAfterCommit = true
	status, lost, _ := api.do(t, http.MethodPost, httpapi.PathCommands, transferBody, map[string]string{httpapi.HeaderIdempotencyKey: "order-1"})
	if status != http.StatusInternalServerError {
		t.Fatalf("lost reply = %d %s", status, lost)
	}
	if got := scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID); got != 6 {
		t.Fatalf("entries after lost reply = %d, the write did commit", got)
	}
	if got := scalar(t, db, `SELECT count(*) FROM command_receipts WHERE ledger_id = ?::uuid AND idempotency_key = 'order-1'`, ledgerID); got != 1 {
		t.Fatalf("receipt count = %d", got)
	}
	api.store.hooks.failAfterCommit = false

	// The client only knows the request failed. Replaying the identical request with
	// the same key returns the stored outcome; even its stale revision is ignored.
	status, replay, _ := api.do(t, http.MethodPost, httpapi.PathCommands, transferBody,
		map[string]string{httpapi.HeaderIdempotencyKey: "order-1", httpapi.HeaderExpectedRevision: "0"})
	if status != http.StatusOK {
		t.Fatalf("replay = %d %s", status, replay)
	}
	_, current, _ := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(commandData(t, replay), current) {
		t.Fatalf("replay is not the committed result:\n%s\n%s", replay, current)
	}
	if scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID) != 6 || scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID) != 1 {
		t.Fatal("replay re-executed the transfer")
	}

	// Same key, different content: rejected without a write.
	changed := strings.Replace(transferBody, `"amount":100000`, `"amount":100001`, 1)
	status, mismatch, conflictHeader := api.do(t, http.MethodPost, httpapi.PathCommands, changed, map[string]string{httpapi.HeaderIdempotencyKey: "order-1"})
	if status != http.StatusConflict || conflictHeader.Get(httpapi.HeaderConflictKind) != "idempotency-key" || !strings.Contains(string(mismatch), domain.MsgKeyMismatch) {
		t.Fatalf("key reuse = %d %s header=%q", status, mismatch, conflictHeader.Get(httpapi.HeaderConflictKind))
	}

	// No key and a stale precondition: rejected as a conflict, nothing written.
	second := strings.Replace(transferBody, `"id":"tx-100"`, `"id":"tx-101"`, 1)
	status, stale, staleHeader := api.do(t, http.MethodPost, httpapi.PathCommands, second, map[string]string{httpapi.HeaderExpectedRevision: "0"})
	if status != http.StatusConflict || staleHeader.Get(httpapi.HeaderConflictKind) != "revision" || !strings.Contains(string(stale), domain.MsgStaleRevision) {
		t.Fatalf("stale revision = %d %s header=%q", status, stale, staleHeader.Get(httpapi.HeaderConflictKind))
	}
	if scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID) != 6 || scalar(t, db, `SELECT count(*) FROM command_receipts WHERE ledger_id = ?::uuid`, ledgerID) != 1 {
		t.Fatal("rejected writes changed the ledger")
	}
}

// TestTwoSameRevisionWritesSerializeOnTheLedgerLock uses a barrier instead of sleeps:
// request A holds the ledger lock until request B is about to ask for it.
func TestTwoSameRevisionWritesSerializeOnTheLedgerLock(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	store := NewStore(db)
	roleKey := struct{}{}
	locked := make(chan struct{})
	arrived := make(chan struct{})
	release := make(chan struct{})
	store.hooks.afterLock = func(ctx context.Context, id string) {
		if ctx.Value(roleKey) == "A" {
			close(locked)
			<-release // hold the FOR UPDATE lock until B is waiting for it
		}
	}
	store.hooks.beforeLock = func(ctx context.Context, _ string) {
		if ctx.Value(roleKey) == "B" {
			close(arrived) // B will now BEGIN and block on FOR UPDATE until A commits
		}
	}
	router, err := httpapi.NewRouter(httpapi.Dependencies{Service: usecase.NewService(store, fixedDay("2026-12-16")), Identity: testIdentity{ledgerID: ledgerID}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), roleKey, r.Header.Get("X-Test-Role")))
		router.ServeHTTP(w, r)
	}))
	defer server.Close()

	type reply struct {
		status int
		body   []byte
		kind   string
	}
	send := func(role, id string) reply {
		req, _ := http.NewRequest(http.MethodPost, server.URL+httpapi.PathCommands, strings.NewReader(strings.Replace(transferBody, `"id":"tx-100"`, `"id":"`+id+`"`, 1)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Role", role)
		req.Header.Set(httpapi.HeaderExpectedRevision, "0")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Errorf("%s: %v", role, err)
			return reply{status: -1}
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return reply{status: resp.StatusCode, body: raw, kind: resp.Header.Get(httpapi.HeaderConflictKind)}
	}

	var a, b reply
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		a = send("A", "tx-a")
	}()
	<-locked // A holds the ledger lock
	go func() {
		defer wg.Done()
		b = send("B", "tx-b")
	}()
	<-arrived
	close(release)
	wg.Wait()

	winner, loser := a, b
	if a.status != http.StatusOK {
		winner, loser = b, a
	}
	if winner.status != http.StatusOK || loser.status != http.StatusConflict || loser.kind != "revision" {
		t.Fatalf("A=%d/%q B=%d/%q", a.status, a.kind, b.status, b.kind)
	}
	if !bytes.Contains(winner.body, []byte(`"kind":"transfer"`)) || !strings.Contains(string(loser.body), domain.MsgStaleRevision) {
		t.Fatalf("winner=%s loser=%s", winner.body, loser.body)
	}
	if scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID) != 6 || scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID) != 1 {
		t.Fatalf("same-revision writes did not serialize: entries=%d revision=%d",
			scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID),
			scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ledgerID))
	}
}

func TestBusinessDayIsStablePerRevisionAcrossRollover(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	api := startAPI(t, db, "2026-12-16", ledgerID)
	status, first, _ := api.do(t, http.MethodPost, httpapi.PathCommands, transferBody, nil)
	if status != http.StatusOK {
		t.Fatalf("POST = %d %s", status, first)
	}
	snapshot1 := commandData(t, first)
	if !strings.Contains(string(snapshot1), `"revision":1,"businessDay":"2026-12-16"`) {
		t.Fatalf("snapshot 1 = %s", snapshot1)
	}

	// Days pass without any write: a restart on 2026-12-20 reads revision 1 unchanged.
	restarted := startAPI(t, db, "2026-12-20", ledgerID)
	_, read, _ := restarted.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(read, snapshot1) {
		t.Fatalf("same revision differs across the business-day rollover:\n%s\n%s", snapshot1, read)
	}

	// The next write stores the new business day together with the new revision.
	second := strings.Replace(transferBody, `"id":"tx-100"`, `"id":"tx-101"`, 1)
	status, secondBody, _ := restarted.do(t, http.MethodPost, httpapi.PathCommands, second, nil)
	if status != http.StatusOK || !strings.Contains(string(secondBody), `"revision":2,"businessDay":"2026-12-20"`) {
		t.Fatalf("snapshot 2 = %d %s", status, secondBody)
	}
	if day := scalar(t, db, `SELECT count(*) FROM ledgers WHERE id = ?::uuid AND business_day = DATE '2026-12-20'`, ledgerID); day != 1 {
		t.Fatal("business day was not persisted with the write")
	}
	again := startAPI(t, db, "2027-01-01", ledgerID)
	_, read2, _ := again.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(read2, commandData(t, secondBody)) {
		t.Fatalf("revision 2 differs after restart:\n%s\n%s", secondBody, read2)
	}
}

func TestSecondIdentityCannotReadOrWriteTheFirstLedger(t *testing.T) {
	db := testDB(t)
	ownerA := newLedger(t, db, "2026-12-16")
	ownerB := newLedger(t, db, "2026-12-16")
	if ownerA == ownerB {
		t.Fatal("seed returned one ledger for two owners")
	}
	apiA := startAPI(t, db, "2026-12-16", ownerA)
	apiB := startAPI(t, db, "2026-12-16", ownerB)

	status, written, _ := apiA.do(t, http.MethodPost, httpapi.PathCommands, transferBody, nil)
	if status != http.StatusOK {
		t.Fatalf("A write = %d %s", status, written)
	}
	_, snapshotA, _ := apiA.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	_, snapshotB, _ := apiB.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if bytes.Contains(snapshotB, []byte("tx-100")) || !bytes.Contains(snapshotB, []byte(`"revision":0`)) {
		t.Fatalf("B's snapshot exposes A's transfer: %s", snapshotB)
	}
	if bytes.Equal(snapshotA, snapshotB) {
		t.Fatal("two ledgers returned one snapshot")
	}
	// B's ledger is untouched by A's write.
	if scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ownerB) != 0 {
		t.Fatal("A's write changed B's revision")
	}

	// A private account that exists only in A's ledger.
	if err := db.Exec(`INSERT INTO accounts (ledger_id, id, serial, label, type, opening_balance, icon, tone, note) VALUES (?::uuid, 'a-private', 9, 'Riêng', 'cash', 1000, 'Banknote', 'green', '')`, ownerA).Error; err != nil {
		t.Fatal(err)
	}
	private := strings.Replace(transferBody, `"target":"wallet-1"`, `"target":"a-private"`, 1)
	status, denied, _ := apiB.do(t, http.MethodPost, httpapi.PathCommands, private, nil)
	if status != http.StatusUnprocessableEntity || !strings.Contains(string(denied), domain.MsgTargetAccount) {
		t.Fatalf("B referencing A's account = %d %s", status, denied)
	}
	privateSource := strings.Replace(transferBody, `"account":"bank-1"`, `"account":"a-private"`, 1)
	status, denied, _ = apiB.do(t, http.MethodPost, httpapi.PathCommands, privateSource, nil)
	if status != http.StatusUnprocessableEntity || !strings.Contains(string(denied), domain.MsgSourceAccount) {
		t.Fatalf("B referencing A's account as source = %d %s", status, denied)
	}
	_, afterB, _ := apiB.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(snapshotB, afterB) || scalar(t, db, `SELECT revision FROM ledgers WHERE id = ?::uuid`, ownerB) != 0 {
		t.Fatal("denied cross-ledger write changed B")
	}
	if scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ownerA) != 6 {
		t.Fatal("denied cross-ledger write changed A")
	}

	// Database backstop: even a query that forgot the ledger filter cannot link B to A's account.
	err := db.Exec(`INSERT INTO entries (ledger_id, id, kind, account_id, target_id, amount, fee, name, icon, note, entry_date) VALUES (?::uuid, 'forged', 'transfer', 'bank-1', 'a-private', 1, 0, 'x', 'Wallet', '', DATE '2026-12-16')`, ownerB).Error
	if err == nil || !strings.Contains(err.Error(), "violates foreign key constraint") {
		t.Fatalf("cross-ledger entry was accepted by the database: %v", err)
	}

	// Idempotency keys are ledger-scoped: the same key commits independently in each ledger.
	key := map[string]string{httpapi.HeaderIdempotencyKey: "shared-key"}
	statusA, bodyA, _ := apiA.do(t, http.MethodPost, httpapi.PathCommands, strings.Replace(transferBody, `"tx-100"`, `"tx-a2"`, 1), key)
	statusB, bodyB, _ := apiB.do(t, http.MethodPost, httpapi.PathCommands, strings.Replace(transferBody, `"tx-100"`, `"tx-b1"`, 1), key)
	if statusA != http.StatusOK || statusB != http.StatusOK {
		t.Fatalf("ledger-scoped keys: A=%d B=%d", statusA, statusB)
	}
	if !bytes.Contains(bodyA, []byte(`"revision":2`)) || !bytes.Contains(bodyB, []byte(`"revision":1`)) {
		t.Fatalf("ledger revisions leaked: A=%s B=%s", bodyA, bodyB)
	}
	if got := scalar(t, db, `SELECT count(*) FROM command_receipts WHERE idempotency_key = 'shared-key' AND ledger_id IN (?::uuid, ?::uuid)`, ownerA, ownerB); got != 2 {
		t.Fatalf("receipts for shared key = %d, want one per ledger", got)
	}
}

// TestCanonicalOrderSurvivesTiedTimestamps controls the tie-break directly:
// every row of one date gets the same created_at, so only the id decides.
func TestCanonicalOrderSurvivesTiedTimestamps(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	api := startAPI(t, db, "2026-12-16", ledgerID)
	// Same date as seed-tx-1 and seed-tx-2, written last.
	body := strings.Replace(transferBody, `"date":"2026-12-16"`, `"date":"2026-12-04"`, 1)
	status, resp, _ := api.do(t, http.MethodPost, httpapi.PathCommands, body, nil)
	if status != http.StatusOK {
		t.Fatalf("POST = %d %s", status, resp)
	}
	// As written, the new row is newest: first among rows of its date.
	if got := transactionIDs(t, commandData(t, resp)); got[0] != "tx-100" {
		t.Fatalf("newest row is not first: %v", got)
	}
	// Force a tie: the response built in the transaction and a later read of the
	// same revision must both follow one persisted rule (date desc, id asc on tie).
	if err := db.Exec(`UPDATE entries SET created_at = DATE '2026-12-04 10:00:00+07'
		WHERE ledger_id = ?::uuid AND entry_date = DATE '2026-12-04'`, ledgerID).Error; err != nil {
		t.Fatal(err)
	}
	_, read, _ := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	got := transactionIDs(t, read)
	want := []string{"seed-tx-1", "seed-tx-2", "tx-100", "seed-tx-3", "seed-tx-4", "seed-tx-5"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tied timestamps order = %v, want %v", got, want)
	}
	// Same revision, same rule on repeated reads.
	_, again, _ := api.do(t, http.MethodGet, httpapi.PathSnapshot, "", nil)
	if !bytes.Equal(read, again) {
		t.Fatal("repeated read of one revision differs")
	}
}

func transactionIDs(t *testing.T, snapshot []byte) []string {
	t.Helper()
	var parsed struct {
		Transactions []struct {
			ID string `json:"id"`
		} `json:"transactions"`
	}
	if err := json.Unmarshal(snapshot, &parsed); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(parsed.Transactions))
	for _, row := range parsed.Transactions {
		ids = append(ids, row.ID)
	}
	return ids
}

func TestExplicitZeroValuesPersist(t *testing.T) {
	db := testDB(t)
	ledgerID := newLedger(t, db, "2026-12-16")
	api := startAPI(t, db, "2026-12-16", ledgerID)
	zeroFee := strings.Replace(strings.Replace(transferBody, `"fee":5000`, `"fee":0`, 1), `"feeCategory":"e101"`, `"feeCategory":""`, 1)
	zeroFee = strings.Replace(zeroFee, `"note":"Nạp ví"`, `"note":""`, 1)
	status, body, _ := api.do(t, http.MethodPost, httpapi.PathCommands, zeroFee, nil)
	if status != http.StatusOK {
		t.Fatalf("zero fee = %d %s", status, body)
	}
	if !bytes.Contains(body, []byte(`"amount":100000,"fee":0,"note":"","date":"2026-12-16"`)) || bytes.Contains(body, []byte("feeCategoryId")) {
		t.Fatalf("explicit zero not round-tripped: %s", body)
	}
	var fee int64
	var feeCategory, note sql.Null[string]
	row := db.Raw(`SELECT fee, fee_category_id, note FROM entries WHERE ledger_id = ?::uuid AND id = 'tx-100'`, ledgerID).Row()
	if err := row.Scan(&fee, &feeCategory, &note); err != nil {
		t.Fatal(err)
	}
	if fee != 0 || feeCategory.Valid || !note.Valid || note.V != "" {
		t.Fatalf("stored fee=%d feeCategory=%+v note=%+v", fee, feeCategory, note)
	}
}

// TestTelemetryBracketDoesNotChangeOutcomes runs the instrumented store on real
// PostgreSQL: a commit, a rollback and a forced post-commit fault all keep the
// same ledger results as without telemetry.
func TestTelemetryBracketDoesNotChangeOutcomes(t *testing.T) {
	db := testDB(t)
	tel, err := telemetry.Setup(telemetry.Config{LogOutput: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	ledgerID := newLedger(t, db, "2026-12-16")
	store := NewStoreWithTelemetry(db, tel)
	svc := usecase.NewService(store, fixedDay("2026-12-16"))
	ctx := context.Background()

	committed, err := svc.CreateTransfer(ctx, ledgerID, command("tx-t"), usecase.TransferOptions{})
	if err != nil || !committed.Committed {
		t.Fatalf("commit: %v %v", committed, err)
	}
	_, read, err := svc.Snapshot(ctx, ledgerID)
	if err != nil || !bytes.Equal(read, commandData(t, committed.Body)) {
		t.Fatalf("read differs from commit: %v", err)
	}

	store.hooks.failAfterInsert = true
	rolled, err := svc.CreateTransfer(ctx, ledgerID, command("tx-r"), usecase.TransferOptions{})
	var storeErr *usecase.StoreError
	if !errors.As(err, &storeErr) || rolled.Committed {
		t.Fatalf("rollback classified %v", err)
	}
	store.hooks.failAfterInsert = false

	store.hooks.failAfterCommit = true
	uncertain, err := svc.CreateTransfer(ctx, ledgerID, command("tx-u"), usecase.TransferOptions{})
	var uncertainErr *usecase.UncertainError
	if !errors.As(err, &uncertainErr) || uncertain.Committed {
		t.Fatalf("post-commit fault classified %v", err)
	}
	if got := scalar(t, db, `SELECT count(*) FROM entries WHERE ledger_id = ?::uuid`, ledgerID); got != 7 {
		t.Fatalf("entries = %d, want 7 (two commits, one rollback)", got)
	}
}

func command(id string) domain.TransferCommand {
	return domain.TransferCommand{ID: id, Kind: "transfer", Amount: 1000, Account: "bank-1", Target: "wallet-1", Date: "2026-12-16"}
}
