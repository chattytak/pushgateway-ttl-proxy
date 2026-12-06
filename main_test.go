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

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseTTL(t *testing.T) {
	valid := map[string]time.Duration{
		"0":     0,
		"0s":    0,
		"90s":   90 * time.Second,
		"2m":    2 * time.Minute,
		"1h30m": 90 * time.Minute,
		"24h":   24 * time.Hour,
	}
	for value, want := range valid {
		got, err := parseTTL(value)
		if err != nil || got != want {
			t.Errorf("parseTTL(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	for _, value := range []string{"", "60", "1d", "-1s", "-0s5", "soon"} {
		if _, err := parseTTL(value); err == nil {
			t.Errorf("parseTTL(%q): got no error", value)
		}
	}
}

func validOptions() options {
	return options{
		ttl:             "1m",
		telemetryPath:   "/metrics",
		upstreamTimeout: "10s",
	}
}

func TestValidate(t *testing.T) {
	if _, err := validate(validOptions()); err != nil {
		t.Fatalf("valid options: %v", err)
	}
	tests := map[string]func(*options){
		"missing TTL unit":            func(o *options) { o.ttl = "60" },
		"negative TTL":                func(o *options) { o.ttl = "-1m" },
		"zero timeout":                func(o *options) { o.upstreamTimeout = "0s" },
		"negative timeout":            func(o *options) { o.upstreamTimeout = "-1s" },
		"timeout without unit":        func(o *options) { o.upstreamTimeout = "10" },
		"relative telemetry path":     func(o *options) { o.telemetryPath = "metrics" },
		"telemetry path on healthy":   func(o *options) { o.telemetryPath = "/-/healthy" },
		"telemetry path on ready":     func(o *options) { o.telemetryPath = "/-/ready" },
		"telemetry path on self path": func(o *options) { o.telemetryPath = "/proxy/metrics" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			o := validOptions()
			change(&o)
			if _, err := validate(o); err == nil {
				t.Error("got no error")
			}
		})
	}
}

func TestNewHTTPClient(t *testing.T) {
	if _, err := newHTTPClient(""); err != nil {
		t.Errorf("no file: %v", err)
	}

	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := newHTTPClient(write("valid.yml", "basic_auth:\n  username: u\n  password_file: secret\n")); err != nil {
		t.Errorf("valid file: %v", err)
	}
	if _, err := newHTTPClient(write("invalid.yml", "no_such_field: 1\n")); err == nil {
		t.Error("invalid file: got no error")
	}
	if _, err := newHTTPClient(filepath.Join(dir, "missing.yml")); err == nil {
		t.Error("missing file: got no error")
	}
}
