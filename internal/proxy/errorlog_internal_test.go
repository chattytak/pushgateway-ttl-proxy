// Copyright 2026 The pushgateway-ttl-proxy Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package proxy

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// What the client library's handler reports is logged only at debug.
func TestResponseErrorLog(t *testing.T) {
	var buf strings.Builder
	l := responseErrorLog{logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	l.Println("error encoding and sending metric family:", errors.New(`collected metric "pushed_name"`))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d records, want 2:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "level=ERROR") || strings.Contains(lines[0], "pushed_name") {
		t.Errorf("error record %q must not quote what the handler reported", lines[0])
	}
	if !strings.Contains(lines[1], "level=DEBUG") || !strings.Contains(lines[1], "pushed_name") {
		t.Errorf("debug record %q lacks what the handler reported", lines[1])
	}
}
