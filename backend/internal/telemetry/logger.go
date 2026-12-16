package telemetry

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// sensitiveKeys are log keys whose values are always dropped. This is only a
// backstop: callers must still never pass such values to the logger.
var sensitiveKeys = map[string]struct{}{
	"authorization": {}, "cookie": {}, "set_cookie": {}, "password": {},
	"passwd": {}, "secret": {}, "token": {}, "api_key": {}, "dsn": {},
	"database_url": {}, "body": {}, "payload": {}, "request_body": {},
	"response_body": {}, "note": {}, "notes": {}, "amount": {}, "amount_vnd": {},
	"sql": {}, "query": {}, "args": {}, "arguments": {}, "user_id": {},
	"ledger_id": {}, "identity": {}, "account_id": {}, "category_id": {},
	"transaction_id": {}, "session": {},
}

const redactedValue = "[redacted]"

func isSensitive(key string) bool {
	key = strings.ToLower(strings.ReplaceAll(key, "-", "_"))
	if _, ok := sensitiveKeys[key]; ok {
		return true
	}
	// Group-qualified keys arrive as "group.key".
	_, last, _ := strings.Cut(key, ".")
	_, ok := sensitiveKeys[last]
	return ok
}

func redact(a slog.Attr) slog.Attr {
	if isSensitive(a.Key) {
		return slog.String(a.Key, redactedValue)
	}
	if a.Value.Kind() == slog.KindGroup {
		nested := a.Value.Group()
		redacted := make([]slog.Attr, len(nested))
		for i, n := range nested {
			redacted[i] = redact(n)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(redacted...)}
	}
	return a
}

// handler decorates a slog.Handler with trace correlation and key redaction.
// Bound attributes and groups (WithAttrs/WithGroup) are replayed per record so
// trace_id and span_id always stay at the top level of the JSON line, even
// when the caller grouped its logger.
type handler struct {
	root   slog.Handler
	groups []string
	attrs  []slog.Attr
	// depths[i] is the number of groups open when attrs[i] was bound.
	depths []int
}

func newHandler(w io.Writer, level slog.Leveler) handler {
	return handler{root: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})}
}

func (h handler) Enabled(_ context.Context, level slog.Level) bool {
	return h.root.Enabled(context.Background(), level)
}

// nestAttrs wraps attrs in the given open groups, as one unnamed group per
// depth so the JSON handler writes a single object per group.
func nestAttrs(groups []string, attrs []slog.Attr) slog.Attr {
	value := slog.GroupValue(attrs...)
	for i := len(groups) - 1; i >= 0; i-- {
		value = slog.GroupValue(slog.Attr{Key: groups[i], Value: value})
	}
	return slog.Attr{Value: value}
}

// emit adds bound attributes and the call's attributes to the record. It
// mirrors slog: attributes bound or passed after WithGroup belong to that
// group, and all attributes of one depth are merged into a single object.
func (h handler) emit(out *slog.Record, call []slog.Attr) {
	byDepth := make(map[int][]slog.Attr, len(h.groups)+1)
	for i, a := range h.attrs {
		byDepth[h.depths[i]] = append(byDepth[h.depths[i]], a)
	}
	byDepth[len(h.groups)] = append(byDepth[len(h.groups)], call...)
	for depth := 0; depth <= len(h.groups); depth++ {
		if attrs := byDepth[depth]; len(attrs) > 0 {
			out.AddAttrs(nestAttrs(h.groups[:depth], attrs))
		}
	}
}

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		// Standard OpenTelemetry log correlation keys, always top-level.
		out.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	call := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		call = append(call, redact(a))
		return true
	})
	h.emit(&out, call)
	return h.root.Handle(ctx, out)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	attrs = slices.Clone(attrs)
	depths := slices.Clone(h.depths)
	for range attrs {
		depths = append(depths, len(h.groups))
	}
	for i, a := range attrs {
		attrs[i] = redact(a)
	}
	return handler{
		root:   h.root,
		groups: h.groups,
		attrs:  append(slices.Clone(h.attrs), attrs...),
		depths: depths,
	}
}

func (h handler) WithGroup(name string) slog.Handler {
	groups := make([]string, len(h.groups), len(h.groups)+1)
	copy(groups, h.groups)
	return handler{root: h.root, groups: append(groups, name), attrs: h.attrs, depths: h.depths}
}
