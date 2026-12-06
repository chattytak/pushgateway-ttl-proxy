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

package logging_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/prometheus/common/promslog"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/logging"
)

var long = strings.Repeat("x", 3*logging.MaxValueBytes)

func newJSONLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(logging.NewHandler(slog.NewJSONHandler(buf, nil)))
}

func decodeJSON(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("%v: %s", err, buf)
	}
	return m
}

func checkBounded(t *testing.T, name string, v any) {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%s is %T, want a string", name, v)
	}
	if len(s) > logging.MaxValueBytes {
		t.Errorf("%s is %d bytes, want at most %d", name, len(s), logging.MaxValueBytes)
	}
	if !strings.HasSuffix(s, "...(truncated)") {
		t.Errorf("%s does not mark the cut: %q", name, s[len(s)-20:])
	}
}

func TestLongValuesAreCut(t *testing.T) {
	var buf bytes.Buffer
	newJSONLogger(&buf).Warn(long,
		"string", long,
		"error", errors.New(long),
		"bytes", []byte(long),
		slog.Group("group", "inner", long),
		"valuer", valuer(long),
	)
	m := decodeJSON(t, &buf)
	checkBounded(t, "msg", m["msg"])
	checkBounded(t, "string", m["string"])
	checkBounded(t, "error", m["error"])
	checkBounded(t, "bytes", m["bytes"])
	checkBounded(t, "valuer", m["valuer"])
	checkBounded(t, "group.inner", m["group"].(map[string]any)["inner"])
}

type valuer string

func (v valuer) LogValue() slog.Value { return slog.StringValue(string(v)) }

func TestWithAttrsAreCut(t *testing.T) {
	var buf bytes.Buffer
	newJSONLogger(&buf).With("component", long).WithGroup("g").Info("m", "k", long)
	m := decodeJSON(t, &buf)
	checkBounded(t, "component", m["component"])
	checkBounded(t, "g.k", m["g"].(map[string]any)["k"])
}

func TestShortValuesAreUnchanged(t *testing.T) {
	var buf bytes.Buffer
	newJSONLogger(&buf).Info("short", "s", "v", "n", 3, "d", 2*time.Second, "b", true, "err", errors.New("boom"), "obj", map[string]int{"a": 1})
	m := decodeJSON(t, &buf)
	if m["msg"] != "short" || m["s"] != "v" || m["n"] != 3.0 || m["d"] != float64(2*time.Second) || m["b"] != true || m["err"] != "boom" {
		t.Errorf("values changed: %v", m)
	}
	if obj, ok := m["obj"].(map[string]any); !ok || obj["a"] != 1.0 {
		t.Errorf("a short object is no longer written as an object: %v", m["obj"])
	}
}

func TestCutKeepsUTF8Valid(t *testing.T) {
	var buf bytes.Buffer
	newJSONLogger(&buf).Info("m", "s", strings.Repeat("東", logging.MaxValueBytes))
	s := decodeJSON(t, &buf)["s"].(string)
	if !utf8.ValidString(s) || len(s) > logging.MaxValueBytes {
		t.Errorf("cut value is %d bytes, valid UTF-8 %v", len(s), utf8.ValidString(s))
	}
}

// A hostile value stays on one bounded line in the format the proxy uses.
func TestLineStaysBounded(t *testing.T) {
	var buf bytes.Buffer
	cfg := promslog.Config{Style: promslog.GoKitStyle, Writer: &buf}
	logger := slog.New(logging.NewHandler(promslog.New(&cfg).Handler()))
	hostile := strings.Repeat("a\nlevel=error msg=forged \x1b[31m", 10*logging.MaxValueBytes)
	logger.Warn("upstream request failed", "err", errors.New(hostile))

	out := buf.String()
	if strings.Count(out, "\n") != 1 {
		t.Errorf("got %d lines, want 1", strings.Count(out, "\n"))
	}
	// Escaping can expand each byte to at most six, as in  .
	if limit := 6*logging.MaxValueBytes + 200; len(out) > limit {
		t.Errorf("line is %d bytes, want at most %d", len(out), limit)
	}
}

// After slog.SetDefault, as main does, output of the standard log package
// goes through the bounding handler too.
func TestStandardLogPackageIsBounded(t *testing.T) {
	var buf bytes.Buffer
	prevFlags, prevOutput, prevDefault := log.Flags(), log.Writer(), slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(prevDefault)
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})
	slog.SetDefault(newJSONLogger(&buf))
	log.Printf("Unsolicited response received on idle HTTP channel starting with %q", long)
	checkBounded(t, "msg", decodeJSON(t, &buf)["msg"])
}
