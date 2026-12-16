// Package httpapi is the Gin adapter. It maps the authenticated identity and the
// strict v1 wire contract onto use-case inputs and outcomes. Domain and use cases
// never see Gin types; telemetry middleware is wired at startup, outside the use case.
package httpapi

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

const (
	// MaxCommandBytes equals the client's default request limit.
	MaxCommandBytes = 256 * 1024
	contentType     = "application/json; charset=utf-8"
)

// Paths of the provisional v1 contract.
const (
	PathSnapshot = "/api/v1/ledger"
	PathCommands = "/api/v1/ledger/commands"
)

// Draft headers of the isolated contract extension. The shipped client sends none.
const (
	HeaderExpectedRevision = "X-Expected-Revision"
	HeaderIdempotencyKey   = "Idempotency-Key"
	// HeaderConflictKind reports why a write returned 409: "revision" or "idempotency-key".
	HeaderConflictKind = "X-Moneko-Conflict"
)

// Identity resolves the private ledger of the caller. It must come from the
// authenticated principal; the only shipped implementation is the loopback demo
// identity in cmd/moneko-api. Tests inject synthetic identities here.
type Identity interface {
	// LedgerID returns the caller's ledger, or false when the caller is not known.
	LedgerID(c *gin.Context) (ledgerID string, ok bool)
}

// Dependencies are everything the router needs.
type Dependencies struct {
	Service  *usecase.Service
	Identity Identity
	// Telemetry is optional. When set, its middleware runs before every route
	// and each handler opens a ledger command span and classifies its outcome,
	// so the HTTP log line and the ledger.command metric always agree.
	// Without it no middleware, recovery or logging is installed.
	Telemetry *telemetry.Telemetry
}

// handlers holds the use case and the identity resolver; no Gin types leave this package.
type handlers struct {
	service  *usecase.Service
	identity Identity
	tel      *telemetry.Telemetry
}

// command opens the ledger command span before anything is parsed. The name is
// a static allowlisted label, never derived from the request. The returned end
// function records the final outcome exactly once.
func (h *handlers) startCommand(c *gin.Context, name string) (finish func(outcome string)) {
	if h.tel == nil {
		return func(string) {}
	}
	ctx, cmd := h.tel.Commands().Start(c.Request.Context(), name)
	c.Request = c.Request.WithContext(ctx) // the middleware reads cmd.End's outcome
	return func(outcome string) { cmd.End(outcome) }
}

// record is the single place a classified outcome is written for both signals.
func (h *handlers) record(c *gin.Context, finish func(string), outcome string) {
	if h.tel != nil {
		telemetry.SetOutcome(c, outcome)
	}
	finish(outcome)
}

func writeJSON(c *gin.Context, status int, body []byte) {
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-store")
	c.Data(status, contentType, body)
}

func writeError(c *gin.Context, status int, code domain.Code, message string) {
	body, err := domain.Marshal(domain.CommandResult{OK: false, Error: &domain.ApiError{Code: string(code), Message: message}})
	if err != nil {
		c.String(http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(c, status, body)
}

func parseDraftHeaders(c *gin.Context) (usecase.TransferOptions, bool) {
	var opt usecase.TransferOptions
	if raw := strings.TrimSpace(c.GetHeader(HeaderExpectedRevision)); raw != "" {
		if !revisionPattern.MatchString(raw) {
			writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
			return opt, false
		}
		rev, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
			return opt, false
		}
		opt.ExpectedRevision = &rev
	}
	if raw := c.GetHeader(HeaderIdempotencyKey); raw != "" {
		if !idempotencyPattern.MatchString(raw) {
			writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
			return opt, false
		}
		key := raw
		opt.IdempotencyKey = &key
	}
	return opt, true
}

// decodeCommand reads exactly one strict JSON value within the byte limit and
// applies the client's shape rules (src/api/validation.ts). Money is never
// decoded through float64 and nothing is coerced.
func decodeCommand(c *gin.Context) (domain.TransferCommand, bool) {
	var cmd domain.TransferCommand
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return cmd, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, MaxCommandBytes))
	if err != nil {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return cmd, false
	}
	parsed, err := strictCommand(body)
	if err != nil {
		writeError(c, http.StatusBadRequest, domain.CodeInvalidBody, domain.MsgInvalidBody)
		return cmd, false
	}
	if parsed.Type != "transaction.save" {
		// Well-formed but not implemented by this spike: a definitive rejection, not a write.
		writeError(c, http.StatusUnprocessableEntity, domain.CodeValidationFailed, domain.MsgUnsupported)
		return cmd, false
	}
	if parsed.OriginalID != nil {
		writeError(c, http.StatusUnprocessableEntity, domain.CodeValidationFailed, domain.MsgUnsupportedEdit)
		return cmd, false
	}
	if parsed.Draft.Kind != string(domain.KindTransfer) {
		writeError(c, http.StatusUnprocessableEntity, domain.CodeValidationFailed, domain.MsgUnsupportedKind)
		return cmd, false
	}
	cmd = domain.TransferCommand{
		ID: parsed.ID, Kind: parsed.Draft.Kind, Amount: parsed.Draft.Amount,
		Account: parsed.Draft.Account, Target: parsed.Draft.Target, Category: parsed.Draft.Category,
		Date: parsed.Draft.Date, Fee: parsed.Draft.Fee, FeeCategory: parsed.Draft.FeeCategory,
		Note: parsed.Draft.Note,
	}
	return cmd, true
}

var (
	revisionPattern    = regexp.MustCompile(`^[0-9]{1,15}$`)
	idempotencyPattern = regexp.MustCompile(`^[!-~]{1,128}$`)
)

// NewRouter builds the v1 routes on a bare Gin engine (no default logger).
// Additional middleware, such as telemetry, is appended by the caller.
func NewRouter(deps Dependencies) (*gin.Engine, error) {
	if deps.Service == nil || deps.Identity == nil {
		return nil, errors.New("httpapi: service and identity are required")
	}
	h := &handlers{service: deps.Service, identity: deps.Identity, tel: deps.Telemetry}
	r := gin.New()
	// Middleware is attached before any route is registered. There is no default
	// gin.Recovery: the telemetry middleware recovers without dumping request data.
	if deps.Telemetry != nil {
		r.Use(deps.Telemetry.GinMiddleware())
	}
	r.NoRoute(func(c *gin.Context) { writeError(c, http.StatusNotFound, domain.CodeNotFound, domain.MsgNotFound) })
	r.NoMethod(func(c *gin.Context) { writeError(c, http.StatusNotFound, domain.CodeNotFound, domain.MsgNotFound) })
	r.GET(PathSnapshot, h.snapshot)
	r.POST(PathCommands, h.command)
	return r, nil
}

func (h *handlers) snapshot(c *gin.Context) {
	finish := h.startCommand(c, "snapshot.read")
	ledgerID, ok := h.identity.LedgerID(c)
	if !ok {
		h.reject(c, finish, telemetry.OutcomeRejected, http.StatusNotFound, domain.CodeNotFound, domain.MsgNotFound)
		return
	}
	// The request context (deadline, cancellation, trace span) crosses every adapter.
	_, body, err := h.service.Snapshot(c.Request.Context(), ledgerID)
	switch {
	case err == nil:
		h.record(c, finish, telemetry.OutcomeOK)
		writeJSON(c, http.StatusOK, body)
	case errors.Is(err, usecase.ErrLedgerNotFound):
		h.reject(c, finish, telemetry.OutcomeRejected, http.StatusNotFound, domain.CodeNotFound, domain.MsgNotFound)
	default:
		h.failed(c, finish, err)
	}
}

// failed classifies a store failure. Only the error's type is inspected and
// nothing from it reaches the client; the server never retries.
func (h *handlers) failed(c *gin.Context, finish func(string), err error) {
	outcome := telemetry.OutcomeUnavailable
	var uncertain *usecase.UncertainError
	if errors.As(err, &uncertain) {
		// The commit may or may not have happened: the client must reconcile.
		outcome = telemetry.OutcomeUncertain
	}
	c.Error(err)
	h.reject(c, finish, outcome, http.StatusInternalServerError, domain.CodeInternal, domain.MsgInternal)
}

func (h *handlers) reject(c *gin.Context, finish func(string), outcome string, status int, code domain.Code, message string) {
	h.record(c, finish, outcome)
	writeError(c, status, code, message)
}

// outcomeOfResult maps a classified use-case envelope to a telemetry outcome.
func outcomeOfResult(out usecase.Outcome) string {
	switch {
	case out.Result.OK:
		return telemetry.OutcomeOK // committed, or replayed from the stored receipt
	case out.Result.Error != nil && out.Result.Error.Code == string(domain.CodeConflict):
		return telemetry.OutcomeConflict // stale revision or idempotency key reuse
	case out.Result.Error != nil && (out.Result.Error.Code == string(domain.CodeNotFound) || out.Result.Error.Code == string(domain.CodeValidationFailed)):
		return telemetry.OutcomeRejected
	}
	return telemetry.OutcomeUnavailable
}

func (h *handlers) command(c *gin.Context) {
	finish := h.startCommand(c, "transaction.save")
	ledgerID, ok := h.identity.LedgerID(c)
	if !ok {
		h.reject(c, finish, telemetry.OutcomeRejected, http.StatusNotFound, domain.CodeNotFound, domain.MsgNotFound)
		return
	}
	options, ok := parseDraftHeaders(c)
	if !ok {
		h.record(c, finish, telemetry.OutcomeInvalid)
		return
	}
	cmd, ok := decodeCommand(c)
	if !ok {
		// 400: malformed wire input. 422: well-formed but unsupported command.
		classified := telemetry.OutcomeInvalid
		if c.Writer.Status() == http.StatusUnprocessableEntity {
			classified = telemetry.OutcomeRejected
		}
		h.record(c, finish, classified)
		return
	}
	outcome, err := h.service.CreateTransfer(c.Request.Context(), ledgerID, cmd, options)
	if err != nil {
		h.failed(c, finish, err)
		return
	}
	classified := outcomeOfResult(outcome)
	h.record(c, finish, classified)
	status := http.StatusOK
	if !outcome.Result.OK {
		status = domain.Code(outcome.Result.Error.Code).HTTPStatus()
		if outcome.ConflictKind != "" {
			c.Header(HeaderConflictKind, outcome.ConflictKind)
		}
	}
	writeJSON(c, status, outcome.Body)
}
