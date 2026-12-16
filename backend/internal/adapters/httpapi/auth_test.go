package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/auth"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

// Synthetic auth fixtures. The real auth.Service runs over an in-memory store,
// so the cookie lifecycle is exercised through the real token and hashing code.

const (
	testOrigin     = "https://app.moneko.test"
	testPassword   = "correct horse battery"
	testCookieName = SessionCookieName + "="
)

var authFixedTime = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func authClock(context.Context) time.Time { return authFixedTime }

// memAuthStore is an in-memory auth.Store mirroring the persistence contract.
type memAuthStore struct {
	mu       sync.Mutex
	accounts map[string]string // normalized username -> PHC hash
	sessions map[[32]byte]memSession
	ledgerOf func(accountID string) string
	// outages are returned once each, in order, by any store call.
	outages []error
	// failLookup makes every Credential call fail.
	failLookup error
	// failRevoke makes every RevokeSession call fail.
	failRevoke error
	calls      map[string]int
}

type memSession struct {
	accountID string
	expires   time.Time
	revoked   bool
}

func newMemAuthStore() *memAuthStore {
	return &memAuthStore{accounts: map[string]string{}, sessions: map[[32]byte]memSession{}, calls: map[string]int{}}
}

func (m *memAuthStore) fail(call string) error {
	m.calls[call]++
	if len(m.outages) > 0 {
		err := m.outages[0]
		m.outages = m.outages[1:]
		return err
	}
	switch call {
	case "Credential":
		return m.failLookup
	case "RevokeSession":
		return m.failRevoke
	}
	return nil
}

func (m *memAuthStore) Provision(_ context.Context, username, passwordHash, _ string, _ []domain.Category) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("Provision"); err != nil {
		return "", "", err
	}
	if _, taken := m.accounts[username]; taken {
		return "", "", auth.ErrUsernameTaken
	}
	m.accounts[username] = passwordHash
	return "acct-" + username, "ledger-" + username, nil
}

func (m *memAuthStore) Credential(_ context.Context, username string) (string, string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("Credential"); err != nil {
		return "", "", "", err
	}
	hash, ok := m.accounts[username]
	if !ok {
		return "", "", "", auth.ErrUnknownUser
	}
	return "acct-" + username, hash, "ledger-" + username, nil
}

func (m *memAuthStore) CreateSession(_ context.Context, accountID string, digest []byte, _, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("CreateSession"); err != nil {
		return err
	}
	m.sessions[*(*[32]byte)(digest)] = memSession{accountID: accountID, expires: expires}
	return nil
}

func (m *memAuthStore) Session(_ context.Context, digest []byte, now time.Time) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("Session"); err != nil {
		return "", "", err
	}
	session, ok := m.sessions[*(*[32]byte)(digest)]
	if !ok || session.revoked || !session.expires.After(now) {
		return "", "", auth.ErrSessionInvalid
	}
	ledger := "ledger-" + strings.TrimPrefix(session.accountID, "acct-")
	if m.ledgerOf != nil {
		ledger = m.ledgerOf(session.accountID)
	}
	return session.accountID, ledger, nil
}

func (m *memAuthStore) RevokeSession(_ context.Context, digest []byte, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("RevokeSession"); err != nil {
		return false, err
	}
	key := *(*[32]byte)(digest)
	session, ok := m.sessions[key]
	if !ok || session.revoked {
		return false, nil
	}
	session.revoked = true
	m.sessions[key] = session
	return true, nil
}

func (m *memAuthStore) liveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.sessions {
		if !s.revoked {
			n++
		}
	}
	return n
}

// ledgerSpy records the ledger of every use-case call and forwards to a base
// store; a nil base trips the test.
type ledgerSpy struct {
	base usecase.Store
	mu   sync.Mutex
	ids  []string
	t    *testing.T
}

func (s *ledgerSpy) InLedgerTx(ctx context.Context, ledgerID string, write bool, fn func(usecase.LedgerTx) error) error {
	s.mu.Lock()
	s.ids = append(s.ids, ledgerID)
	s.mu.Unlock()
	if s.base == nil {
		s.t.Helper()
		s.t.Fatal("request reached the ledger store")
	}
	return s.base.InLedgerTx(ctx, ledgerID, write, fn)
}

func (s *ledgerSpy) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...)
}

// generousLimits keep the gate out of every test but the throttle test.
func generousLimits() RateLimits {
	return RateLimits{GlobalBurst: 10000, GlobalPerSecond: 10000, PeerBurst: 10000, PeerPerSecond: 10000}
}

type authFixture struct {
	server *httptest.Server
	auth   *memAuthStore
	ledger *ledgerSpy
	logs   *safeBuffer
	router *gin.Engine
	origin string
	// now is the process clock the handlers see; tests may replace it.
	now func() time.Time
}

type fixtureOptions struct {
	limits        RateLimits
	ledger        usecase.Store
	withTelemetry bool
}

func newAuthFixture(t *testing.T, opts fixtureOptions) *authFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if opts.limits == (RateLimits{}) {
		opts.limits = generousLimits()
	}
	f := &authFixture{auth: newMemAuthStore(), logs: &safeBuffer{}, origin: testOrigin, now: func() time.Time { return authFixedTime }}
	f.ledger = &ledgerSpy{base: opts.ledger, t: t}
	service, err := auth.New(f.auth, authClock, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	clock := func(context.Context) time.Time { return f.now() }
	deps := Dependencies{
		Service:      usecase.NewService(f.ledger, fixedClock()),
		Auth:         service,
		PublicOrigin: f.origin,
		AuthOptions:  AuthOptions{Clock: clock, Limits: opts.limits},
	}
	if opts.withTelemetry {
		tel, err := telemetry.Setup(telemetry.Config{LogOutput: f.logs})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
		deps.Telemetry = tel
	}
	router, err := NewRouter(deps)
	if err != nil {
		t.Fatal(err)
	}
	f.router = router
	f.server = httptest.NewServer(router)
	t.Cleanup(f.server.Close)
	return f
}

type authRequest struct {
	method, path, body string
	origin             string
	// origins sends several Origin header lines; nil means one origin value.
	origins []string
	cookie  *http.Cookie
	headers map[string]string
	noBody  bool
}

func (f *authFixture) do(t *testing.T, r authRequest) (int, string, http.Header) {
	t.Helper()
	var body *strings.Reader
	if r.noBody {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(r.body)
	}
	req, _ := http.NewRequest(r.method, f.server.URL+r.path, body)
	if r.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.origins != nil {
		req.Header["Origin"] = r.origins
	} else if r.origin != "" {
		req.Header.Set("Origin", r.origin)
	}
	if r.cookie != nil {
		req.AddCookie(r.cookie)
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	resp, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String(), resp.Header
}

// dispatch sends a request straight to the router with a chosen socket peer.
func (f *authFixture) dispatch(t *testing.T, r authRequest, remoteAddr string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(r.method, "http://api"+r.path, strings.NewReader(r.body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", r.origin)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String(), rec.Header()
}

// post is an auth POST or ledger write with the trusted origin by default.
func (f *authFixture) post(t *testing.T, path, body string, cookie *http.Cookie) (int, string, http.Header) {
	t.Helper()
	origin := f.origin
	if path == PathCommands {
		origin = testOrigin
	}
	return f.do(t, authRequest{method: http.MethodPost, path: path, body: body, origin: origin, cookie: cookie})
}

func (f *authFixture) register(t *testing.T, username string) {
	t.Helper()
	status, body, _ := f.post(t, PathRegister, fmt.Sprintf(`{"username":%q,"password":%q}`, username, testPassword), nil)
	if status != http.StatusCreated {
		t.Fatalf("register = %d %s", status, body)
	}
}

func (f *authFixture) login(t *testing.T, username string) *http.Cookie {
	t.Helper()
	status, body, headers := f.post(t, PathLogin, fmt.Sprintf(`{"username":%q,"password":%q}`, username, testPassword), nil)
	if status != http.StatusOK {
		t.Fatalf("login = %d %s", status, body)
	}
	cookies := (&http.Response{Header: headers}).Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login set %d cookies, want 1", len(cookies))
	}
	if strings.Contains(body, cookies[0].Value) {
		t.Fatalf("login body carries the session token: %s", body)
	}
	return cookies[0]
}

func expectAuthError(t *testing.T, status int, body string, want int, code, message string) {
	t.Helper()
	wantBody := fmt.Sprintf(`{"ok":false,"error":{"code":%q,"message":%q}}`, code, message)
	if status != want {
		t.Fatalf("status %d, want %d: %s", status, want, body)
	}
	if body != wantBody {
		t.Fatalf("body = %s, want %s", body, wantBody)
	}
}

func TestAuthModeConfiguration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service, err := auth.New(newMemAuthStore(), authClock, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ledger := usecase.NewService(&ledgerSpy{t: t}, fixedClock())
	for _, tc := range []struct {
		name    string
		deps    Dependencies
		wantErr bool
	}{
		{"auth and demo identity together", Dependencies{Service: ledger, Identity: fixedIdentity{ledgerID: "x"}, Auth: service, PublicOrigin: testOrigin}, true},
		{"neither", Dependencies{Service: ledger}, true},
		{"auth without origin", Dependencies{Service: ledger, Auth: service}, true},
		{"auth with http origin", Dependencies{Service: ledger, Auth: service, PublicOrigin: "http://app.moneko.test"}, true},
		{"auth with origin path", Dependencies{Service: ledger, Auth: service, PublicOrigin: "https://app.moneko.test/app"}, true},
		{"auth with userinfo", Dependencies{Service: ledger, Auth: service, PublicOrigin: "https://user@app.moneko.test"}, true},
		{"auth with empty host", Dependencies{Service: ledger, Auth: service, PublicOrigin: "https://"}, true},
		{"auth valid", Dependencies{Service: ledger, Auth: service, PublicOrigin: "https://App.Moneko.Test:443/"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRouter(tc.deps)
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewRouter error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestAuthRoutesDoNotExistInDemoMode(t *testing.T) {
	server := newTestServer(t, "ledger-A", &tripwireStore{t: t})
	for _, path := range []string{PathRegister, PathLogin, PathLogout} {
		req, _ := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(`{"username":"alice","password":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testOrigin)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		resp.Body.Close()
		expectStatus(t, resp.StatusCode, buf.String(), http.StatusNotFound, string(domain.CodeNotFound))
	}
	// Demo mode keeps its legacy semantics: no Origin is required, a write
	// from the known identity proceeds, and an unknown identity is a 404.
	known := newTestServer(t, "ledger-A", &memStore{})
	status, _, _ := post(t, known, validBody, nil)
	if status != http.StatusOK {
		t.Fatalf("demo write = %d", status)
	}
	unknown := newTestServer(t, "", &tripwireStore{t: t})
	status, body, _ := post(t, unknown, validBody, nil)
	expectStatus(t, status, body, http.StatusNotFound, string(domain.CodeNotFound))
}

func TestRegisterLoginLogoutCookieLifecycle(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{ledger: &memStore{}})
	body := fmt.Sprintf(`{"username":"Alice_01","password":%q}`, testPassword)

	status, got, headers := f.post(t, PathRegister, body, nil)
	if status != http.StatusCreated || got != `{"ok":true,"username":"alice_01"}` {
		t.Fatalf("register = %d %s", status, got)
	}
	if len(headers.Values("Set-Cookie")) != 0 {
		t.Fatalf("register set a session cookie: %v", headers.Values("Set-Cookie"))
	}
	if n := f.auth.liveSessions(); n != 0 {
		t.Fatalf("register created %d sessions", n)
	}

	status, got, _ = f.post(t, PathRegister, body, nil)
	expectAuthError(t, status, got, http.StatusConflict, string(domain.CodeConflict), MsgUsernameTaken)

	status, got, headers = f.post(t, PathLogin, fmt.Sprintf(`{"username":"alice_01","password":%q}`, "wrong password"), nil)
	expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgInvalidLogin)
	if len(headers.Values("Set-Cookie")) != 0 || f.auth.liveSessions() != 0 {
		t.Fatalf("failed login issued a cookie or a session: %v", headers.Values("Set-Cookie"))
	}

	cookie := f.login(t, "alice_01")
	for _, want := range []string{
		testCookieName, " Path=" + SessionCookiePath, " Max-Age=86400",
		" Expires=Thu, 17 Dec 2026 09:00:00 GMT", " Secure", " HttpOnly", " SameSite=Strict",
	} {
		if !strings.Contains(cookie.String(), want) {
			t.Errorf("cookie %q lacks %q", cookie.String(), want)
		}
	}
	if cookie.Domain != "" {
		t.Errorf("cookie has a Domain attribute: %q", cookie.Domain)
	}
	if f.auth.liveSessions() != 1 {
		t.Fatalf("live sessions = %d, want 1", f.auth.liveSessions())
	}

	// A valid session reaches the owner's ledger for reads and writes.
	status, _, _ = f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	if status != http.StatusOK {
		t.Fatalf("snapshot with session = %d", status)
	}
	status, _, _ = f.post(t, PathCommands, validBody, cookie)
	if status != http.StatusOK {
		t.Fatalf("write with session = %d", status)
	}
	if ids := f.ledger.calls(); len(ids) != 2 || ids[0] != "ledger-alice_01" || ids[1] != "ledger-alice_01" {
		t.Fatalf("ledger calls = %v", ids)
	}

	// Logout revokes the session and clears the cookie.
	status, got, headers = f.post(t, PathLogout, "", cookie)
	if status != http.StatusOK || got != `{"ok":true}` {
		t.Fatalf("logout = %d %s", status, got)
	}
	set := strings.Join(headers.Values("Set-Cookie"), " | ")
	for _, want := range []string{"moneko_session=;", " Max-Age=0", " Expires=Thu, 01 Jan 1970 00:00:00 GMT", " Secure", " HttpOnly", " SameSite=Strict"} {
		if !strings.Contains(set, want) {
			t.Errorf("clear cookie %q lacks %q", set, want)
		}
	}
	if f.auth.liveSessions() != 0 {
		t.Fatalf("logout left %d live sessions", f.auth.liveSessions())
	}
	before := len(f.ledger.calls())
	status, got, _ = f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
	status, got, _ = f.post(t, PathCommands, validBody, cookie)
	expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
	if n := len(f.ledger.calls()) - before; n != 0 {
		t.Fatalf("revoked session reached the ledger %d times", n)
	}

	// Logout without a cookie stays idempotent and still clears.
	status, got, _ = f.post(t, PathLogout, "", nil)
	if status != http.StatusOK {
		t.Fatalf("logout without cookie = %d %s", status, got)
	}
}

func TestAuthModeRejectsUnauthenticatedLedgerAccess(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{})
	f.register(t, "alice")
	garbage := &http.Cookie{Name: SessionCookieName, Value: "not-a-session-token"}
	// A token of the right shape but unknown to the store.
	unknown := &http.Cookie{Name: SessionCookieName, Value: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("u", 32)))}
	for _, cookie := range []*http.Cookie{nil, garbage, unknown} {
		status, got, _ := f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
		expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
		status, got, _ = f.post(t, PathCommands, validBody, cookie)
		expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
	}
	// Headers that could be mistaken for credentials are never consulted.
	for _, headers := range []map[string]string{{"Authorization": "Bearer x"}, {"X-Ledger-Id": "ledger-alice"}, {"X-Forwarded-For": "203.0.113.9"}} {
		status, got, _ := f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, headers: headers})
		expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
	}
	if n := len(f.ledger.calls()); n != 0 {
		t.Fatalf("unauthenticated requests reached the ledger %d times", n)
	}
}

func TestSameOriginIsEnforcedOnAuthPostsAndLedgerWrites(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{ledger: &memStore{}})
	f.register(t, "alice")
	cookie := f.login(t, "alice")
	credentials := fmt.Sprintf(`{"username":"bob","password":%q}`, testPassword)

	rejected := []struct {
		name string
		r    authRequest
	}{
		{"absent", authRequest{}},
		{"other host", authRequest{origin: "https://evil.test"}},
		{"subdomain", authRequest{origin: "https://app.moneko.test.evil.test"}},
		{"http scheme", authRequest{origin: "http://app.moneko.test"}},
		{"other port", authRequest{origin: "https://app.moneko.test:8443"}},
		{"with path", authRequest{origin: "https://app.moneko.test/api"}},
		{"opaque null", authRequest{origin: "null"}},
		{"empty", authRequest{origin: ""}},
		{"two header lines", authRequest{origins: []string{testOrigin, testOrigin}}},
		{"two header lines with foreign", authRequest{origins: []string{testOrigin, "https://evil.test"}}},
		{"comma joined", authRequest{origin: testOrigin + ", https://evil.test"}},
	}
	posts := []struct{ name, path, body string }{
		{"register", PathRegister, credentials}, {"login", PathLogin, credentials}, {"logout", PathLogout, ""}, {"ledger write", PathCommands, validBody},
	}
	for _, p := range posts {
		for _, tc := range rejected {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				r := tc.r
				r.method, r.path, r.body, r.cookie = http.MethodPost, p.path, p.body, cookie
				status, got, headers := f.do(t, r)
				expectAuthError(t, status, got, http.StatusForbidden, CodeForbiddenOrigin, MsgForbidden)
				if len(headers.Values("Set-Cookie")) != 0 {
					t.Fatalf("rejected request set a cookie: %v", headers.Values("Set-Cookie"))
				}
				if headers.Get("Access-Control-Allow-Origin") != "" {
					t.Fatalf("CORS header on a rejected request")
				}
			})
		}
	}
	if ids := f.ledger.calls(); len(ids) != 0 {
		t.Fatalf("cross-origin requests reached the ledger: %v", ids)
	}
	if _, taken := f.auth.accounts["bob"]; taken {
		t.Fatalf("cross-origin register created an account")
	}
	if f.auth.liveSessions() != 1 {
		t.Fatalf("cross-origin requests changed the session count: %d", f.auth.liveSessions())
	}

	// Reads are not writes: a same-site cookie read needs no Origin header.
	status, _, _ := f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	if status != http.StatusOK {
		t.Fatalf("snapshot without Origin = %d", status)
	}
	if ids := f.ledger.calls(); len(ids) != 1 || ids[0] != "ledger-alice" {
		t.Fatalf("ledger calls = %v, want exactly the owner's read", ids)
	}
	// The exact origin passes; a canonical variant of it is the same origin.
	status, _, _ = f.do(t, authRequest{method: http.MethodPost, path: PathLogout, origin: "https://APP.moneko.test", cookie: cookie})
	if status != http.StatusOK {
		t.Fatalf("canonical origin variant = %d", status)
	}

	// No CORS anywhere: a preflight is unmatched and answers no CORS header.
	status, _, headers := f.do(t, authRequest{method: http.MethodOptions, path: PathCommands, origin: testOrigin, noBody: true,
		headers: map[string]string{"Access-Control-Request-Method": "POST"}})
	if status != http.StatusNotFound || headers.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("preflight = %d %v", status, headers)
	}
	status, _, headers = f.post(t, PathRegister, strings.Replace(credentials, "bob", "carol", 1), nil)
	if status != http.StatusCreated || headers.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("register = %d %v", status, headers)
	}
}

func TestAuthInputIsBoundedAndStrict(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{})
	good := fmt.Sprintf(`{"username":"alice","password":%q}`, testPassword)
	invalid := []struct {
		name string
		body string
	}{
		{"empty", ``},
		{"not JSON", `alice`},
		{"array", `[{"username":"alice","password":"x"}]`},
		{"null", `null`},
		{"string", `"{}"`},
		{"trailing value", good + `{}`},
		{"unknown member", `{"username":"alice","password":"` + testPassword + `","role":"admin"}`},
		{"duplicate username", `{"username":"alice","username":"bob","password":"` + testPassword + `"}`},
		{"case-insensitive name", `{"Username":"alice","password":"` + testPassword + `"}`},
		{"missing password", `{"username":"alice"}`},
		{"null password", `{"username":"alice","password":null}`},
		{"null username", `{"username":null,"password":"` + testPassword + `"}`},
		{"password as number", `{"username":"alice","password":123456789012345}`},
		{"invalid UTF-8", "{\"username\":\"alice\",\"password\":\"\xff\"}"},
		{"over byte limit", `{"username":"alice","password":"` + strings.Repeat("a", MaxAuthBodyBytes) + `"}`},
	}
	for _, route := range []struct {
		name, path    string
		status        int
		code, message string
	}{
		{"register", PathRegister, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed), ""},
		{"login", PathLogin, http.StatusUnauthorized, CodeUnauthorized, MsgInvalidLogin},
	} {
		for _, tc := range invalid {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				status, got, headers := f.post(t, route.path, tc.body, nil)
				expectAuthError(t, status, got, http.StatusBadRequest, string(domain.CodeInvalidBody), domain.MsgInvalidBody)
				if len(headers.Values("Set-Cookie")) != 0 {
					t.Fatalf("invalid request set a cookie")
				}
			})
		}
	}

	status, _, _ := f.do(t, authRequest{method: http.MethodPost, path: PathRegister, body: good, origin: testOrigin,
		headers: map[string]string{"Content-Type": "text/plain"}})
	if status != http.StatusBadRequest {
		t.Fatalf("wrong content type = %d", status)
	}

	// Well-formed but invalid values.
	for _, tc := range []struct {
		name, username, password, message string
	}{
		{"short username", "ab", testPassword, MsgUsernameRules},
		{"non-ASCII username", "người_dùng", testPassword, MsgUsernameRules},
		{"username with space", "alice smith", testPassword, MsgUsernameRules},
		{"short password", "alice", "short", MsgPasswordRules},
		{"password over bytes", "alice", strings.Repeat("a", auth.PasswordMaxBytes+1), MsgPasswordRules},
	} {
		body := fmt.Sprintf(`{"username":%q,"password":%q}`, tc.username, tc.password)
		status, got, _ := f.post(t, PathRegister, body, nil)
		expectAuthError(t, status, got, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed), tc.message)
		// Login never says which field was wrong.
		status, got, _ = f.post(t, PathLogin, body, nil)
		expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgInvalidLogin)
	}
	if len(f.auth.accounts) != 0 || f.auth.liveSessions() != 0 {
		t.Fatalf("invalid requests changed state: %d accounts", len(f.auth.accounts))
	}
}

func TestAuthStorageOutageIsASafe500(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{ledger: &memStore{}})
	f.register(t, "alice")
	cookie := f.login(t, "alice")
	outage := errors.New("pq: password authentication failed for user moneko with dsn host=10.0.0.5")
	credentials := fmt.Sprintf(`{"username":"alice","password":%q}`, testPassword)

	for _, tc := range []struct {
		name string
		post func() (int, string, http.Header)
	}{
		{"register", func() (int, string, http.Header) {
			return f.post(t, PathRegister, strings.Replace(credentials, `"alice"`, `"dave"`, 1), nil)
		}},
		{"login lookup", func() (int, string, http.Header) { return f.post(t, PathLogin, credentials, nil) }},
		{"logout", func() (int, string, http.Header) { return f.post(t, PathLogout, "", cookie) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.auth.outages = []error{outage}
			status, got, headers := tc.post()
			expectAuthError(t, status, got, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal)
			if strings.Contains(got, "10.0.0.5") || strings.Contains(got, testPassword) {
				t.Fatalf("error leaked: %s", got)
			}
			// A failed request never installs a new session cookie.
			for _, sc := range headers.Values("Set-Cookie") {
				if strings.Contains(sc, testPassword) || (strings.Contains(sc, testCookieName) && !strings.Contains(sc, "moneko_session=;")) {
					t.Fatalf("failed request set a session cookie: %v", sc)
				}
			}
		})
	}
	// Session lookup failing is a dependency failure, never "unauthenticated".
	f.auth.outages = []error{outage}
	status, got, _ := f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	expectAuthError(t, status, got, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal)
	f.auth.outages = []error{outage}
	status, got, _ = f.post(t, PathCommands, validBody, cookie)
	expectAuthError(t, status, got, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal)
	if n := len(f.ledger.calls()); n != 0 {
		t.Fatalf("a request with a failing auth store reached the ledger %d times", n)
	}
	// The outage is over: the same session still works (nothing was revoked or lost).
	status, _, _ = f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	if status != http.StatusOK {
		t.Fatalf("snapshot after outage = %d", status)
	}
	// A failed revoke is a safe 500 that keeps the cookie, so the client can
	// retry with the same credential; the session is still live meanwhile.
	f.auth.failRevoke = outage
	status, got, headers := f.post(t, PathLogout, "", cookie)
	expectAuthError(t, status, got, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal)
	if sc := headers.Values("Set-Cookie"); len(sc) != 0 {
		t.Fatalf("failed revoke changed the cookie: %q", sc)
	}
	if f.auth.liveSessions() != 1 {
		t.Fatalf("failed revoke changed the session count: %d", f.auth.liveSessions())
	}
	// The retry, once storage recovers, revokes and clears.
	f.auth.failRevoke = nil
	status, got, headers = f.post(t, PathLogout, "", cookie)
	if status != http.StatusOK {
		t.Fatalf("logout retry = %d %s", status, got)
	}
	if sc := strings.Join(headers.Values("Set-Cookie"), ""); !strings.Contains(sc, "moneko_session=;") || !strings.Contains(sc, "Expires=Thu, 01 Jan 1970") {
		t.Fatalf("logout retry did not clear the cookie: %q", sc)
	}
	status, got, _ = f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie})
	expectAuthError(t, status, got, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized)
}

func TestAuthRequestsAreThrottled(t *testing.T) {
	credentials := fmt.Sprintf(`{"username":"alice","password":%q}`, testPassword)

	t.Run("global bucket", func(t *testing.T) {
		f := newAuthFixture(t, fixtureOptions{limits: RateLimits{GlobalBurst: 3, GlobalPerSecond: 0.1, PeerBurst: 100, PeerPerSecond: 100}})
		for i := 0; i < 3; i++ {
			status, got, _ := f.post(t, PathRegister, credentials, nil)
			if status != http.StatusCreated && status != http.StatusConflict {
				t.Fatalf("attempt %d = %d %s", i, status, got)
			}
		}
		status, got, headers := f.post(t, PathLogin, credentials, nil)
		expectAuthError(t, status, got, http.StatusTooManyRequests, CodeRateLimited, MsgRateLimited)
		if headers.Get("Retry-After") == "" {
			t.Fatalf("429 without Retry-After")
		}
		// The refused attempt never hashed or reached the store.
		before := f.auth.calls["Credential"]
		status, _, _ = f.post(t, PathLogin, credentials, nil)
		if status != http.StatusTooManyRequests || f.auth.calls["Credential"] != before {
			t.Fatalf("refused attempt reached the store: %d %d", status, f.auth.calls["Credential"])
		}
		f.now = func() time.Time { return authFixedTime.Add(11 * time.Second) }
		status, _, _ = f.post(t, PathLogin, credentials, nil)
		if status != http.StatusOK {
			t.Fatalf("after refill = %d", status)
		}
	})

	t.Run("peer bucket uses the socket address, not forwarded headers", func(t *testing.T) {
		f := newAuthFixture(t, fixtureOptions{limits: RateLimits{GlobalBurst: 1000, GlobalPerSecond: 1000, PeerBurst: 2, PeerPerSecond: 0.01}})
		f.register(t, "alice")
		if status, got, _ := f.post(t, PathLogin, credentials, nil); status != http.StatusOK {
			t.Fatalf("second peer attempt = %d %s", status, got)
		}
		status, got, _ := f.post(t, PathLogin, credentials, nil)
		expectAuthError(t, status, got, http.StatusTooManyRequests, CodeRateLimited, MsgRateLimited)
		// A spoofed forwarding header does not buy a fresh bucket.
		status, got, _ = f.do(t, authRequest{method: http.MethodPost, path: PathLogin, body: credentials, origin: testOrigin, headers: map[string]string{"X-Forwarded-For": "198.51.100.7", "X-Real-IP": "198.51.100.8"}})
		expectAuthError(t, status, got, http.StatusTooManyRequests, CodeRateLimited, MsgRateLimited)
		// Another socket peer has its own bucket.
		status, _, _ = f.dispatch(t, authRequest{method: http.MethodPost, path: PathLogin, body: credentials, origin: testOrigin}, "198.51.100.9:40000")
		if status != http.StatusOK {
			t.Fatalf("other peer = %d", status)
		}
	})

	t.Run("logout and ledger routes are not gated", func(t *testing.T) {
		// Two gated calls fit the buckets exactly; everything after is not gated.
		f := newAuthFixture(t, fixtureOptions{limits: RateLimits{GlobalBurst: 2, GlobalPerSecond: 0.001, PeerBurst: 2, PeerPerSecond: 0.001}, ledger: &memStore{}})
		f.register(t, "alice")
		cookie := f.login(t, "alice")
		for i := 0; i < 3; i++ {
			if status, _, _ := f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot, cookie: cookie}); status != http.StatusOK {
				t.Fatalf("snapshot %d = %d", i, status)
			}
			if status, _, _ := f.post(t, PathCommands, validBody, cookie); status != http.StatusOK {
				t.Fatalf("write %d = %d", i, status)
			}
		}
		// A third gated call is refused: the buckets are really exhausted.
		status, got, _ := f.post(t, PathLogin, `{"username":"alice","password":"x"}`, nil)
		expectAuthError(t, status, got, http.StatusTooManyRequests, CodeRateLimited, MsgRateLimited)
		if status, got, _ := f.post(t, PathLogout, "", cookie); status != http.StatusOK {
			t.Fatalf("logout = %d %s", status, got)
		}
	})
}

func TestAuthTelemetryHasNoSecretsAndOnlyRouteTemplates(t *testing.T) {
	f := newAuthFixture(t, fixtureOptions{ledger: &memStore{}, withTelemetry: true})
	f.register(t, "alice")
	cookie := f.login(t, "alice")
	f.post(t, PathLogin, fmt.Sprintf(`{"username":"alice","password":%q}`, "wrong password"), nil)
	f.do(t, authRequest{method: http.MethodGet, path: PathSnapshot})
	f.post(t, PathCommands, validBody, cookie)
	f.post(t, PathCommands, validBody, nil)
	f.do(t, authRequest{method: http.MethodPost, path: PathLogin, body: "{}"})
	f.post(t, PathLogout, "", cookie)

	lines := f.logs.lines()
	if len(lines) != 8 {
		t.Fatalf("got %d log lines, want 8:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	wantRoutes := map[string]string{PathRegister: "ok", PathLogin: "rejected", PathSnapshot: "rejected", PathCommands: "rejected", PathLogout: "ok"}
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		route, _ := entry["route"].(string)
		if wantRoutes[route] == "" {
			t.Fatalf("unexpected route %q: %s", route, wantRoutes)
		}
		if strings.Contains(line, "password") || strings.Contains(line, "wrong password") || strings.Contains(line, cookie.Value) ||
			strings.Contains(line, "alice") || strings.Contains(line, testPassword) || strings.Contains(line, "ledger-") || strings.Contains(line, "wrong") {
			t.Fatalf("log line carries a secret or input: %s", line)
		}
		if _, ok := entry["request_id"]; !ok {
			t.Fatalf("missing request_id: %s", line)
		}
	}
}

func TestPeerKeyUsesOnlyTheSocketAddress(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9:44312":     "203.0.113.9",
		"[2001:db8::1]:52321":   "2001:db8::1",
		"unix":                  "unix",
		"":                      "unknown-peer",
		strings.Repeat("a", 70): "unknown-peer",
	} {
		if got := peerKey(in); got != want {
			t.Errorf("peerKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAuthGatePeerMapIsBounded(t *testing.T) {
	now := authFixedTime
	gate := newAuthGate(RateLimits{GlobalBurst: 100000, GlobalPerSecond: 100000, PeerBurst: 1, PeerPerSecond: 0.001, MaxPeers: 3, IdleFor: time.Minute},
		func() time.Time { return now })
	for _, peer := range []string{"a", "b", "c"} {
		if !gate.allow(peer) {
			t.Fatalf("peer %q refused", peer)
		}
	}
	if gate.allow("d") || len(gate.peers) != 3 {
		t.Fatalf("map grew past MaxPeers: len %d", len(gate.peers))
	}
	// A tracked peer keeps its entry; an active set is never evicted, even for
	// a peer that is merely over its burst.
	if gate.allow("a") || len(gate.peers) != 3 {
		t.Fatalf("active entry was evicted: len %d", len(gate.peers))
	}
	now = now.Add(2 * time.Minute)
	if !gate.allow("d") || len(gate.peers) != 3 {
		t.Fatalf("idle eviction failed: len %d", len(gate.peers))
	}
	// A burst of many distinct peers never grows the map past MaxPeers.
	for i := 0; i < 10000; i++ {
		gate.allow(fmt.Sprintf("peer-%d", i))
	}
	if len(gate.peers) != 3 {
		t.Fatalf("map grew to %d", len(gate.peers))
	}
}

func TestRateLimitsDefaultsFillZeroFields(t *testing.T) {
	got := RateLimits{PeerBurst: 7}.withDefaults()
	want := DefaultRateLimits()
	want.PeerBurst = 7
	if got != want {
		t.Fatalf("withDefaults = %+v, want %+v", got, want)
	}
}
