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

package pushgateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/pushgateway"
)

const protoContentType = "application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=allow-utf-8"

func newClient(t *testing.T, baseURL string) *pushgateway.Client {
	t.Helper()
	c, err := pushgateway.New(baseURL, "", "/metrics", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func requireKind(t *testing.T, err error, request pushgateway.Request, kind pushgateway.Kind) *pushgateway.Error {
	t.Helper()
	var pe *pushgateway.Error
	if !errors.As(err, &pe) {
		t.Fatalf("got error %v, want a *pushgateway.Error", err)
	}
	if pe.Request != request || pe.Kind != kind {
		t.Fatalf("got %s %s (%v), want %s %s", pe.Request, pe.Kind, pe.Err, request, kind)
	}
	return pe
}

func TestNewRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name, url, telemetryPath string
	}{
		{"no scheme", "pushgateway:9091", "/metrics"},
		{"unsupported scheme", "ftp://pushgateway:9091", "/metrics"},
		{"no host", "http://", "/metrics"},
		{"path", "http://pushgateway:9091/prefix", "/metrics"},
		{"query", "http://pushgateway:9091?a=b", "/metrics"},
		{"fragment", "http://pushgateway:9091#a", "/metrics"},
		{"credentials", "http://user:pass@pushgateway:9091", "/metrics"},
		{"relative telemetry path", "http://pushgateway:9091", "metrics"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := pushgateway.New(tt.url, "", tt.telemetryPath, &http.Client{}); err == nil {
				t.Error("got no error")
			}
		})
	}
	if _, err := pushgateway.New("http://pushgateway:9091", "", "/metrics", nil); err == nil {
		t.Error("nil HTTP client: got no error")
	}
}

func TestUpstreamPaths(t *testing.T) {
	tests := []struct {
		name, base, prefix, telemetryPath string
		queryAPI, metrics, ready          string
	}{
		{"defaults", "", "", "/metrics", "/api/v1/metrics", "/metrics", "/-/ready"},
		{"trailing slash in URL", "/", "", "/metrics", "/api/v1/metrics", "/metrics", "/-/ready"},
		{"slash prefix", "", "/", "/metrics", "/api/v1/metrics", "/metrics", "/-/ready"},
		{"prefix", "", "/pg", "/metrics", "/pg/api/v1/metrics", "/pg/metrics", "/pg/-/ready"},
		{"prefix without leading slash", "", "pg", "/metrics", "/pg/api/v1/metrics", "/pg/metrics", "/pg/-/ready"},
		{"prefix with trailing slash", "", "/pg/", "/metrics", "/pg/api/v1/metrics", "/pg/metrics", "/pg/-/ready"},
		{"telemetry path", "", "/pg", "/custom/telemetry", "/pg/api/v1/metrics", "/pg/custom/telemetry", "/pg/-/ready"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.WriteHeader(http.StatusTeapot)
			})
			c, err := pushgateway.New(srv.URL+tt.base, tt.prefix, tt.telemetryPath, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			s := c.Session()
			ctx := context.Background()
			_, _ = s.QueryAPI(ctx)
			_, _ = s.Metrics(ctx)
			_ = s.Ready(ctx)
			want := []string{tt.queryAPI, tt.metrics, tt.ready}
			if !reflect.DeepEqual(paths, want) {
				t.Errorf("got paths %q, want %q", paths, want)
			}
		})
	}
}

func TestRequestHeaders(t *testing.T) {
	headers := map[string]http.Header{}
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		headers[r.URL.Path] = r.Header.Clone()
		w.WriteHeader(http.StatusTeapot)
	})
	s := newClient(t, srv.URL).Session()
	ctx := context.Background()
	_, _ = s.QueryAPI(ctx)
	_, _ = s.Metrics(ctx)
	_ = s.Ready(ctx)

	if got := headers["/metrics"].Get("Accept"); got != protoContentType {
		t.Errorf("metrics Accept = %q, want %q", got, protoContentType)
	}
	if got := headers["/api/v1/metrics"].Get("Accept"); got != "application/json" {
		t.Errorf("query API Accept = %q, want application/json", got)
	}
	for p, h := range headers {
		if ua := h.Get("User-Agent"); !strings.HasPrefix(ua, "pushgateway-ttl-proxy/") {
			t.Errorf("%s User-Agent = %q", p, ua)
		}
	}
}

// queryAPIResponse is shaped like Pushgateway's /api/v1/metrics response.
const queryAPIResponse = `{
  "status": "success",
  "data": [
    {
      "labels": {"job": "backup", "instance": "cp-1"},
      "last_push_successful": true,
      "backup_files": {
        "time_stamp": "2026-12-06T10:00:00.123456789Z",
        "type": "GAUGE",
        "help": "Files backed up.",
        "metrics": [
          {"labels": {"instance": "cp-1", "job": "backup", "region": "jp"}, "value": "42"},
          {"labels": {"instance": "cp-1", "job": "backup", "region": "us"}, "value": "7"}
        ],
        "future_family_key": {"nested": true}
      },
      "push_time_seconds": {
        "time_stamp": "2026-12-06T10:00:30Z",
        "type": "GAUGE",
        "metrics": [{"labels": {"instance": "cp-1", "job": "backup"}, "value": "1.7650152e+09"}]
      },
      "future_group_key": "ignored"
    }
  ],
  "future_top_level_key": 1
}`

func TestQueryAPI(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(queryAPIResponse))
	})

	groups, err := newClient(t, srv.URL).Session().QueryAPI(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(groups))
	}
	g := groups[0]
	sort.Slice(g.Families, func(i, j int) bool { return g.Families[i].Name < g.Families[j].Name })
	want := expiry.Group{
		Labels: map[string]string{"job": "backup", "instance": "cp-1"},
		Families: []expiry.Family{
			{
				Name:      "backup_files",
				WriteTime: time.Date(2026, 12, 6, 10, 0, 0, 123456789, time.UTC),
				Samples: []map[string]string{
					{"instance": "cp-1", "job": "backup", "region": "jp"},
					{"instance": "cp-1", "job": "backup", "region": "us"},
				},
			},
			{
				Name:      "push_time_seconds",
				WriteTime: time.Date(2026, 12, 6, 10, 0, 30, 0, time.UTC),
				Samples:   []map[string]string{{"instance": "cp-1", "job": "backup"}},
			},
		},
	}
	for i := range g.Families {
		if !g.Families[i].WriteTime.Equal(want.Families[i].WriteTime) {
			t.Errorf("family %s: write time %v, want %v", g.Families[i].Name, g.Families[i].WriteTime, want.Families[i].WriteTime)
		}
		g.Families[i].WriteTime = want.Families[i].WriteTime
	}
	if !reflect.DeepEqual(g, want) {
		t.Errorf("got %+v\nwant %+v", g, want)
	}
}

func TestQueryAPIEmptyStore(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
	})
	groups, err := newClient(t, srv.URL).Session().QueryAPI(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 0 {
		t.Errorf("got %d groups, want none", len(groups))
	}
}

func TestQueryAPIRejectsInvalidResponses(t *testing.T) {
	family := func(body string) string {
		return `{"status":"success","data":[{"labels":{"job":"a"},"x":` + body + `}]}`
	}
	tests := []struct {
		name, body, reason string
	}{
		{"not JSON", `<html>`, "query API response is not valid JSON"},
		{"error status", `{"status":"error","errorType":"internal","error":"boom"}`, "query API status is not success"},
		{"no status", `{"data":[]}`, "query API status is not success"},
		{"no data", `{"status":"success"}`, "query API data is missing"},
		{"data is not a list", `{"status":"success","data":{}}`, "query API response is not valid JSON"},
		{"group without labels", `{"status":"success","data":[{"last_push_successful":true}]}`, "group labels are missing"},
		{"group labels null", `{"status":"success","data":[{"labels":null}]}`, "group labels are missing"},
		{"group labels not strings", `{"status":"success","data":[{"labels":{"job":1}}]}`, "group labels are not valid"},
		{"family without time_stamp", family(`{"metrics":[{"labels":{"job":"a"}}]}`), "family time_stamp is missing"},
		{"family with null time_stamp", family(`{"time_stamp":null,"metrics":[{"labels":{"job":"a"}}]}`), "family time_stamp is missing"},
		{"family with unparsable time_stamp", family(`{"time_stamp":"yesterday","metrics":[{"labels":{"job":"a"}}]}`), "family is not valid"},
		{"family without metrics", family(`{"time_stamp":"2026-12-06T10:00:00Z"}`), "family metrics are missing"},
		{"sample without labels", family(`{"time_stamp":"2026-12-06T10:00:00Z","metrics":[{"value":"1"}]}`), "metric labels are missing"},
		{"sample with empty labels", family(`{"time_stamp":"2026-12-06T10:00:00Z","metrics":[{"labels":{}}]}`), "metric labels are missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := newClient(t, srv.URL).Session().QueryAPI(context.Background())
			pe := requireKind(t, err, pushgateway.RequestQueryAPI, pushgateway.KindInvalid)
			if pe.Reason != tt.reason {
				t.Errorf("got reason %q, want %q", pe.Reason, tt.reason)
			}
		})
	}
}

// A response cut off while its body is read is invalid, with a reason that
// says so.
func TestBodyCutOff(t *testing.T) {
	cutOff := func(contentType string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"status":`))
		}
	}
	t.Run("query API", func(t *testing.T) {
		srv := serve(t, cutOff("application/json"))
		_, err := newClient(t, srv.URL).Session().QueryAPI(context.Background())
		pe := requireKind(t, err, pushgateway.RequestQueryAPI, pushgateway.KindInvalid)
		if want := "query API response could not be read"; pe.Reason != want {
			t.Errorf("got reason %q, want %q", pe.Reason, want)
		}
	})
	t.Run("metrics", func(t *testing.T) {
		srv := serve(t, cutOff(protoContentType))
		_, err := newClient(t, srv.URL).Session().Metrics(context.Background())
		pe := requireKind(t, err, pushgateway.RequestMetrics, pushgateway.KindInvalid)
		if want := "metrics response could not be read or decoded"; pe.Reason != want {
			t.Errorf("got reason %q, want %q", pe.Reason, want)
		}
	})
}

func writeFamilies(t *testing.T, w http.ResponseWriter, families []*dto.MetricFamily) {
	t.Helper()
	format := expfmt.NewFormat(expfmt.TypeProtoDelim).WithEscapingScheme(model.NoEscaping)
	w.Header().Set("Content-Type", string(format))
	enc := expfmt.NewEncoder(w, format)
	for _, f := range families {
		if err := enc.Encode(f); err != nil {
			t.Error(err)
		}
	}
}

func testFamilies() []*dto.MetricFamily {
	return []*dto.MetricFamily{
		{
			Name: new("backup_files"),
			Help: new("Files backed up."),
			Type: dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{{Name: new("instance"), Value: new("cp-1")}, {Name: new("job"), Value: new("backup")}},
				Gauge: &dto.Gauge{Value: new(42.0)},
			}},
		},
		{
			Name: new("bäckup.duration_seconds"),
			Type: dto.MetricType_HISTOGRAM.Enum(),
			Metric: []*dto.Metric{{
				Label: []*dto.LabelPair{{Name: new("région"), Value: new("東京")}, {Name: new("job"), Value: new("backup")}},
				Histogram: &dto.Histogram{
					SampleCount:   proto.Uint64(3),
					SampleSum:     new(1.5),
					Schema:        proto.Int32(0),
					ZeroThreshold: new(1e-128),
					ZeroCount:     proto.Uint64(1),
					PositiveSpan:  []*dto.BucketSpan{{Offset: proto.Int32(0), Length: proto.Uint32(2)}},
					PositiveDelta: []int64{1, 0},
				},
			}},
		},
	}
}

func TestMetrics(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFamilies(t, w, testFamilies())
	})

	got, err := newClient(t, srv.URL).Session().Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := testFamilies()
	if len(got) != len(want) {
		t.Fatalf("got %d families, want %d", len(got), len(want))
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("family %d:\ngot  %v\nwant %v", i, got[i], want[i])
		}
	}
}

// Pushgateway releases that predate name escaping state no escaping scheme.
func TestMetricsAcceptsContentTypeWithoutEscaping(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited")
		enc := expfmt.NewEncoder(w, expfmt.NewFormat(expfmt.TypeProtoDelim))
		_ = enc.Encode(testFamilies()[0])
	})

	got, err := newClient(t, srv.URL).Session().Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].GetName() != "backup_files" {
		t.Errorf("got %v", got)
	}
}

func TestMetricsRejectsInvalidResponses(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        func() []byte
		reason      string
	}{
		{
			name:        "unparsable content type",
			contentType: "application/vnd.google.protobuf; proto",
			body:        func() []byte { return nil },
			reason:      "metrics content type is not valid",
		},
		{
			name:        "text format",
			contentType: "text/plain; version=0.0.4; charset=utf-8; escaping=underscores",
			body:        func() []byte { return []byte("backup_files 42\n") },
			reason:      "metrics content type is not delimited protobuf",
		},
		{
			name:        "escaped names",
			contentType: "application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited; escaping=underscores",
			body:        func() []byte { return nil },
			reason:      "metrics names are escaped",
		},
		{
			name:        "other protobuf encoding",
			contentType: "application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=text",
			body:        func() []byte { return nil },
			reason:      "metrics content type is not delimited protobuf",
		},
		{
			name:        "truncated body",
			reason:      "metrics response could not be read or decoded",
			contentType: protoContentType,
			body: func() []byte {
				var b strings.Builder
				enc := expfmt.NewEncoder(&b, expfmt.NewFormat(expfmt.TypeProtoDelim))
				_ = enc.Encode(testFamilies()[0])
				s := b.String()
				return []byte(s[:len(s)-3])
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = w.Write(tt.body())
			})
			_, err := newClient(t, srv.URL).Session().Metrics(context.Background())
			pe := requireKind(t, err, pushgateway.RequestMetrics, pushgateway.KindInvalid)
			if pe.Reason != tt.reason {
				t.Errorf("got reason %q, want %q", pe.Reason, tt.reason)
			}
		})
	}
}

func TestReady(t *testing.T) {
	status := http.StatusOK
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("Pushgateway is Ready.\n"))
	})
	s := newClient(t, srv.URL).Session()

	if err := s.Ready(context.Background()); err != nil {
		t.Errorf("200: got %v", err)
	}
	status = http.StatusServiceUnavailable
	err := s.Ready(context.Background())
	requireKind(t, err, pushgateway.RequestReady, pushgateway.KindStatus)
}

// An error answer can quote pushed data, so its body is not read.
func TestStatusErrorOmitsBody(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`collected metric "pushed_name" was collected before with the same name and label values`))
	})
	_, err := newClient(t, srv.URL).Session().Metrics(context.Background())
	pe := requireKind(t, err, pushgateway.RequestMetrics, pushgateway.KindStatus)
	msg := pe.Error()
	if !strings.Contains(msg, "500 Internal Server Error") {
		t.Errorf("error %q lacks the status", msg)
	}
	if strings.Contains(msg, "pushed_name") {
		t.Errorf("error %q quotes the response body", msg)
	}
}

func TestUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	_, err := newClient(t, url).Session().QueryAPI(context.Background())
	requireKind(t, err, pushgateway.RequestQueryAPI, pushgateway.KindUnreachable)
}

// waitForClient blocks until the client gives up on the request.
func waitForClient(r *http.Request) { <-r.Context().Done() }

func TestTimeout(t *testing.T) {
	t.Run("before headers", func(t *testing.T) {
		srv := serve(t, func(_ http.ResponseWriter, r *http.Request) { waitForClient(r) })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := newClient(t, srv.URL).Session().QueryAPI(ctx)
		requireKind(t, err, pushgateway.RequestQueryAPI, pushgateway.KindTimeout)
	})

	t.Run("while reading the body", func(t *testing.T) {
		srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", protoContentType)
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			waitForClient(r)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := newClient(t, srv.URL).Session().Metrics(ctx)
		requireKind(t, err, pushgateway.RequestMetrics, pushgateway.KindTimeout)
	})
}

func TestCanceled(t *testing.T) {
	srv := serve(t, func(_ http.ResponseWriter, r *http.Request) { waitForClient(r) })

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := newClient(t, srv.URL).Session().Metrics(ctx)
	requireKind(t, err, pushgateway.RequestMetrics, pushgateway.KindCanceled)
}

// headerTransport marks each request with the name of the HTTP client that
// sent it.
type headerTransport struct{ name string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Client", h.name)
	return http.DefaultTransport.RoundTrip(r)
}

func TestSessionKeepsItsHTTPClient(t *testing.T) {
	var last atomic.Value
	srv := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		last.Store(r.Header.Get("X-Client"))
	})
	oldClient := &http.Client{Transport: headerTransport{"old"}}
	c, err := pushgateway.New(srv.URL, "", "/metrics", oldClient)
	if err != nil {
		t.Fatal(err)
	}

	before := c.Session()
	if got := c.SetHTTPClient(&http.Client{Transport: headerTransport{"new"}}); got != oldClient {
		t.Error("SetHTTPClient did not return the previous client")
	}
	after := c.Session()

	_ = before.Ready(context.Background())
	if got := last.Load(); got != "old" {
		t.Errorf("session started before the swap used client %v, want old", got)
	}
	_ = after.Ready(context.Background())
	if got := last.Load(); got != "new" {
		t.Errorf("session started after the swap used client %v, want new", got)
	}
}
