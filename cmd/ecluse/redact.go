package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

const redacted = "[REDACTED]"

// redactHandler wraps a slog.Handler and replaces every secret value found in
// the message or in any attribute by "[REDACTED]".
type redactHandler struct {
	inner   slog.Handler
	secrets []string // non-empty, longest first
	encoded []string // base64 forms of secrets (std, raw std, URL, raw URL)
}

func newRedactHandler(inner slog.Handler, secrets []string) *redactHandler {
	var s []string
	for _, v := range secrets {
		if v != "" {
			s = append(s, v)
		}
	}
	sort.Slice(s, func(i, j int) bool { return len(s[i]) > len(s[j]) })
	var enc []string
	for _, v := range s {
		b := []byte(v)
		enc = append(enc, base64.StdEncoding.EncodeToString(b), base64.RawStdEncoding.EncodeToString(b),
			base64.URLEncoding.EncodeToString(b), base64.RawURLEncoding.EncodeToString(b))
	}
	return &redactHandler{inner: inner, secrets: s, encoded: enc}
}

func (h *redactHandler) clean(s string) string {
	for _, sec := range h.secrets {
		s = strings.ReplaceAll(s, sec, redacted)
	}
	// []byte fields inside structs/maps are marshalled as base64.
	for _, enc := range h.encoded {
		s = strings.ReplaceAll(s, enc, redacted)
	}
	return s
}

func (h *redactHandler) attr(a slog.Attr) slog.Attr {
	a.Key = h.clean(a.Key)
	a.Value = a.Value.Resolve()
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(h.clean(a.Value.String()))
	case slog.KindGroup:
		in := a.Value.Group()
		out := make([]slog.Attr, len(in))
		for i, g := range in {
			out[i] = h.attr(g)
		}
		a.Value = slog.GroupValue(out...)
	case slog.KindAny:
		// Always replace with text: the JSON handler would otherwise
		// marshal the value itself (pointers, MarshalJSON, []byte) and could
		// reveal a secret that %+v does not show.
		v := a.Value.Any()
		var s string
		switch x := v.(type) {
		case []byte:
			s = string(x)
		case json.RawMessage:
			s = string(x)
		case error:
			s = x.Error()
		case fmt.Stringer:
			s = x.String()
		default:
			if j, err := json.Marshal(v); err == nil {
				s = string(j)
			} else {
				s = fmt.Sprintf("%+v", v)
			}
		}
		a.Value = slog.StringValue(h.clean(s))
	}
	return a
}

func (h *redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *redactHandler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, h.clean(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(h.attr(a))
		return true
	})
	return h.inner.Handle(ctx, nr)
}

func (h *redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = h.attr(a)
	}
	return &redactHandler{inner: h.inner.WithAttrs(out), secrets: h.secrets, encoded: h.encoded}
}

func (h *redactHandler) WithGroup(name string) slog.Handler {
	return &redactHandler{inner: h.inner.WithGroup(h.clean(name)), secrets: h.secrets, encoded: h.encoded}
}
