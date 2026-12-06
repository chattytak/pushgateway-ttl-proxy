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

//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
)

// shortTTL is short enough to wait past in a test. Tests that need expired
// data wait expireWait, well past it, and do not depend on exact timing.
const (
	shortTTL   = 2 * time.Second
	expireWait = 4 * time.Second
)

// Accept headers as Prometheus builds them in acceptHeader
// (https://github.com/prometheus/prometheus/blob/e2e28ad/scrape/scrape.go#L794-L810)
// from DefaultScrapeProtocols and DefaultProtoFirstScrapeProtocols
// (https://github.com/prometheus/prometheus/blob/e2e28ad/config/config.go#L586-L625),
// with UTF-8 names allowed.
var acceptHeaders = map[string]string{
	"default": "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.7," +
		"application/openmetrics-text;version=0.0.1;q=0.6," +
		"text/plain;version=1.0.0;escaping=allow-utf-8;q=0.5," +
		"text/plain;version=0.0.4;q=0.4,*/*;q=0.3",
	"proto first": "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.7," +
		"application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.6," +
		"application/openmetrics-text;version=0.0.1;q=0.5," +
		"text/plain;version=1.0.0;escaping=allow-utf-8;q=0.4," +
		"text/plain;version=0.0.4;q=0.3,*/*;q=0.2",
	"text 0.0.4 only": "text/plain;version=0.0.4;q=0.7,*/*;q=0.6",
	"no header":       "",
}

// Accept-Encoding values that Prometheus sends.
var acceptEncodings = []string{"gzip", "zstd,gzip", "identity"}

func nativeHistogram(name string) *dto.MetricFamily {
	return &dto.MetricFamily{
		Name: new(name),
		Help: new("A native histogram."),
		Type: dto.MetricType_HISTOGRAM.Enum(),
		Metric: []*dto.Metric{{
			Histogram: &dto.Histogram{
				SampleCount:   proto.Uint64(4),
				SampleSum:     new(3.5),
				Schema:        proto.Int32(0),
				ZeroThreshold: new(1e-128),
				ZeroCount:     proto.Uint64(1),
				PositiveSpan:  []*dto.BucketSpan{{Offset: proto.Int32(0), Length: proto.Uint32(2)}},
				PositiveDelta: []int64{1, 1},
				Bucket: []*dto.Bucket{
					{UpperBound: new(1.0), CumulativeCount: proto.Uint64(2)},
					{UpperBound: new(5.0), CumulativeCount: proto.Uint64(4)},
				},
			},
		}},
	}
}

// TestFreshDataMatchesDirectScrapes compares direct and proxied scrapes with
// every series fresh. Pushed data must be identical. Differences in format,
// escaping or encoding are reported only.
func TestFreshDataMatchesDirectScrapes(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl=1h")

	pg.push(t, http.MethodPut, "/metrics/job/render/instance/a", `
# TYPE render_files gauge
# HELP render_files Files.
render_files{region="jp"} 42
render_files{region="us"} 7
# TYPE render_runs_total counter
render_runs_total 3
# TYPE render_duration_seconds summary
render_duration_seconds{quantile="0.5"} 1.5
render_duration_seconds_sum 9
render_duration_seconds_count 4
# TYPE render_size_bytes histogram
render_size_bytes_bucket{le="100"} 1
render_size_bytes_bucket{le="+Inf"} 2
render_size_bytes_sum 150
render_size_bytes_count 2
# TYPE render_untyped untyped
render_untyped 1
`)
	pg.pushProto(t, http.MethodPut, "/metrics/job/render/instance/b", nativeHistogram("render_native_seconds"))
	pushed := []string{
		"render_files", "render_runs_total", "render_duration_seconds", "render_size_bytes",
		"render_untyped", "render_native_seconds", "push_time_seconds", "push_failure_time_seconds",
	}

	for acceptName, accept := range acceptHeaders {
		for _, encoding := range acceptEncodings {
			t.Run(acceptName+"/"+encoding, func(t *testing.T) {
				direct := scrape(t, pg.url+"/metrics", accept, encoding)
				proxied := scrape(t, p.url+"/metrics", accept, encoding)
				if direct.status != http.StatusOK || proxied.status != http.StatusOK {
					t.Fatalf("status direct %d, proxied %d: %s", direct.status, proxied.status, proxied.body)
				}
				if direct.contentType != proxied.contentType {
					reportRenderingDifference(t, "Accept %q: Content-Type %q direct, %q proxied", accept, direct.contentType, proxied.contentType)
				}
				if direct.contentEncoding != proxied.contentEncoding {
					reportRenderingDifference(t, "Accept-Encoding %q: Content-Encoding %q direct, %q proxied", encoding, direct.contentEncoding, proxied.contentEncoding)
				}
				for _, name := range pushed {
					d, dok := direct.families[name]
					pr, pok := proxied.families[name]
					if dok != pok {
						t.Errorf("%s: present directly %v, through the proxy %v", name, dok, pok)
						continue
					}
					if dok && !proto.Equal(normalized(d), normalized(pr)) {
						t.Errorf("%s differs:\ndirect  %v\nproxied %v", name, d, pr)
					}
				}
				for name := range proxied.families {
					if strings.HasPrefix(name, "pushgateway_ttl_proxy_") {
						t.Errorf("the proxy's own metric %s is in the proxied metrics", name)
					}
				}
			})
		}
	}

	self := scrape(t, p.url+"/proxy/metrics", "", "")
	if _, ok := self.families["pushgateway_ttl_proxy_build_info"]; !ok {
		t.Error("the proxy's own metrics lack build_info")
	}
	for _, name := range pushed {
		if _, ok := self.families[name]; ok {
			t.Errorf("pushed family %s is in the proxy's own metrics", name)
		}
	}
}

// expiryCase pushes, waits until the first writes have expired, pushes
// again, and checks which samples the proxy still serves.
type expiryCase struct {
	name   string
	before func(t *testing.T, pg *pushgateway)
	after  func(t *testing.T, pg *pushgateway)
	check  func(t *testing.T, proxied, direct map[string]*dto.MetricFamily)
}

func TestExpiry(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl="+shortTTL.String())

	cases := []expiryCase{
		{
			name: "partial POST refreshes only the posted family",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/partial", "partial_files 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/partial", "partial_duration_seconds 2\n")
			},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, proxied, "partial_files", lbl("job", "partial"), false)
				want(t, direct, "partial_files", lbl("job", "partial"), true)
				want(t, proxied, "partial_duration_seconds", lbl("job", "partial"), true)
				want(t, proxied, "push_time_seconds", lbl("job", "partial"), true)
			},
		},
		{
			name: "same-value push refreshes",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/samevalue", "samevalue_files 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/samevalue", "samevalue_files 1\n")
			},
			check: func(t *testing.T, proxied, _ map[string]*dto.MetricFamily) {
				want(t, proxied, "samevalue_files", lbl("job", "samevalue"), true)
			},
		},
		{
			name: "empty POST refreshes nothing",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/emptypost", "emptypost_files 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/emptypost", "")
			},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, proxied, "emptypost_files", lbl("job", "emptypost"), false)
				want(t, direct, "emptypost_files", lbl("job", "emptypost"), true)
				want(t, proxied, "push_time_seconds", lbl("job", "emptypost"), true)
			},
		},
		{
			name: "PUT replaces the group",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/put", "put_old 1\nput_kept 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPut, "/metrics/job/put", "put_kept 2\n")
			},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, direct, "put_old", lbl("job", "put"), false)
				want(t, proxied, "put_old", lbl("job", "put"), false)
				want(t, proxied, "put_kept", lbl("job", "put", "instance", ""), true)
			},
		},
		{
			name: "same family in two groups",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/twogroups/instance/cp-1", "twogroups_files 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/twogroups/instance/cp-2", "twogroups_files 2\n")
			},
			check: func(t *testing.T, proxied, _ map[string]*dto.MetricFamily) {
				want(t, proxied, "twogroups_files", lbl("job", "twogroups", "instance", "cp-1"), false)
				want(t, proxied, "twogroups_files", lbl("job", "twogroups", "instance", "cp-2"), true)
			},
		},
		{
			name: "overlapping group labels",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/overlap", "overlap_files{region=\"jp\"} 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/overlap/region/us", "overlap_files 2\n")
			},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, direct, "overlap_files", lbl("job", "overlap", "region", "jp"), true)
				want(t, proxied, "overlap_files", lbl("job", "overlap", "region", "jp"), false)
				want(t, proxied, "overlap_files", lbl("job", "overlap", "region", "us"), true)
			},
		},
		{
			name: "body labels overwritten by the grouping key",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/overwrite/instance/i", "overwrite_files{job=\"other\",instance=\"z\"} 1\n")
				pg.push(t, http.MethodPost, "/metrics/job/overwrite/instance/j", "overwrite_files{job=\"other\",instance=\"z\"} 1\n")
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/overwrite/instance/j", "overwrite_files{job=\"other\",instance=\"z\"} 2\n")
			},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, direct, "overwrite_files", lbl("job", "overwrite", "instance", "i"), true)
				want(t, proxied, "overwrite_files", lbl("job", "overwrite", "instance", "i"), false)
				want(t, proxied, "overwrite_files", lbl("job", "overwrite", "instance", "j"), true)
				want(t, proxied, "overwrite_files", lbl("job", "other"), false)
			},
		},
		{
			name: "added empty instance label",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/noinstance", "noinstance_files 1\n")
			},
			after: func(*testing.T, *pushgateway) {},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, direct, "noinstance_files", lbl("job", "noinstance", "instance", ""), true)
				want(t, proxied, "noinstance_files", lbl("job", "noinstance"), false)
			},
		},
		{
			name: "name shared with Pushgateway's own metrics",
			before: func(t *testing.T, pg *pushgateway) {
				pg.push(t, http.MethodPost, "/metrics/job/sharedname", "# TYPE go_goroutines gauge\ngo_goroutines 5\n")
			},
			after: func(*testing.T, *pushgateway) {},
			check: func(t *testing.T, proxied, direct map[string]*dto.MetricFamily) {
				want(t, direct, "go_goroutines", lbl("job", "sharedname"), true)
				want(t, proxied, "go_goroutines", lbl("job", "sharedname"), false)
				if f := proxied["go_goroutines"]; f == nil || !hasUnlabeled(f) {
					t.Error("Pushgateway's own go_goroutines is missing")
				}
			},
		},
		{
			name: "histograms expire as a whole",
			before: func(t *testing.T, pg *pushgateway) {
				pg.pushProto(t, http.MethodPost, "/metrics/job/histogram/instance/old", nativeHistogram("histogram_seconds"))
			},
			after: func(t *testing.T, pg *pushgateway) {
				pg.pushProto(t, http.MethodPost, "/metrics/job/histogram/instance/new", nativeHistogram("histogram_seconds"))
			},
			check: func(t *testing.T, proxied, _ map[string]*dto.MetricFamily) {
				want(t, proxied, "histogram_seconds", lbl("job", "histogram", "instance", "old"), false)
				want(t, proxied, "histogram_seconds", lbl("job", "histogram", "instance", "new"), true)
			},
		},
	}

	for _, c := range cases {
		c.before(t, pg)
	}
	time.Sleep(expireWait)
	for _, c := range cases {
		c.after(t, pg)
	}

	accept := acceptHeaders["proto first"]
	proxied := scrape(t, p.url+"/metrics", accept, "gzip")
	direct := scrape(t, pg.url+"/metrics", accept, "gzip")
	if proxied.status != http.StatusOK {
		t.Fatalf("proxied scrape: status %d: %s", proxied.status, proxied.body)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.check(t, proxied.families, direct.families) })
	}
}

func lbl(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func want(t *testing.T, families map[string]*dto.MetricFamily, name string, labels map[string]string, present bool) {
	t.Helper()
	if got := hasSample(families, name, labels); got != present {
		t.Errorf("%s%v: present %v, want %v", name, labels, got, present)
	}
}

func hasUnlabeled(f *dto.MetricFamily) bool {
	for _, m := range f.GetMetric() {
		if len(m.GetLabel()) == 0 {
			return true
		}
	}
	return false
}

func TestConcurrentPushes(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl=1h")

	const pushers, pushes = 8, 20
	var wg sync.WaitGroup
	done := make(chan struct{})
	for i := range pushers {
		wg.Go(func() {
			for j := range pushes {
				pg.push(t, http.MethodPost, fmt.Sprintf("/metrics/job/concurrent/instance/%d", i), fmt.Sprintf("concurrent_value %d\n", j))
			}
		})
	}
	scrapes := 0
	go func() { wg.Wait(); close(done) }()
loop:
	for {
		select {
		case <-done:
			break loop
		default:
		}
		if r := scrape(t, p.url+"/metrics", "", ""); r.status != http.StatusOK {
			t.Fatalf("scrape during pushes: status %d: %s", r.status, r.body)
		}
		scrapes++
	}
	final := scrape(t, p.url+"/metrics", "", "")
	for i := range pushers {
		want(t, final.families, "concurrent_value", lbl("job", "concurrent", "instance", fmt.Sprint(i)), true)
	}
	t.Logf("%d scrapes during %d pushes", scrapes, pushers*pushes)
}

func TestEndpoints(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl=1h")

	req, _ := http.NewRequest(http.MethodPost, p.url+"/metrics/job/viaproxy", strings.NewReader("viaproxy 1\n"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
		t.Errorf("POST through the proxy: status %d, Allow %q", resp.StatusCode, resp.Header.Get("Allow"))
	}
	if direct := scrape(t, pg.url+"/metrics", "", ""); hasSample(direct.families, "viaproxy", lbl("job", "viaproxy")) {
		t.Error("a push through the proxy reached Pushgateway")
	}
	for _, path := range []string{"/api/v1/metrics", "/api/v1/status", "/status", "/metrics/job/a", "/debug/pprof/"} {
		if status, _ := get(t, p.url+path); status != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", path, status)
		}
	}
	if status, _ := get(t, p.url+"/-/ready"); status != http.StatusOK {
		t.Errorf("ready: status %d, want 200", status)
	}
}

func TestUpstreamFailures(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl=1h", "--pushgateway.timeout=1s")
	pg.push(t, http.MethodPost, "/metrics/job/failures", "failures_files 1\n")

	docker(t, "pause", pg.id)
	start := time.Now()
	r := scrape(t, p.url+"/metrics", "", "")
	if r.status != http.StatusGatewayTimeout {
		t.Errorf("paused Pushgateway: status %d, want 504", r.status)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the timed-out scrape took %v", elapsed)
	}
	if status, _ := get(t, p.url+"/-/ready"); status != http.StatusServiceUnavailable {
		t.Errorf("ready with a paused Pushgateway: status %d, want 503", status)
	}
	docker(t, "unpause", pg.id)
	if r := scrape(t, p.url+"/metrics", "", ""); r.status != http.StatusOK {
		t.Errorf("after unpause: status %d, want 200", r.status)
	}

	docker(t, "stop", pg.id)
	r = scrape(t, p.url+"/metrics", "", "")
	if r.status != http.StatusBadGateway {
		t.Errorf("stopped Pushgateway: status %d, want 502", r.status)
	}
	host := strings.TrimPrefix(pg.url, "http://")
	if strings.Contains(r.body, host) || strings.Contains(r.body, "connection refused") {
		t.Errorf("error body carries upstream details: %q", r.body)
	}
	if status, _ := get(t, p.url+"/-/ready"); status != http.StatusServiceUnavailable {
		t.Errorf("ready with a stopped Pushgateway: status %d, want 503", status)
	}
	if status, _ := get(t, p.url+"/-/healthy"); status != http.StatusOK {
		t.Errorf("healthy with a stopped Pushgateway: status %d, want 200", status)
	}
}

// A restart with a persistence file keeps each family's write time, so a
// restart neither refreshes nor loses freshness.
func TestPushgatewayRestartWithPersistence(t *testing.T) {
	dir := t.TempDir()
	// The image runs as nobody.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	pg := startPushgateway(t, []string{"-v", dir + ":/data"},
		"--persistence.file=/data/store", "--persistence.interval=1s")
	pg.push(t, http.MethodPost, "/metrics/job/restart", "restart_files 1\n")
	before := pg.writeTimes(t)
	time.Sleep(2 * time.Second) // Let Pushgateway write the persistence file.

	docker(t, "restart", pg.id)
	pg.refreshURL(t)
	pg.waitReady(t)
	after := pg.writeTimes(t)
	for k, v := range before {
		if after[k] != v {
			t.Errorf("time_stamp of %s changed across the restart: %s, then %s", k, v, after[k])
		}
	}

	// The host port can change across a restart, so start the proxies
	// against the restarted container.
	short := startProxy(t, pg, "--ttl="+shortTTL.String())
	long := startProxy(t, pg, "--ttl=1h")
	time.Sleep(expireWait)
	if r := scrape(t, short.url+"/metrics", "", ""); hasSample(r.families, "restart_files", lbl("job", "restart")) {
		t.Error("the restart refreshed an expired family")
	}
	if r := scrape(t, long.url+"/metrics", "", ""); !hasSample(r.families, "restart_files", lbl("job", "restart")) {
		t.Error("the restored family is missing with a long TTL")
	}
}
