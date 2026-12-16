package telemetry

import ()

// Label values reach metrics and spans, so every one of them is bounded.

const (
	// unknownLabel replaces any value that fails validation.
	unknownLabel = "unknown"
	// unmatchedRoute is used when Gin matched no route template (404, 405).
	unmatchedRoute = "unmatched"
	// otherMethod replaces methods outside the fixed set below.
	otherMethod = "_OTHER"
	// unmatchedOutcome is used for a failed request that was never classified.
	unmatchedOutcome = "unclassified"

	maxRouteLen = 128
)

// Allowlists are the only accepted label values for each kind. Shape
// validation alone does not bound cardinality, so a value that is not listed
// here becomes unknownLabel. Add values only together with a reviewed
// dashboard or evidence need.
var (
	// commandAllowlist: ledger command names.
	commandAllowlist = newAllowlist("transaction.save", "snapshot.read")
	// outcomeAllowlist: ledger command and HTTP outcome codes.
	outcomeAllowlist = newAllowlist(OutcomeOK, OutcomeRejected, OutcomeConflict, OutcomeUncertain, OutcomeUnavailable, OutcomeInvalid)
	// txOperationAllowlist: database transaction operation names.
	txOperationAllowlist = newAllowlist("ledger.write", "snapshot.read")
	// txOutcomeAllowlist: database transaction results.
	txOutcomeAllowlist = newAllowlist(TxCommitted, TxRolledBack, TxFailed)
	// poolAllowlist: connection pool names.
	poolAllowlist = newAllowlist(PoolNameLedger)
)

type allowlist map[string]struct{}

func newAllowlist(values ...string) allowlist {
	l := make(allowlist, len(values))
	for _, v := range values {
		l[v] = struct{}{}
	}
	return l
}

func (l allowlist) bound(s string) string {
	if _, ok := l[s]; ok {
		return s
	}
	return unknownLabel
}

// boundedCommand, boundedOutcome, boundedTxOperation, boundedTxOutcome and
// boundedPool return unknownLabel for any value outside their allowlist.
func boundedCommand(s string) string     { return commandAllowlist.bound(s) }
func boundedOutcome(s string) string     { return outcomeAllowlist.bound(s) }
func boundedTxOperation(s string) string { return txOperationAllowlist.bound(s) }
func boundedTxOutcome(s string) string   { return txOutcomeAllowlist.bound(s) }
func boundedPool(s string) string        { return poolAllowlist.bound(s) }

// boundedRoute accepts only the route template Gin matched.
func boundedRoute(fullPath string) string {
	switch {
	case fullPath == "":
		return unmatchedRoute
	case len(fullPath) > maxRouteLen:
		return unknownLabel
	}
	return fullPath
}

func boundedMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE":
		return method
	}
	return otherMethod
}
