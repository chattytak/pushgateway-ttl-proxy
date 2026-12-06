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

// Command pushgateway-ttl-proxy is a read-only scrape proxy for Prometheus
// Pushgateway that omits metric families older than a configured TTL.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/promslog"
	promslogflag "github.com/prometheus/common/promslog/flag"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"
	webflag "github.com/prometheus/exporter-toolkit/web/kingpinflag"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/logging"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/proxy"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/pushgateway"
	"github.com/chattytak/pushgateway-ttl-proxy/internal/selfmetrics"
)

// readHeaderTimeout bounds how long a client may take to send request
// headers.
const readHeaderTimeout = 10 * time.Second

type options struct {
	ttl              string
	routePrefix      string
	telemetryPath    string
	upstreamURL      string
	upstreamPrefix   string
	upstreamTelPath  string
	upstreamTimeout  string
	upstreamHTTPFile string
}

// settings are the validated options.
type settings struct {
	ttl             time.Duration
	upstreamTimeout time.Duration
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	app := kingpin.New(
		filepath.Base(os.Args[0]),
		"A read-only scrape proxy for Prometheus Pushgateway that omits metric families older than a configured TTL.",
	).UsageWriter(os.Stdout)
	var opts options
	webConfig := webflag.AddFlags(app, ":10091")
	app.Flag("web.route-prefix", "Prefix for the proxy's endpoints, as in Pushgateway.").Default("").StringVar(&opts.routePrefix)
	app.Flag("web.telemetry-path", "Path under which to serve Pushgateway's metrics with expired samples omitted.").Default("/metrics").StringVar(&opts.telemetryPath)
	app.Flag("ttl", "Time after the last write of a family to a group at which its samples are omitted, in Go duration syntax such as 90s or 1h30m. 0 disables expiry.").Required().StringVar(&opts.ttl)
	app.Flag("pushgateway.url", "Pushgateway's URL with scheme, host and port only, such as http://localhost:9091.").Required().StringVar(&opts.upstreamURL)
	app.Flag("pushgateway.route-prefix", "Pushgateway's --web.route-prefix in effect.").Default("").StringVar(&opts.upstreamPrefix)
	app.Flag("pushgateway.telemetry-path", "Pushgateway's --web.telemetry-path.").Default("/metrics").StringVar(&opts.upstreamTelPath)
	app.Flag("pushgateway.timeout", "Time limit for all requests to Pushgateway of one scrape, in Go duration syntax.").Default("10s").StringVar(&opts.upstreamTimeout)
	app.Flag("pushgateway.http-config-file", "Path to a file in the format of Prometheus's http_config for requests to Pushgateway. Reread on SIGHUP.").Default("").StringVar(&opts.upstreamHTTPFile)
	logConfig := promslog.Config{Style: promslog.GoKitStyle}
	promslogflag.AddFlags(app, &logConfig)
	app.Version(version.Print("pushgateway-ttl-proxy"))
	app.HelpFlag.Short('h')
	if _, err := app.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "%s: error: %v\n", app.Name, err)
		return 2
	}

	// Every log record, including those of libraries and of the standard
	// log package, goes through one handler that bounds its length.
	logger := slog.New(logging.NewHandler(promslog.New(&logConfig).Handler()))
	slog.SetDefault(logger)
	s, err := validate(opts)
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		return 1
	}
	httpClient, err := newHTTPClient(opts.upstreamHTTPFile)
	if err != nil {
		logger.Error("invalid HTTP client configuration", "file", opts.upstreamHTTPFile, "err", err)
		return 1
	}
	upstream, err := pushgateway.New(opts.upstreamURL, opts.upstreamPrefix, opts.upstreamTelPath, httpClient)
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		return 1
	}

	logger.Info("starting pushgateway-ttl-proxy", "version", version.Info())
	logger.Info("build context", "build_context", version.BuildContext())
	logger.Info("configuration",
		"ttl", s.ttl,
		"web.route-prefix", opts.routePrefix,
		"web.telemetry-path", opts.telemetryPath,
		"pushgateway.url", opts.upstreamURL,
		"pushgateway.route-prefix", opts.upstreamPrefix,
		"pushgateway.telemetry-path", opts.upstreamTelPath,
		"pushgateway.timeout", s.upstreamTimeout,
		"pushgateway.http-config-file", opts.upstreamHTTPFile,
	)

	server := &http.Server{
		Handler: proxy.New(proxy.Config{
			RoutePrefix:   opts.routePrefix,
			TelemetryPath: opts.telemetryPath,
			TTL:           expiry.ConstantTTL(s.ttl),
			Upstream:      upstream,
			Timeout:       s.upstreamTimeout,
			Metrics:       selfmetrics.New(),
			Logger:        logger,
		}),
		ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		handleSignals(signals, server, upstream, opts.upstreamHTTPFile, s.upstreamTimeout, logger)
	}()

	err = web.ListenAndServe(server, webConfig, logger)
	if !errors.Is(err, http.ErrServerClosed) {
		logger.Error("failed to serve", "err", err)
		return 1
	}
	<-stopped
	return 0
}

// validate checks the options that the flag parser does not.
func validate(opts options) (settings, error) {
	var s settings
	var err error
	if s.ttl, err = parseTTL(opts.ttl); err != nil {
		return s, err
	}
	if s.upstreamTimeout, err = time.ParseDuration(opts.upstreamTimeout); err != nil {
		return s, fmt.Errorf("--pushgateway.timeout: %w", err)
	}
	if s.upstreamTimeout <= 0 {
		return s, fmt.Errorf("--pushgateway.timeout: %s is not positive", opts.upstreamTimeout)
	}
	if !strings.HasPrefix(opts.telemetryPath, "/") {
		return s, fmt.Errorf("--web.telemetry-path %q: must start with /", opts.telemetryPath)
	}
	paths := proxy.Paths(opts.routePrefix, opts.telemetryPath)
	for _, fixed := range paths[1:] {
		if paths[0] == fixed {
			return s, fmt.Errorf("--web.telemetry-path %q: conflicts with %s", opts.telemetryPath, fixed)
		}
	}
	return s, nil
}

// parseTTL parses --ttl with Go duration syntax. "0" disables expiry. A
// number without a unit, other than 0, and a negative duration are rejected.
func parseTTL(value string) (time.Duration, error) {
	ttl, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("--ttl: %w", err)
	}
	if ttl < 0 {
		return 0, fmt.Errorf("--ttl: %s is negative", value)
	}
	return ttl, nil
}

// newHTTPClient builds the client for requests to Pushgateway from the file
// in the format of Prometheus's http_config, or from that format's defaults
// when no file is given.
func newHTTPClient(file string) (*http.Client, error) {
	cfg := config.DefaultHTTPClientConfig
	if file != "" {
		loaded, _, err := config.LoadHTTPConfigFile(file)
		if err != nil {
			return nil, err
		}
		cfg = *loaded
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return config.NewClientFromConfig(cfg, "pushgateway")
}

// handleSignals reloads the HTTP client configuration on SIGHUP and shuts
// the server down on SIGTERM or SIGINT.
func handleSignals(signals <-chan os.Signal, server *http.Server, upstream *pushgateway.Client, httpConfigFile string, timeout time.Duration, logger *slog.Logger) {
	for sig := range signals {
		if sig == syscall.SIGHUP {
			reload(upstream, httpConfigFile, logger)
			continue
		}
		logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := server.Shutdown(ctx)
		cancel()
		if err != nil {
			logger.Warn("scrapes still in progress at the shutdown deadline; closing their connections", "err", err)
			_ = server.Close()
		}
		return
	}
}

func reload(upstream *pushgateway.Client, file string, logger *slog.Logger) {
	if file == "" {
		logger.Info("SIGHUP received; no HTTP client configuration file to reload")
		return
	}
	httpClient, err := newHTTPClient(file)
	if err != nil {
		logger.Error("failed to reload the HTTP client configuration; keeping the previous one", "file", file, "err", err)
		return
	}
	upstream.SetHTTPClient(httpClient).CloseIdleConnections()
	logger.Info("reloaded the HTTP client configuration", "file", file)
}
