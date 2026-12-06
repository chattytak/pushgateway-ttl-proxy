// Copyright 2026 The pushgateway-ttl-proxy Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package logging bounds the length of every log record.
//
// Escaping is left to promslog. Length is not: slog writes values in full,
// and the proxy logs data that comes from Pushgateway on every failed
// scrape, so unbounded values would let anyone who can push grow the log.
package logging

import (
	"context"
	"fmt"
	"log/slog"
	"unicode/utf8"
)

// MaxValueBytes bounds the message and each attribute value of a record,
// before the output format escapes them.
const MaxValueBytes = 1024

const truncatedSuffix = "...(truncated)"

// NewHandler returns a handler that passes records to h with the message
// and every attribute value cut to MaxValueBytes.
func NewHandler(h slog.Handler) slog.Handler {
	return &handler{next: h}
}

type handler struct {
	next slog.Handler
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	bounded := slog.NewRecord(r.Time, r.Level, truncate(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		bounded.AddAttrs(boundAttr(a))
		return true
	})
	return h.next.Handle(ctx, bounded)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	bounded := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		bounded[i] = boundAttr(a)
	}
	return &handler{next: h.next.WithAttrs(bounded)}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name)}
}

func boundAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, truncate(v.String()))
	case slog.KindGroup:
		group := v.Group()
		bounded := make([]any, len(group))
		for i, ga := range group {
			bounded[i] = boundAttr(ga)
		}
		return slog.Group(a.Key, bounded...)
	case slog.KindAny:
		// Errors and other values are written as text. Keep the value as it
		// is unless its text is too long, so that the output format does not
		// change for ordinary values.
		s := anyText(v.Any())
		if len(s) > MaxValueBytes {
			return slog.String(a.Key, truncate(s))
		}
		return slog.Attr{Key: a.Key, Value: v}
	default:
		// Numbers, booleans, times and durations have a bounded length.
		return slog.Attr{Key: a.Key, Value: v}
	}
}

func anyText(v any) string {
	switch x := v.(type) {
	case error:
		return x.Error()
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

// truncate cuts s to at most MaxValueBytes bytes on a UTF-8 boundary,
// including a suffix that marks the cut.
func truncate(s string) string {
	if len(s) <= MaxValueBytes {
		return s
	}
	end := MaxValueBytes - len(truncatedSuffix)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + truncatedSuffix
}
