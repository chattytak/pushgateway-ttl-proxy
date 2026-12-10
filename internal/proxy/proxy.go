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

// Package proxy serves the proxy's HTTP endpoints and runs each scrape.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/pushgateway"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/selfmetrics"
)

// Fixed paths under the route prefix.
const (
	HealthyPath      = "/-/healthy"
	ReadyPath        = "/-/ready"
	SelfMetricsPath  = "/proxy/metrics"
	readOnlyResponse = "The proxy is read-only and serves GET only. Push to Pushgateway directly.\n"
)

// Config holds what the proxy needs. All fields are required except Now.
type Config struct {
	// RoutePrefix and TelemetryPath are the proxy's --web.route-prefix and
	// --web.telemetry-path.
	RoutePrefix   string
	TelemetryPath string
	TTL           expiry.TTLFunc
	Upstream      *pushgateway.Client
	// Timeout bounds all upstream requests of one scrape, and the readiness
	// check.
	Timeout time.Duration
	Metrics *selfmetrics.Metrics
	Logger  *slog.Logger
	// Now returns the current time. It defaults to time.Now.
	Now func() time.Time
}

// Paths returns the proxied metrics path and the fixed paths under the route
// prefix, in the order metrics, healthy, ready, self metrics.
func Paths(routePrefix, telemetryPath string) []string {
	prefix := pushgateway.RoutePrefix(routePrefix)
	return []string{
		path.Join(prefix, telemetryPath),
		prefix + HealthyPath,
		prefix + ReadyPath,
		prefix + SelfMetricsPath,
	}
}

type proxy struct {
	cfg         Config
	routes      map[string]http.HandlerFunc
	selfHandler http.Handler
	errorLog    promhttp.Logger
}

// New returns the handler for all of the proxy's endpoints.
func New(cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	p := &proxy{
		cfg:      cfg,
		errorLog: responseErrorLog{logger: cfg.Logger},
	}
	p.selfHandler = promhttp.HandlerFor(cfg.Metrics.Gatherer(), promhttp.HandlerOpts{ErrorLog: p.errorLog})
	paths := Paths(cfg.RoutePrefix, cfg.TelemetryPath)
	p.routes = map[string]http.HandlerFunc{
		paths[0]: p.scrape,
		paths[1]: p.healthy,
		paths[2]: p.ready,
		paths[3]: p.selfHandler.ServeHTTP,
	}
	return p
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, readOnlyResponse, http.StatusMethodNotAllowed)
		return
	}
	h, ok := p.routes[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (p *proxy) healthy(w http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprintln(w, "Healthy.")
}

func (p *proxy) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), p.cfg.Timeout)
	defer cancel()

	start := time.Now()
	err := p.cfg.Upstream.Session().Ready(ctx)
	p.observe(pushgateway.RequestReady, start, err)
	if err != nil {
		p.logUpstreamError(err)
		http.Error(w, "Pushgateway is not ready.", http.StatusServiceUnavailable)
		return
	}
	_, _ = fmt.Fprintln(w, "Ready.")
}

// scrape runs the steps of one scrape in order. It writes nothing until both
// upstream reads and the filtering are done, so every upstream failure is
// reflected in the status code.
func (p *proxy) scrape(w http.ResponseWriter, r *http.Request) {
	now := p.cfg.Now()
	begin := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), p.cfg.Timeout)
	defer cancel()
	session := p.cfg.Upstream.Session()

	start := time.Now()
	groups, err := session.QueryAPI(ctx)
	p.observe(pushgateway.RequestQueryAPI, start, err)
	if err != nil {
		p.fail(w, err)
		return
	}
	set, expiredFamilies := expiry.Expired(groups, now, p.cfg.TTL)
	p.cfg.Metrics.SetExpired(expiredFamilies, len(set))

	start = time.Now()
	families, err := session.Metrics(ctx)
	p.observe(pushgateway.RequestMetrics, start, err)
	if err != nil {
		p.fail(w, err)
		return
	}
	families = expiry.Filter(families, set)

	p.cfg.Logger.Debug("scrape served",
		"expired_families", expiredFamilies,
		"expired_metrics", len(set),
		"families", len(families),
		"duration", time.Since(begin),
	)
	gatherer := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) { return families, nil })
	promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{ErrorLog: p.errorLog}).ServeHTTP(w, r)
}

// fail answers a failed scrape with a fixed message. Details go to the log.
func (p *proxy) fail(w http.ResponseWriter, err error) {
	p.logUpstreamError(err)
	var pe *pushgateway.Error
	if !errors.As(err, &pe) {
		http.Error(w, "upstream read failed", http.StatusBadGateway)
		return
	}
	switch pe.Kind {
	case pushgateway.KindCanceled:
		// The scraper has gone, so nobody reads the response.
		return
	case pushgateway.KindTimeout:
		http.Error(w, fmt.Sprintf("upstream %s read timed out", readName(pe.Request)), http.StatusGatewayTimeout)
	default:
		http.Error(w, fmt.Sprintf("upstream %s read failed", readName(pe.Request)), http.StatusBadGateway)
	}
}

func readName(r pushgateway.Request) string {
	switch r {
	case pushgateway.RequestQueryAPI:
		return "query API"
	case pushgateway.RequestMetrics:
		return "metrics"
	default:
		return string(r)
	}
}

// logUpstreamError logs a failed upstream request. Data that pushers control
// is logged only at debug, as described in the design document's threat
// model.
func (p *proxy) logUpstreamError(err error) {
	var pe *pushgateway.Error
	if !errors.As(err, &pe) {
		p.cfg.Logger.Warn("upstream request failed")
		p.cfg.Logger.Debug("upstream request failed", "err", err)
		return
	}
	switch pe.Kind {
	case pushgateway.KindCanceled:
		p.cfg.Logger.Debug("upstream request canceled", "err", err)
	case pushgateway.KindInvalid:
		// The error can quote data from the response.
		p.cfg.Logger.Warn("upstream request failed",
			"request", string(pe.Request), "kind", pe.Kind.String(), "reason", pe.Reason)
		p.cfg.Logger.Debug("upstream request failed",
			"request", string(pe.Request), "kind", pe.Kind.String(), "reason", pe.Reason, "err", err)
	default:
		// Connection errors, timeouts and status lines quote no data from
		// the response.
		p.cfg.Logger.Warn("upstream request failed", "err", err)
	}
}

// responseErrorLog receives the errors that the client library's handler
// reports while it writes a metrics response. Such a failure, often the
// scraper going away, is logged at warn. What the handler hands over can
// quote pushed data, so that is logged only at debug.
type responseErrorLog struct {
	logger *slog.Logger
}

func (l responseErrorLog) Println(v ...any) {
	l.logger.Warn("failed to write a metrics response")
	l.logger.Debug("failed to write a metrics response", "detail", strings.TrimSuffix(fmt.Sprintln(v...), "\n"))
}

func (p *proxy) observe(request pushgateway.Request, start time.Time, err error) {
	result := selfmetrics.ResultSuccess
	var pe *pushgateway.Error
	switch {
	case err == nil:
	case errors.As(err, &pe) && pe.Kind == pushgateway.KindTimeout:
		result = selfmetrics.ResultTimeout
	default:
		result = selfmetrics.ResultError
	}
	p.cfg.Metrics.ObserveUpstream(string(request), result, time.Since(start))
}
