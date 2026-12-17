package httpapi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/auth"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

// Auth mode. When Dependencies.Auth is set the router has no demo identity:
// every ledger route resolves the caller from the server-side session cookie
// and nothing else. There is no header, parameter or configuration that can
// select a ledger.
//
// Wire contract of the auth routes (provisional, not yet used by the web client):
//
//	POST /api/v1/auth/register  {username, password} → 201 {ok, username}, no session
//	POST /api/v1/auth/login     {username, password} → 200 {ok, expiresAt}; the
//	                             session is only in a Secure HttpOnly SameSite=Strict
//	                             cookie; the body never carries a token
//	POST /api/v1/auth/logout    → 200 {ok}; revokes the session and clears the cookie
//
// Every auth POST and every ledger write must carry exactly one Origin header
// equal to the configured public HTTPS origin. The router installs no CORS
// middleware and answers no preflight.

// SessionCookieName is the only credential the browser holds.
const SessionCookieName = "moneko_session"

// SessionCookiePath scopes the cookie to the versioned API.
const SessionCookiePath = "/api/v1"

// Paths of the auth routes.
const (
	PathRegister = "/api/v1/auth/register"
	PathLogin    = "/api/v1/auth/login"
	PathLogout   = "/api/v1/auth/logout"
)

// MaxAuthBodyBytes bounds register and login bodies. A password is at most
// 1024 bytes and a username 32; JSON escaping cannot legitimately exceed this.
const MaxAuthBodyBytes = 8 * 1024

// Auth error codes. They extend the v1 envelope's code set; the web client's
// whitelist is unchanged until the UI adopts these routes.
const (
	CodeUnauthorized    = "UNAUTHORIZED"
	CodeForbiddenOrigin = "FORBIDDEN"
	CodeRateLimited     = "RATE_LIMITED"
	CodeBusy            = "BUSY"
)

// Static Vietnamese messages. None is derived from input or from an error.
const (
	MsgUnauthorized  = "Phiên đăng nhập không hợp lệ hoặc đã hết hạn. Hãy đăng nhập lại."
	MsgForbidden     = "Yêu cầu không đến từ nguồn hợp lệ."
	MsgRateLimited   = "Quá nhiều yêu cầu. Hãy thử lại sau."
	MsgBusy          = "Hệ thống đang bận. Hãy thử lại sau."
	MsgInvalidLogin  = "Tên đăng nhập hoặc mật khẩu không đúng."
	MsgUsernameTaken = "Tên đăng nhập đã được sử dụng."
	MsgUsernameRules = "Tên đăng nhập phải dài 3–32 ký tự, chỉ gồm chữ cái tiếng Anh, số và dấu gạch dưới."
	MsgPasswordRules = "Mật khẩu phải có ít nhất 15 ký tự và không quá 1024 byte."
)

// errAuthDependency is attached to the request context on an auth store
// failure. The store's own error is not attached: nothing on the request path
// may reach telemetry.
var errAuthDependency = errors.New("auth dependency failed")

// AuthService is the narrow surface of auth.Service the router consumes.
type AuthService interface {
	Register(ctx context.Context, username, password, businessDay string, catalog []domain.Category) (auth.Account, error)
	Login(ctx context.Context, username, password string) (auth.Session, error)
	Authenticate(ctx context.Context, token string) (auth.Account, error)
	Logout(ctx context.Context, token string) error
}

// AuthOptions tune auth mode. The zero value is valid and selects the defaults.
type AuthOptions struct {
	// Clock supplies the instant used for the opening business day of a new
	// account and for the cookie lifetime. Nil means time.Now. The parent
	// passes the same clock to auth.New so both agree.
	Clock func(context.Context) time.Time
	// Catalog is the category set provisioned with each new ledger. Nil means
	// none; it is never defaulted here.
	Catalog []domain.Category
	// Limits bound register and login. Zero fields select DefaultRateLimits.
	Limits RateLimits
}

// clock returns the instant source; nil options mean time.Now.
func (o AuthOptions) clock() func(context.Context) time.Time {
	if o.Clock != nil {
		return o.Clock
	}
	return func(context.Context) time.Time { return time.Now() }
}

// originPolicy is the one trusted public origin, parsed and canonicalized
// once at startup.
type originPolicy struct{ canonical string }

// newOriginPolicy validates the configured public origin: an absolute HTTPS
// origin with a host and nothing else (no userinfo, path, query or fragment).
// ValidatePublicOrigin reports whether the configured public origin is one
// this adapter accepts: an absolute HTTPS origin with a host and nothing else
// (no userinfo, path, query or fragment). It is the same rule NewRouter
// applies, exported so startup wiring can reject the value before any
// database is opened.
func ValidatePublicOrigin(configured string) bool {
	_, err := newOriginPolicy(configured)
	return err == nil
}

func newOriginPolicy(configured string) (originPolicy, error) {
	canonical, ok := canonicalOrigin(strings.TrimSuffix(configured, "/"))
	if !ok {
		return originPolicy{}, errors.New("httpapi: public origin must be an HTTPS origin such as https://app.example.com")
	}
	return originPolicy{canonical: canonical}, nil
}

// canonicalOrigin normalizes one origin header value to "https://<lowercase host>".
func canonicalOrigin(raw string) (string, bool) {
	if raw == "" || len(raw) > 256 || strings.ContainsAny(raw, ", \t\r\n") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	return "https://" + strings.ToLower(u.Host), true
}

// accepts reports whether the request comes from exactly the trusted origin.
// Absent, multiple, comma-joined, "null" and any other origin are rejected.
func (o *originPolicy) accepts(r *http.Request) bool {
	values := r.Header.Values("Origin")
	if len(values) != 1 {
		return false
	}
	canonical, ok := canonicalOrigin(values[0])
	return ok && canonical == o.canonical
}

// sessionToken returns the session cookie, or false when it is absent or empty.
func sessionToken(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	return cookie.Value, true
}

// sessionCookie renders the session cookie with every protective attribute.
func sessionCookie(token string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    token,
		Path:     SessionCookiePath,
		MaxAge:   maxAge,
		Expires:  expires.UTC(),
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}

// peerKey is the socket peer of the connection, taken from RemoteAddr only.
// Forwarded, X-Forwarded-For and similar headers are never read: trusting
// them would let a client choose its own throttle bucket. An address without
// a port is used as given; IPv6 zone and port are dropped.
func peerKey(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if host == "" || len(host) > 64 {
		return "unknown-peer"
	}
	return host
}

// authFailure writes a static auth envelope and classifies it for telemetry.
func (h *handlers) authFailure(c *gin.Context, status int, code, message, outcome string) {
	if code == string(domain.CodeInternal) {
		c.Error(errAuthDependency)
	}
	h.outcome(c, outcome)
	writeError(c, status, domain.Code(code), message)
}

// outcome is record without a ledger command span: auth routes are not
// ledger commands and never open one.
func (h *handlers) outcome(c *gin.Context, outcome string) {
	if h.tel != nil {
		telemetry.SetOutcome(c, outcome)
	}
}

// session resolves the caller of a ledger route in auth mode. A false return
// means a 401 or 500 was written, with its telemetry outcome, and the ledger
// must not be touched.
func (h *handlers) session(c *gin.Context) (ledgerID, outcome string, ok bool) {
	token, ok := sessionToken(c.Request)
	if !ok {
		h.authFailure(c, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized, telemetry.OutcomeRejected)
		return "", telemetry.OutcomeRejected, false
	}
	account, err := h.auth.Authenticate(c.Request.Context(), token)
	switch {
	case errors.Is(err, auth.ErrSessionInvalid):
		h.authFailure(c, http.StatusUnauthorized, CodeUnauthorized, MsgUnauthorized, telemetry.OutcomeRejected)
		return "", telemetry.OutcomeRejected, false
	case err != nil:
		h.authFailure(c, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal, telemetry.OutcomeUnavailable)
		return "", telemetry.OutcomeUnavailable, false
	}
	return account.LedgerID, "", true
}

// readBounded reads the whole body within limit bytes.
func readBounded(c *gin.Context, limit int64) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
}

// credentialsShape requires both members as strings; null and missing differ
// from a legitimate value because every member is a pointer.
type credentialsShape struct {
	Username *string `json:"username"`
	Password *string `json:"password"`
}

// decodeCredentials reads exactly one strict JSON object within the byte
// limit. Unknown and duplicate members, null and other types are invalid.
func decodeCredentials(c *gin.Context) (username, password string, ok bool) {
	if !jsonRequest(c) {
		return "", "", false
	}
	var in credentialsShape
	if !decodeStrict(c, &in) {
		return "", "", false
	}
	if in.Username == nil || in.Password == nil {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return "", "", false
	}
	return *in.Username, *in.Password, true
}
