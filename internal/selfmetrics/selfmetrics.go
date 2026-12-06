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

// Package selfmetrics holds the proxy's own metrics in their own registry,
// separate from the metrics it proxies.
package selfmetrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
)

const namespace = "pushgateway_ttl_proxy"

// The values of the result label.
const (
	ResultSuccess = "success"
	ResultError   = "error"
	ResultTimeout = "timeout"
)

// Requests are the values of the request label, one per upstream request.
var Requests = []string{"query_api", "metrics", "ready"}

// Metrics are the proxy's own metrics.
type Metrics struct {
	registry        *prometheus.Registry
	requests        *prometheus.CounterVec
	durations       *prometheus.HistogramVec
	expiredFamilies prometheus.Gauge
	expiredMetrics  prometheus.Gauge
}

// New returns the proxy's metrics in a new registry, together with the build
// information and the standard Go and process metrics.
func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "upstream_requests_total",
			Help:      "Requests to Pushgateway by request and result.",
		}, []string{"request", "result"}),
		durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "upstream_request_duration_seconds",
			Help:      "Duration of requests to Pushgateway by request and result, including reading and decoding the response.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"request", "result"}),
		expiredFamilies: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "last_scrape_expired_families",
			Help:      "Families, counted per push group, that were expired in the most recent scrape that read the query API.",
		}),
		expiredMetrics: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "last_scrape_expired_metrics",
			Help:      "Metrics, one per label set so that a histogram or summary counts once, that were expired in the most recent scrape that read the query API.",
		}),
	}
	m.registry.MustRegister(
		versioncollector.NewCollector(namespace),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests,
		m.durations,
		m.expiredFamilies,
		m.expiredMetrics,
	)
	for _, request := range Requests {
		for _, result := range []string{ResultSuccess, ResultError, ResultTimeout} {
			m.requests.WithLabelValues(request, result)
			m.durations.WithLabelValues(request, result)
		}
	}
	return m
}

// Gatherer returns the registry holding the proxy's metrics.
func (m *Metrics) Gatherer() prometheus.Gatherer { return m.registry }

// ObserveUpstream records one upstream request.
func (m *Metrics) ObserveUpstream(request, result string, duration time.Duration) {
	m.requests.WithLabelValues(request, result).Inc()
	m.durations.WithLabelValues(request, result).Observe(duration.Seconds())
}

// SetExpired records the numbers of families and metrics expired in a scrape.
func (m *Metrics) SetExpired(families, metrics int) {
	m.expiredFamilies.Set(float64(families))
	m.expiredMetrics.Set(float64(metrics))
}
