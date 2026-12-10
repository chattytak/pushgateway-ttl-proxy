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

package proxy_test

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/proxy"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/pushgateway"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/selfmetrics"
)

var receipt = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

const protoAccept = "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;escaping=allow-utf-8"

// sample is one pushed gauge sample, written to a group at a time before the
// receipt time.
type sample struct {
	family string
	labels map[string]string
	value  float64
	age    time.Duration
}

// fakePushgateway serves the query API, the metrics and readiness for a
// fixed set of samples, plus a Pushgateway metric that has no group.
type fakePushgateway struct {
	samples     []sample
	readyStatus atomic.Int32
	queryAPI    http.HandlerFunc // overrides the query API when set
	metrics     http.HandlerFunc // overrides the metrics when set
	requests    atomic.Int32
}

func (f *fakePushgateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	switch r.URL.Path {
	case "/api/v1/metrics":
		if f.queryAPI != nil {
			f.queryAPI(w, r)
			return
		}
		f.serveQueryAPI(w)
	case "/metrics":
		if f.metrics != nil {
			f.metrics(w, r)
			return
		}
		f.serveMetrics(w)
	case "/-/ready":
		w.WriteHeader(int(f.readyStatus.Load()))
	default:
		http.NotFound(w, r)
	}
}

// Each sample is its own group, keyed by its labels.
func (f *fakePushgateway) serveQueryAPI(w http.ResponseWriter) {
	data := []map[string]any{} // Pushgateway sends [] for an empty store.
	for _, s := range f.samples {
		data = append(data, map[string]any{
			"labels": s.labels,
			s.family: map[string]any{
				"time_stamp": receipt.Add(-s.age),
				"type":       "GAUGE",
				"metrics":    []any{map[string]any{"labels": s.labels, "value": "1"}},
			},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
}

func (f *fakePushgateway) serveMetrics(w http.ResponseWriter) {
	byName := map[string]*dto.MetricFamily{
		"go_goroutines": {
			Name: new("go_goroutines"), Help: new("Pushgateway's own."), Type: dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: new(9.0)}}},
		},
	}
	for _, s := range f.samples {
		mf, ok := byName[s.family]
		if !ok {
			mf = &dto.MetricFamily{Name: new(s.family), Help: new("help"), Type: dto.MetricType_GAUGE.Enum()}
			byName[s.family] = mf
		}
		m := &dto.Metric{Gauge: &dto.Gauge{Value: new(s.value)}}
		for k, v := range s.labels {
			m.Label = append(m.Label, &dto.LabelPair{Name: new(k), Value: new(v)})
		}
		sort.Slice(m.Label, func(i, j int) bool { return m.Label[i].GetName() < m.Label[j].GetName() })
		mf.Metric = append(mf.Metric, m)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	format := expfmt.NewFormat(expfmt.TypeProtoDelim).WithEscapingScheme(model.NoEscaping)
	w.Header().Set("Content-Type", string(format))
	enc := expfmt.NewEncoder(w, format)
	for _, n := range names {
		_ = enc.Encode(byName[n])
	}
}

type setup struct {
	upstream *fakePushgateway
	handler  http.Handler
	metrics  *selfmetrics.Metrics
}

func newSetup(t *testing.T, routePrefix string, timeout time.Duration, samples ...sample) *setup {
	t.Helper()
	fake := &fakePushgateway{samples: samples}
	fake.readyStatus.Store(http.StatusOK)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return newSetupWithURL(t, srv.URL, routePrefix, timeout, fake)
}

func newSetupWithURL(t *testing.T, url, routePrefix string, timeout time.Duration, fake *fakePushgateway) *setup {
	t.Helper()
	return newSetupWithLogger(t, url, routePrefix, timeout, fake, slog.New(slog.DiscardHandler))
}

func newSetupWithLogger(t *testing.T, url, routePrefix string, timeout time.Duration, fake *fakePushgateway, logger *slog.Logger) *setup {
	t.Helper()
	client, err := pushgateway.New(url, "", "/metrics", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	m := selfmetrics.New()
	h := proxy.New(proxy.Config{
		RoutePrefix:   routePrefix,
		TelemetryPath: "/metrics",
		TTL:           expiry.ConstantTTL(time.Minute),
		Upstream:      client,
		Timeout:       timeout,
		Metrics:       m,
		Logger:        logger,
		Now:           func() time.Time { return receipt },
	})
	return &setup{upstream: fake, handler: h, metrics: m}
}

func (s *setup) do(method, target string, header map[string]string) *http.Response {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	return rec.Result()
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decode(t *testing.T, resp *http.Response) map[string]*dto.MetricFamily {
	t.Helper()
	dec := expfmt.NewDecoder(resp.Body, expfmt.NewFormat(expfmt.TypeProtoDelim).WithEscapingScheme(model.NoEscaping))
	out := map[string]*dto.MetricFamily{}
	for {
		mf := &dto.MetricFamily{}
		err := dec.Decode(mf)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[mf.GetName()] = mf
	}
}

func jobs(mf *dto.MetricFamily) []string {
	var js []string
	for _, m := range mf.GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetName() == "job" {
				js = append(js, l.GetValue())
			}
		}
	}
	sort.Strings(js)
	return js
}

func TestScrapeOmitsExpiredSamples(t *testing.T) {
	s := newSetup(t, "", time.Second,
		sample{"backup_files", map[string]string{"job": "old", "instance": "cp-1"}, 1, 60 * time.Second},
		sample{"backup_files", map[string]string{"job": "fresh", "instance": "cp-2"}, 2, 59 * time.Second},
		sample{"backup_duration_seconds", map[string]string{"job": "old", "instance": "cp-1"}, 3, time.Hour},
	)

	resp := s.do(http.MethodGet, "/metrics", map[string]string{"Accept": protoAccept})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body(t, resp))
	}
	got := decode(t, resp)

	if js := jobs(got["backup_files"]); strings.Join(js, ",") != "fresh" {
		t.Errorf("backup_files jobs = %v, want [fresh]", js)
	}
	if _, ok := got["backup_duration_seconds"]; ok {
		t.Error("a family with every sample expired is still served")
	}
	if _, ok := got["go_goroutines"]; !ok {
		t.Error("Pushgateway's own metric is missing")
	}
	for name := range got {
		if strings.HasPrefix(name, "pushgateway_ttl_proxy_") {
			t.Errorf("the proxy's own metric %s is in the proxied metrics", name)
		}
	}
}

func TestScrapeNegotiatesFormatAndEncoding(t *testing.T) {
	s := newSetup(t, "", time.Second, sample{"backup_files", map[string]string{"job": "a"}, 1, 0})

	resp := s.do(http.MethodGet, "/metrics", map[string]string{"Accept": "text/plain;version=0.0.4"})
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q, want the text format", ct)
	}
	if b := body(t, resp); !strings.Contains(b, `backup_files{job="a"} 1`) {
		t.Errorf("body lacks the sample:\n%s", b)
	}

	resp = s.do(http.MethodGet, "/metrics", map[string]string{"Accept-Encoding": "gzip"})
	if ce := resp.Header.Get("Content-Encoding"); ce != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", ce)
	}
}

func TestScrapeRecordsExpiredCounts(t *testing.T) {
	s := newSetup(t, "", time.Second,
		sample{"a", map[string]string{"job": "x"}, 1, time.Hour},
		sample{"b", map[string]string{"job": "y"}, 1, time.Hour},
		sample{"c", map[string]string{"job": "z"}, 1, 0},
	)
	s.do(http.MethodGet, "/metrics", nil)

	b := body(t, s.do(http.MethodGet, "/proxy/metrics", nil))
	for _, want := range []string{
		"pushgateway_ttl_proxy_last_scrape_expired_families 2",
		"pushgateway_ttl_proxy_last_scrape_expired_metrics 2",
		`pushgateway_ttl_proxy_upstream_requests_total{request="query_api",result="success"} 1`,
		`pushgateway_ttl_proxy_upstream_requests_total{request="metrics",result="success"} 1`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("self metrics lack %q", want)
		}
	}
}

func TestSelfMetricsAreSeparate(t *testing.T) {
	s := newSetup(t, "", time.Second, sample{"backup_files", map[string]string{"job": "a"}, 1, 0})
	b := body(t, s.do(http.MethodGet, "/proxy/metrics", nil))
	if !strings.Contains(b, "pushgateway_ttl_proxy_build_info{") {
		t.Error("self metrics lack build_info")
	}
	if strings.Contains(b, "backup_files") {
		t.Error("self metrics contain proxied metrics")
	}
	if got := s.upstream.requests.Load(); got != 0 {
		t.Errorf("self metrics made %d upstream requests, want 0", got)
	}
}

func TestRouting(t *testing.T) {
	s := newSetup(t, "/pgp/", time.Second)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodPatch, http.MethodOptions} {
		for _, target := range []string{"/pgp/metrics", "/pgp/metrics/job/a", "/pgp/api/v1/metrics", "/anything"} {
			resp := s.do(method, target, nil)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: status %d, want 405", method, target, resp.StatusCode)
			}
			if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
				t.Errorf("%s %s: Allow = %q, want GET", method, target, allow)
			}
			if method != http.MethodHead && !strings.Contains(body(t, resp), "read-only") {
				t.Errorf("%s %s: body does not say the proxy is read-only", method, target)
			}
		}
	}
	for _, target := range []string{"/metrics", "/-/healthy", "/pgp/api/v1/metrics", "/pgp/metrics/job/a", "/pgp/", "/pgp/debug/pprof/", "/pgp/-/quit"} {
		if resp := s.do(http.MethodGet, target, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", target, resp.StatusCode)
		}
	}
	for _, target := range []string{"/pgp/metrics", "/pgp/-/healthy", "/pgp/-/ready", "/pgp/proxy/metrics"} {
		if resp := s.do(http.MethodGet, target, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", target, resp.StatusCode)
		}
	}
	if got := s.upstream.requests.Load(); got != 3 {
		t.Errorf("upstream saw %d requests, want 3 (query API, metrics, ready)", got)
	}
}

func TestHealthyDoesNotContactPushgateway(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	s := newSetupWithURL(t, url, "", time.Second, nil)

	if resp := s.do(http.MethodGet, "/-/healthy", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("healthy: status %d, want 200", resp.StatusCode)
	}
	if resp := s.do(http.MethodGet, "/-/ready", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("ready with Pushgateway down: status %d, want 503", resp.StatusCode)
	}
}

func TestReadyFollowsPushgateway(t *testing.T) {
	s := newSetup(t, "", time.Second)
	if resp := s.do(http.MethodGet, "/-/ready", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("status %d, want 200", resp.StatusCode)
	}
	s.upstream.readyStatus.Store(http.StatusServiceUnavailable)
	if resp := s.do(http.MethodGet, "/-/ready", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", resp.StatusCode)
	}
}

func TestScrapeErrors(t *testing.T) {
	const detail = "internal detail 10.0.0.7"
	failing := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, detail, http.StatusInternalServerError)
	}
	hanging := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	invalid := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(detail)) }

	tests := []struct {
		name               string
		queryAPI, metrics  http.HandlerFunc
		status             int
		body, resultMetric string
	}{
		{"query API non-200", failing, nil, http.StatusBadGateway, "upstream query API read failed", `request="query_api",result="error"} 1`},
		{"query API invalid", invalid, nil, http.StatusBadGateway, "upstream query API read failed", `request="query_api",result="error"} 1`},
		{"query API timeout", hanging, nil, http.StatusGatewayTimeout, "upstream query API read timed out", `request="query_api",result="timeout"} 1`},
		{"metrics non-200", nil, failing, http.StatusBadGateway, "upstream metrics read failed", `request="metrics",result="error"} 1`},
		{"metrics invalid", nil, invalid, http.StatusBadGateway, "upstream metrics read failed", `request="metrics",result="error"} 1`},
		{"metrics timeout", nil, hanging, http.StatusGatewayTimeout, "upstream metrics read timed out", `request="metrics",result="timeout"} 1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t, "", 100*time.Millisecond)
			s.upstream.queryAPI = tt.queryAPI
			s.upstream.metrics = tt.metrics

			resp := s.do(http.MethodGet, "/metrics", nil)
			b := body(t, resp)
			if resp.StatusCode != tt.status {
				t.Errorf("status %d, want %d", resp.StatusCode, tt.status)
			}
			if strings.TrimSpace(b) != tt.body {
				t.Errorf("body %q, want %q", b, tt.body)
			}
			if strings.Contains(b, detail) {
				t.Error("body carries upstream details")
			}
			self := body(t, s.do(http.MethodGet, "/proxy/metrics", nil))
			if !strings.Contains(self, "pushgateway_ttl_proxy_upstream_requests_total{"+tt.resultMetric) {
				t.Errorf("self metrics lack %s", tt.resultMetric)
			}
		})
	}
}

// The fake upstream writes the sample exactly one TTL before the receipt
// time that the proxy takes from Config.Now, so the sample must be omitted
// at the boundary.
func TestScrapeJudgesAgainstTheReceiptTime(t *testing.T) {
	s := newSetup(t, "", time.Second,
		sample{"a", map[string]string{"job": "x"}, 1, time.Minute},
		sample{"b", map[string]string{"job": "x"}, 1, time.Minute - time.Millisecond},
	)
	got := decode(t, s.do(http.MethodGet, "/metrics", map[string]string{"Accept": protoAccept}))
	if _, ok := got["a"]; ok {
		t.Error("a sample exactly one TTL old at receipt is served")
	}
	if _, ok := got["b"]; !ok {
		t.Error("a sample just under one TTL old at receipt is missing")
	}
}

func TestPaths(t *testing.T) {
	got := proxy.Paths("pgp/", "/custom")
	want := []string{"/pgp/custom", "/pgp/-/healthy", "/pgp/-/ready", "/pgp/proxy/metrics"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v, want %v", got, want)
	}
}

// logRecord is one record written by the JSON handler.
type logRecord map[string]any

func captureLogs(t *testing.T) (*slog.Logger, func() []logRecord) {
	t.Helper()
	var buf strings.Builder
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, func() []logRecord {
		var records []logRecord
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var r logRecord
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			records = append(records, r)
		}
		return records
	}
}

// Data that pushers control reaches the log only at debug.
func TestUpstreamFailureLogs(t *testing.T) {
	const pushed = "pushed_name_from_an_attacker"
	tests := []struct {
		name     string
		queryAPI http.HandlerFunc
		// wantWarn is part of the warn record. wantDebug is part of a debug
		// record, or empty if none is expected.
		wantWarn, wantDebug string
	}{
		{
			name: "invalid response",
			queryAPI: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"success","data":[{"labels":{"job":"a"},"` + pushed + `":{"metrics":[{"labels":{"job":"a"}}]}}]}`))
			},
			wantWarn:  "family time_stamp is missing",
			wantDebug: pushed,
		},
		{
			name: "non-200 answer",
			queryAPI: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, pushed, http.StatusInternalServerError)
			},
			wantWarn: "500 Internal Server Error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakePushgateway{queryAPI: tt.queryAPI}
			fake.readyStatus.Store(http.StatusOK)
			srv := httptest.NewServer(fake)
			t.Cleanup(srv.Close)
			logger, records := captureLogs(t)
			s := newSetupWithLogger(t, srv.URL, "", time.Second, fake, logger)

			_ = body(t, s.do(http.MethodGet, "/metrics", nil))

			var warn, debug string
			for _, r := range records() {
				line, _ := json.Marshal(r)
				switch r["level"] {
				case "WARN":
					warn += string(line)
				case "DEBUG":
					debug += string(line)
				default:
					if strings.Contains(string(line), pushed) {
						t.Errorf("record above debug quotes pushed data: %s", line)
					}
				}
			}
			if !strings.Contains(warn, tt.wantWarn) {
				t.Errorf("warn records %s lack %q", warn, tt.wantWarn)
			}
			if strings.Contains(warn, pushed) {
				t.Errorf("warn records quote pushed data: %s", warn)
			}
			if tt.wantDebug != "" && !strings.Contains(debug, tt.wantDebug) {
				t.Errorf("debug records %s lack %q", debug, tt.wantDebug)
			}
		})
	}
}
