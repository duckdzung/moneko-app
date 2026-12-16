package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/gin-gonic/gin"
)

// fixedIdentity is a test-injected synthetic principal. Nothing like it is
// reachable from configuration or headers in the shipped binary.
type fixedIdentity struct{ ledgerID string }

func (f fixedIdentity) LedgerID(*gin.Context) (string, bool) { return f.ledgerID, f.ledgerID != "" }

// tripwireStore fails the test if any request reaches persistence.
type tripwireStore struct{ t *testing.T }

func (s *tripwireStore) InLedgerTx(context.Context, string, bool, func(usecase.LedgerTx) error) error {
	s.t.Helper()
	s.t.Fatal("request reached the ledger store")
	return errors.New("unreachable")
}

// failingStore models a store failure after the request was accepted.
type failingStore struct{ calls int }

func (s *failingStore) InLedgerTx(context.Context, string, bool, func(usecase.LedgerTx) error) error {
	s.calls++
	return errors.New("database unavailable")
}

func fixedClock() usecase.Clock {
	return func(context.Context) time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, domain.Location) }
}

func newTestServer(t *testing.T, ledgerID string, store usecase.Store) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router, err := NewRouter(Dependencies{Service: usecase.NewService(store, fixedClock()), Identity: fixedIdentity{ledgerID: ledgerID}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server
}

const validBody = `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":100000,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":5000,"feeCategory":"e101","note":"Nạp ví"}}`

func post(t *testing.T, server *httptest.Server, body string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, server.URL+PathCommands, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String(), resp.Header
}

func expectStatus(t *testing.T, status int, body string, want int, code string) {
	t.Helper()
	if status != want {
		t.Fatalf("status %d, want %d: %s", status, want, body)
	}
	if !strings.HasPrefix(body, `{"ok":false,"error":{"code":"`+code+`","message":"`) || !strings.HasSuffix(body, `"}}`) {
		t.Fatalf("unexpected error envelope: %s", body)
	}
}

func TestStrictJSONRejectsMalformedCommandsWithoutTouchingTheLedger(t *testing.T) {
	server := newTestServer(t, "ledger-A", &tripwireStore{t: t})
	cases := []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"not JSON", `transaction`},
		{"array", `[]`},
		{"null", `null`},
		{"string", `"transaction.save"`},
		{"missing type", `{"id":"tx-1"}`},
		{"null type", `{"type":null}`},
		{"trailing value", validBody + `{}`},
		{"unknown member", `{"type":"transaction.save","id":"tx-1","extra":1,"draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"unknown draft member", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":"","source":"x"}}`},
		{"duplicate member", `{"type":"transaction.save","type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"case-sensitive names", `{"Type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount as float", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":100000.0,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount as exponent", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1e5,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount as string", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":"100000","account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount null", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":null,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount missing", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"fee missing is not zero", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","feeCategory":"","note":""}}`},
		{"note missing is not empty", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":""}}`},
		{"draft null", `{"type":"transaction.save","id":"tx-1","draft":null}`},
		{"id null", `{"type":"transaction.save","id":null,"draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"id null bytes", "{\"type\":\"transaction.save\",\"id\":null,\"draft\":{\"kind\":\"transfer\",\"amount\":1,\"account\":\"bank-1\",\"target\":\"wallet-1\",\"category\":\"\",\"date\":\"2026-12-16\",\"fee\":0,\"feeCategory\":\"\",\"note\":\"\"}}"},
		{"invalid UTF-8", "{\"type\":\"transaction.save\",\"id\":\"tx-1\",\"draft\":{\"kind\":\"transfer\",\"amount\":1,\"account\":\"bank-1\",\"target\":\"wallet-1\",\"category\":\"\",\"date\":\"2026-12-16\",\"fee\":0,\"feeCategory\":\"\",\"note\":\"\xff\"}}"},
		{"zero amount", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":0,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"negative amount", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":-1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"fractional amount", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1.5,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount above safe integer", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":9007199254740992,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"amount beyond int64", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":99999999999999999999,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"negative fee", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":-1,"feeCategory":"","note":""}}`},
		{"impossible date", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-02-30","fee":0,"feeCategory":"","note":""}}`},
		{"non ISO date", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"16/12/2026","fee":0,"feeCategory":"","note":""}}`},
		{"id with space", `{"type":"transaction.save","id":"tx 1","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"reserved id", `{"type":"transaction.save","id":"__proto__","draft":{"kind":"transfer","amount":1,"account":"bank-1","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
		{"empty account", `{"type":"transaction.save","id":"tx-1","draft":{"kind":"transfer","amount":1,"account":"","target":"wallet-1","category":"","date":"2026-12-16","fee":0,"feeCategory":"","note":""}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body, headers := post(t, server, tc.body, nil)
			expectStatus(t, status, body, http.StatusBadRequest, string(domain.CodeInvalidBody))
			if got := headers.Get("Content-Type"); got != contentType {
				t.Fatalf("content-type %q", got)
			}
		})
	}
}

func TestTransportLevelRejections(t *testing.T) {
	server := newTestServer(t, "ledger-A", &tripwireStore{t: t})

	t.Run("wrong content type", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, server.URL+PathCommands, strings.NewReader(validBody))
		req.Header.Set("Content-Type", "text/plain")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		expectStatus(t, resp.StatusCode, buf.String(), http.StatusBadRequest, string(domain.CodeInvalidBody))
	})

	t.Run("body over limit", func(t *testing.T) {
		big := strings.Replace(validBody, `"note":"Nạp ví"`, `"note":"`+strings.Repeat("a", MaxCommandBytes)+`"`, 1)
		status, body, _ := post(t, server, big, nil)
		expectStatus(t, status, body, http.StatusBadRequest, string(domain.CodeInvalidBody))
	})

	t.Run("unknown route and method are JSON", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{{http.MethodGet, "/api/v1/ledger/commands"}, {http.MethodPut, PathCommands}, {http.MethodPost, "/api/v1/none"}, {http.MethodGet, "/"}} {
			req, _ := http.NewRequest(tc.method, server.URL+tc.path, nil)
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			buf.ReadFrom(resp.Body)
			resp.Body.Close()
			expectStatus(t, resp.StatusCode, buf.String(), http.StatusNotFound, string(domain.CodeNotFound))
		}
	})
}

func TestUnsupportedCommandsAreDefinitiveRejections(t *testing.T) {
	server := newTestServer(t, "ledger-A", &tripwireStore{t: t})
	for _, body := range []string{
		`{"type":"account.save","draft":{"label":"x","type":"cash","openingBalance":0,"icon":"Banknote","tone":"green","note":""}}`,
		`{"type":"recurring.sync"}`,
		`{"type":"transaction.delete","id":"seed-tx-1"}`,
		`{"type":"unknown.command","anything":[1,2]}`,
	} {
		status, got, _ := post(t, server, body, nil)
		expectStatus(t, status, got, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed))
		if !strings.Contains(got, domain.MsgUnsupported) {
			t.Fatalf("message = %s", got)
		}
	}
	edit := strings.Replace(validBody, `"id":"tx-1",`, `"id":"tx-1","originalId":"seed-tx-1",`, 1)
	status, got, _ := post(t, server, edit, nil)
	expectStatus(t, status, got, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed))
	if !strings.Contains(got, domain.MsgUnsupportedEdit) {
		t.Fatalf("message = %s", got)
	}
	for _, kind := range []string{"expense", "income"} {
		other := strings.Replace(validBody, `"kind":"transfer"`, `"kind":"`+kind+`"`, 1)
		status, got, _ = post(t, server, other, nil)
		expectStatus(t, status, got, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed))
		if !strings.Contains(got, domain.MsgUnsupportedKind) {
			t.Fatalf("message = %s", got)
		}
	}
}

func TestDraftHeadersAreValidatedBeforeTheBody(t *testing.T) {
	server := newTestServer(t, "ledger-A", &tripwireStore{t: t})
	for _, headers := range []map[string]string{
		{HeaderExpectedRevision: "1.0"}, {HeaderExpectedRevision: "-1"}, {HeaderExpectedRevision: "abc"},
		{HeaderExpectedRevision: "9999999999999999"},
		{HeaderIdempotencyKey: "has space"}, {HeaderIdempotencyKey: "kéy"}, {HeaderIdempotencyKey: strings.Repeat("k", 129)},
	} {
		status, body, _ := post(t, server, validBody, headers)
		expectStatus(t, status, body, http.StatusBadRequest, string(domain.CodeInvalidBody))
	}
}

func TestUnknownIdentityAndStoreFailureNeverDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &failingStore{}
	router, err := NewRouter(Dependencies{Service: usecase.NewService(store, fixedClock()), Identity: fixedIdentity{}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	defer server.Close()

	status, body, _ := post(t, server, validBody, nil)
	expectStatus(t, status, body, http.StatusNotFound, string(domain.CodeNotFound))
	resp, err := server.Client().Get(server.URL + PathSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("snapshot without identity = %d", resp.StatusCode)
	}
	if store.calls != 0 {
		t.Fatalf("anonymous request reached the store %d times", store.calls)
	}
}

func TestStoreFailureIsAnOpaqueUncertainWrite(t *testing.T) {
	server := newTestServer(t, "ledger-A", &failingStore{})
	status, body, _ := post(t, server, validBody, nil)
	// 500 is outside the client's definitive write whitelist: it blocks and reconciles.
	expectStatus(t, status, body, http.StatusInternalServerError, string(domain.CodeInternal))
	if strings.Contains(body, "database unavailable") {
		t.Fatalf("store error leaked to the client: %s", body)
	}
	resp, err := server.Client().Get(server.URL + PathSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(buf.String(), "database unavailable") {
		t.Fatalf("snapshot store failure = %d %s", resp.StatusCode, buf.String())
	}
}
