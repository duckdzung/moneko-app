package httpapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

// safeBuffer is a threadsafe log sink: the HTTP log line is written on the
// handler goroutine before the response completes.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := strings.TrimSpace(b.buf.String())
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// memStore is the smallest in-memory port double that can commit, so the
// handler's success and error paths can be classified through a real router.
type memStore struct{ failWith error }

func (m *memStore) InLedgerTx(_ context.Context, _ string, write bool, fn func(usecase.LedgerTx) error) error {
	if m.failWith != nil {
		return m.failWith
	}
	return fn(&memTx{write: write})
}

type memTx struct {
	write bool
	rows  []domain.Transaction
}

func (t *memTx) Ledger(context.Context) (int64, string, error) { return 0, "2026-12-16", nil }
func (t *memTx) Accounts(context.Context) ([]domain.Account, error) {
	return []domain.Account{{ID: "bank-1", Serial: 1, Type: "bank"}, {ID: "wallet-1", Serial: 2, Type: "ewallet"}}, nil
}
func (t *memTx) Categories(context.Context) ([]domain.Category, error) {
	return []domain.Category{{ID: "e101", Type: "expense"}}, nil
}
func (t *memTx) Transactions(context.Context) ([]domain.Transaction, error) {
	if len(t.rows) == 0 {
		return []domain.Transaction{}, nil
	}
	return t.rows, nil
}
func (t *memTx) Receipt(context.Context, string) (*domain.Receipt, error) { return nil, nil }
func (t *memTx) InsertTransaction(_ context.Context, row domain.Transaction) error {
	t.rows = append(t.rows, row)
	return nil
}
func (t *memTx) Advance(context.Context, int64, string) error { return nil }
func (t *memTx) InsertReceipt(context.Context, string, domain.Receipt) error {
	return nil
}

func TestHTTPLogAgreesWithCommandOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := &safeBuffer{}
	tel, err := telemetry.Setup(telemetry.Config{LogOutput: logs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	cases := []struct {
		name, method, body string
		headers            map[string]string
		store              usecase.Store
		status             int
		outcome            string
	}{
		{"read", http.MethodGet, "", nil, &memStore{}, http.StatusOK, telemetry.OutcomeOK},
		{"transfer", http.MethodPost, validBody, nil, &memStore{}, http.StatusOK, telemetry.OutcomeOK},
		{"malformed body", http.MethodPost, `{"type":`, nil, &memStore{}, http.StatusBadRequest, telemetry.OutcomeInvalid},
		{"bad header", http.MethodPost, validBody, map[string]string{HeaderExpectedRevision: "x"}, &memStore{}, http.StatusBadRequest, telemetry.OutcomeInvalid},
		{"unsupported command", http.MethodPost, `{"type":"recurring.sync"}`, nil, &memStore{}, http.StatusUnprocessableEntity, telemetry.OutcomeRejected},
		{"rule rejection", http.MethodPost, strings.Replace(validBody, `"wallet-1"`, `"gone"`, 1), nil, &memStore{}, http.StatusUnprocessableEntity, telemetry.OutcomeRejected},
		{"stale revision", http.MethodPost, validBody, map[string]string{HeaderExpectedRevision: "1"}, &memStore{}, http.StatusConflict, telemetry.OutcomeConflict},
		{"store failed", http.MethodPost, validBody, nil, &memStore{failWith: errors.New("database unavailable")}, http.StatusInternalServerError, telemetry.OutcomeUnavailable},
		{"commit uncertain", http.MethodPost, validBody, nil, &lostAckStore{}, http.StatusInternalServerError, telemetry.OutcomeUncertain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(logs.lines())
			router, err := NewRouter(Dependencies{
				Service:   usecase.NewService(tc.store, fixedClock()),
				Identity:  fixedIdentity{ledgerID: "ledger-A"},
				Telemetry: tel,
			})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(router)
			defer server.Close()

			path := PathCommands
			if tc.method == http.MethodGet {
				path = PathSnapshot
			}
			req, _ := http.NewRequest(tc.method, server.URL+path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			body.ReadFrom(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.status, body.String())
			}

			lines := logs.lines()
			if len(lines) != before+1 {
				t.Fatalf("expected exactly one log line, got %d:\n%s", len(lines)-before, strings.Join(lines[before:], "\n"))
			}
			line := lines[before]
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("log line is not JSON: %s", line)
			}
			if entry["event"] != "http.request" || entry["outcome"] != tc.outcome {
				t.Fatalf("http log = %s, want outcome %q", line, tc.outcome)
			}
			for _, key := range []string{"request_id", "trace_id", "span_id", "route", "method", "status"} {
				if _, ok := entry[key]; !ok {
					t.Errorf("log line missing %q: %s", key, line)
				}
			}
			for _, secret := range []string{"bank-1", "wallet-1", "Nạp ví", "100000", "database unavailable", "ledger-A"} {
				if strings.Contains(line, secret) {
					t.Errorf("log line contains %q: %s", secret, line)
				}
			}
		})
	}
}

// lostAckStore accepts the callback and then fails, as a connection dropped at
// commit would: the use case must report it as uncertain, never as a rollback.
type lostAckStore struct{}

func (lostAckStore) InLedgerTx(_ context.Context, _ string, _ bool, fn func(usecase.LedgerTx) error) error {
	if err := fn(&memTx{}); err != nil {
		return err
	}
	return errors.New("connection lost at commit acknowledgement")
}
