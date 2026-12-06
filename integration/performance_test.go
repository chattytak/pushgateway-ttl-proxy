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
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// Store sizes in samples, as counted in the text format: each histogram
// series counts its buckets, sum and count.
var performanceSizes = []struct {
	samples    int
	represents string
}{
	{1_000, "typical batch-job use"},
	{15_000, "three control-plane nodes pushing scheduler, controller-manager and etcd metrics"},
	{100_000, "headroom of several times the control-plane case"},
}

const (
	performanceRuns = 11
	// scrapeLimit is Prometheus's default scrape timeout. A median proxied
	// scrape of the largest store slower than this fails the check.
	scrapeLimit = 10 * time.Second
)

// controlPlaneGroups are the push groups of three control-plane nodes.
var controlPlaneGroups = func() []string {
	var groups []string
	for _, node := range []string{"cp-1", "cp-2", "cp-3"} {
		for _, component := range []string{"kube-scheduler", "kube-controller-manager", "etcd"} {
			groups = append(groups, fmt.Sprintf("/metrics/job/%s/instance/%s", component, node))
		}
	}
	return groups
}()

// histogramBuckets resemble request latency buckets of control-plane
// components.
var histogramBuckets = []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"}

// controlPlaneBodies returns one text exposition body per group, together
// holding about the given number of samples. Most samples are histogram
// buckets, labeled like API request metrics, with some counters and gauges.
func controlPlaneBodies(samples int) []string {
	perGroup := samples / len(controlPlaneGroups)
	perHistogram := len(histogramBuckets) + 2
	verbs := []string{"GET", "LIST", "WATCH", "POST", "PUT", "PATCH", "DELETE"}

	bodies := make([]string, len(controlPlaneGroups))
	for g := range controlPlaneGroups {
		var b strings.Builder
		n := 0
		// A tenth of the samples are counters and gauges.
		b.WriteString("# TYPE component_requests_total counter\n")
		for i := 0; n < perGroup/10; i++ {
			fmt.Fprintf(&b, "component_requests_total{resource=\"r%d\",code=\"200\"} %d\n", i, 1000+i)
			n++
		}
		b.WriteString("# TYPE component_queue_depth gauge\n")
		fmt.Fprintf(&b, "component_queue_depth 3\n")
		n++
		b.WriteString("# TYPE component_request_duration_seconds histogram\n")
		for i := 0; n+perHistogram <= perGroup; i++ {
			labels := fmt.Sprintf("verb=%q,resource=\"r%d\"", verbs[i%len(verbs)], i)
			for j, le := range histogramBuckets {
				fmt.Fprintf(&b, "component_request_duration_seconds_bucket{%s,le=%q} %d\n", labels, le, 10*(j+1))
			}
			fmt.Fprintf(&b, "component_request_duration_seconds_sum{%s} %d.5\n", labels, i)
			fmt.Fprintf(&b, "component_request_duration_seconds_count{%s} %d\n", labels, 10*len(histogramBuckets))
			n += perHistogram
		}
		bodies[g] = b.String()
	}
	return bodies
}

// timeScrape returns the time to scrape url and read the whole body, with
// the headers Prometheus sends by default.
func timeScrape(t *testing.T, c *http.Client, url string) time.Duration {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", acceptHeaders["default"])
	req.Header.Set("Accept-Encoding", "gzip")
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	return elapsed
}

func median(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)/2]
}

// TestPerformance checks that the architecture stays usable: every scrape
// reads Pushgateway twice, decodes, filters and renders again. It reports
// medians and the relative overhead, and fails only if a proxied scrape of
// the largest store takes longer than Prometheus's default scrape timeout.
// It is not a promise to users.
func TestPerformance(t *testing.T) {
	pg := startPushgateway(t, nil)
	p := startProxy(t, pg, "--ttl=1h", "--pushgateway.timeout=60s")
	slow := &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{DisableCompression: true}}

	rows := []string{
		"| Samples | Generated | Represents | Direct median | Proxied median | Overhead |",
		"|---:|---:|---|---:|---:|---:|",
	}
	for i, size := range performanceSizes {
		generated := 0
		for g, body := range controlPlaneBodies(size.samples) {
			pg.push(t, http.MethodPut, controlPlaneGroups[g], body)
			for line := range strings.Lines(body) {
				if !strings.HasPrefix(line, "#") {
					generated++
				}
			}
		}
		// Warm up connections and caches.
		timeScrape(t, slow, pg.url+"/metrics")
		timeScrape(t, slow, p.url+"/metrics")

		var direct, proxied []time.Duration
		for range performanceRuns {
			direct = append(direct, timeScrape(t, slow, pg.url+"/metrics"))
			proxied = append(proxied, timeScrape(t, slow, p.url+"/metrics"))
		}
		d, pr := median(direct), median(proxied)
		overhead := float64(pr-d) / float64(d) * 100
		row := fmt.Sprintf("| %d | %d | %s | %v | %v | %+.0f%% |", size.samples, generated, size.represents,
			d.Round(100*time.Microsecond), pr.Round(100*time.Microsecond), overhead)
		rows = append(rows, row)
		t.Log(row)

		if i == len(performanceSizes)-1 && pr > scrapeLimit {
			t.Errorf("a proxied scrape of %d samples takes %v, longer than %v: the architecture needs review", size.samples, pr, scrapeLimit)
		}
	}
	writeSummary(t, fmt.Sprintf("### Scrape performance against %s\n\nMedians of %d runs. Overhead is relative to a direct scrape and is not checked.\n\n%s\n",
		image, performanceRuns, strings.Join(rows, "\n")))
}
