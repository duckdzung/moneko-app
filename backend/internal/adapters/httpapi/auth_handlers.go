package httpapi

import (
	"encoding/json/v2"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/auth"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

// Auth responses.
type (
	registerResponse struct {
		OK       bool   `json:"ok"`
		Username string `json:"username"`
	}
	loginResponse struct {
		OK        bool   `json:"ok"`
		ExpiresAt string `json:"expiresAt"`
	}
	logoutResponse struct {
		OK bool `json:"ok"`
	}
)

// jsonRequest requires the JSON media type.
func jsonRequest(c *gin.Context) bool {
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return false
	}
	return true
}

// decodeStrict reads exactly one bounded JSON value into out, rejecting
// unknown and duplicate members. A false return has written a 400.
func decodeStrict(c *gin.Context, out any) bool {
	body, err := readBounded(c, MaxAuthBodyBytes)
	if err != nil {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return false
	}
	if err := json.Unmarshal(body, out, strictOptions); err != nil {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return false
	}
	return true
}

func writeAuthJSON(c *gin.Context, status int, body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		writeError(c, http.StatusInternalServerError, domain.CodeInternal, domain.MsgInternal)
		return
	}
	writeJSON(c, status, encoded)
}

// admit runs the checks a register or login passes before its body is read:
// the process rate gate (each costs an Argon2id pass), then the exact
// same-origin check. logout only checks the origin.
func (h *handlers) admit(c *gin.Context) bool {
	if !h.throttle(c) {
		return false
	}
	return h.sameOriginAuth(c)
}

// throttle applies the rate gate of register and login.
func (h *handlers) throttle(c *gin.Context) bool {
	peer := peerKey(c.Request.RemoteAddr)
	if !h.gate.allow(peer) {
		c.Header("Retry-After", strconv.Itoa(int(h.gate.retryAfter(peer).Round(time.Second)/time.Second)))
		h.authFailure(c, http.StatusTooManyRequests, CodeRateLimited, MsgRateLimited, telemetry.OutcomeRejected)
		return false
	}
	return true
}

// sameOriginAuth enforces the trusted origin on every auth POST.
func (h *handlers) sameOriginAuth(c *gin.Context) bool {
	if h.origin.accepts(c.Request) {
		return true
	}
	h.authFailure(c, http.StatusForbidden, CodeForbiddenOrigin, MsgForbidden, telemetry.OutcomeRejected)
	return false
}

func (h *handlers) register(c *gin.Context) {
	if !h.admit(c) {
		return
	}
	username, password, ok := decodeCredentials(c)
	if !ok {
		h.outcome(c, telemetry.OutcomeInvalid)
		return
	}
	account, err := h.auth.Register(c.Request.Context(), username, password,
		domain.BusinessDay(h.authOptions.clock()(c.Request.Context())), h.authOptions.Catalog)
	switch {
	case err == nil:
		h.outcome(c, telemetry.OutcomeOK)
		writeAuthJSON(c, http.StatusCreated, registerResponse{OK: true, Username: account.Username})
	case errors.Is(err, auth.ErrInvalidUsername):
		h.authFailure(c, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed), MsgUsernameRules, telemetry.OutcomeRejected)
	case errors.Is(err, auth.ErrInvalidPassword):
		h.authFailure(c, http.StatusUnprocessableEntity, string(domain.CodeValidationFailed), MsgPasswordRules, telemetry.OutcomeRejected)
	case errors.Is(err, auth.ErrUsernameTaken):
		h.authFailure(c, http.StatusConflict, string(domain.CodeConflict), MsgUsernameTaken, telemetry.OutcomeRejected)
	case errors.Is(err, auth.ErrHashBusy):
		h.authFailure(c, http.StatusServiceUnavailable, CodeBusy, MsgBusy, telemetry.OutcomeUnavailable)
	default:
		h.authFailure(c, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal, telemetry.OutcomeUnavailable)
	}
}

func (h *handlers) login(c *gin.Context) {
	if !h.admit(c) {
		return
	}
	username, password, ok := decodeCredentials(c)
	if !ok {
		h.outcome(c, telemetry.OutcomeInvalid)
		return
	}
	session, err := h.auth.Login(c.Request.Context(), username, password)
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		// One message for unknown username, malformed username and wrong password.
		h.authFailure(c, http.StatusUnauthorized, CodeUnauthorized, MsgInvalidLogin, telemetry.OutcomeRejected)
	case errors.Is(err, auth.ErrHashBusy):
		h.authFailure(c, http.StatusServiceUnavailable, CodeBusy, MsgBusy, telemetry.OutcomeUnavailable)
	case err != nil:
		h.authFailure(c, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal, telemetry.OutcomeUnavailable)
	default:
		h.outcome(c, telemetry.OutcomeOK)
		lifetime := session.ExpiresAt.Sub(h.authOptions.clock()(c.Request.Context()))
		// Whole seconds, rounded up: the cookie may outlive the session by under
		// a second. The server-side expiry is authoritative and is enforced on
		// every request; Expires carries the exact instant as well.
		maxAge := int((lifetime + time.Second - 1) / time.Second)
		http.SetCookie(c.Writer, sessionCookie(session.Token, session.ExpiresAt, maxAge))
		writeAuthJSON(c, http.StatusOK, loginResponse{OK: true, ExpiresAt: session.ExpiresAt.UTC().Format(time.RFC3339)})
	}
}

// logout is idempotent and says nothing about whether a session existed. The
// cookie is cleared only when the revoke succeeded (or there was nothing to
// revoke); a failed revoke keeps it so the client can retry.
func (h *handlers) logout(c *gin.Context) {
	if !h.sameOriginAuth(c) {
		return
	}
	if token, ok := sessionToken(c.Request); ok {
		if err := h.auth.Logout(c.Request.Context(), token); err != nil {
			// The session may still be live: keep the cookie so the client can
			// retry the revoke with this credential.
			h.authFailure(c, http.StatusInternalServerError, string(domain.CodeInternal), domain.MsgInternal, telemetry.OutcomeUnavailable)
			return
		}
	}
	http.SetCookie(c.Writer, sessionCookie("", time.Unix(0, 0), -1))
	h.outcome(c, telemetry.OutcomeOK)
	writeAuthJSON(c, http.StatusOK, logoutResponse{OK: true})
}
