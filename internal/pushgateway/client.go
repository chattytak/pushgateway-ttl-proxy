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

// Package pushgateway reads from Pushgateway: the query API, the metrics
// endpoint and the readiness endpoint.
//
// Every request uses a fixed path and fixed headers. Nothing from the
// proxy's own clients is passed upstream.
package pushgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"

	"github.com/prometheus/common/version"
)

// Request names an upstream request. The values are used as the request
// label of the proxy's own metrics.
type Request string

// The upstream requests.
const (
	RequestQueryAPI Request = "query_api"
	RequestMetrics  Request = "metrics"
	RequestReady    Request = "ready"
)

// Kind classifies an upstream failure.
type Kind int

// The kinds of upstream failure.
const (
	// KindUnreachable means that no response was received.
	KindUnreachable Kind = iota + 1
	// KindStatus means that the response status was not 200.
	KindStatus
	// KindInvalid means that the response body could not be read or decoded,
	// or failed validation.
	KindInvalid
	// KindTimeout means that the request's context deadline expired.
	KindTimeout
	// KindCanceled means that the request's context was canceled, for
	// example because the scraper disconnected.
	KindCanceled
)

func (k Kind) String() string {
	switch k {
	case KindUnreachable:
		return "unreachable"
	case KindStatus:
		return "unexpected status"
	case KindInvalid:
		return "invalid response"
	case KindTimeout:
		return "timeout"
	case KindCanceled:
		return "canceled"
	default:
		return fmt.Sprintf("kind %d", int(k))
	}
}

// Error is an upstream failure. Its message includes upstream details and is
// meant for logs, not for responses to scrapers.
//
// For an invalid response, Reason says what was wrong in words fixed in the
// code, while Err can quote data from the response, which pushers control.
type Error struct {
	Request Request
	Kind    Kind
	Reason  string
	Err     error
}

func (e *Error) Error() string {
	return fmt.Sprintf("pushgateway %s request: %s: %v", e.Request, e.Kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Client reads from one Pushgateway.
type Client struct {
	queryAPIURL string
	metricsURL  string
	readyURL    string
	userAgent   string
	httpClient  atomic.Pointer[http.Client]
}

// New returns a client for the Pushgateway at baseURL, which has a scheme
// and a host but no path. routePrefix and telemetryPath are Pushgateway's
// --web.route-prefix and --web.telemetry-path.
func New(baseURL, routePrefix, telemetryPath string, httpClient *http.Client) (*Client, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid Pushgateway URL: %w", err)
	}
	switch {
	case base.Scheme != "http" && base.Scheme != "https":
		return nil, fmt.Errorf("invalid Pushgateway URL %q: scheme must be http or https", baseURL)
	case base.Host == "":
		return nil, fmt.Errorf("invalid Pushgateway URL %q: host is missing", baseURL)
	case base.User != nil:
		return nil, fmt.Errorf("invalid Pushgateway URL %q: credentials belong in the HTTP client configuration file", baseURL)
	case base.Path != "" && base.Path != "/", base.RawQuery != "", base.Fragment != "":
		return nil, fmt.Errorf("invalid Pushgateway URL %q: use only scheme, host and port, and set the route prefix separately", baseURL)
	}
	if !strings.HasPrefix(telemetryPath, "/") {
		return nil, fmt.Errorf("invalid Pushgateway telemetry path %q: must start with /", telemetryPath)
	}
	if httpClient == nil {
		return nil, errors.New("no HTTP client")
	}

	prefix := RoutePrefix(routePrefix)
	join := func(p string) string {
		u := url.URL{Scheme: base.Scheme, Host: base.Host, Path: p}
		return u.String()
	}
	c := &Client{
		queryAPIURL: join(prefix + "/api/v1/metrics"),
		metricsURL:  join(path.Join(prefix, telemetryPath)),
		readyURL:    join(prefix + "/-/ready"),
		userAgent:   version.ComponentUserAgent("pushgateway-ttl-proxy"),
	}
	c.httpClient.Store(httpClient)
	return c, nil
}

// RoutePrefix normalizes a route prefix with the same result as
// computeRoutePrefix
// (https://github.com/prometheus/pushgateway/blob/v1.11.5/main.go#L246-L268):
// "/" means no prefix, a leading "/" is added and one trailing "/" is
// removed. Pushgateway then registers the query API and readiness paths by
// appending them to the prefix, and the metrics path with path.Join.
func RoutePrefix(prefix string) string {
	if prefix == "" || prefix == "/" {
		return ""
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	return strings.TrimSuffix(prefix, "/")
}

// SetHTTPClient replaces the HTTP client for sessions started from now on
// and returns the previous one. Sessions already started keep their client.
func (c *Client) SetHTTPClient(httpClient *http.Client) *http.Client {
	return c.httpClient.Swap(httpClient)
}

// Session returns a session bound to the current HTTP client. A scrape takes
// one session and uses it for all its requests, so that replacing the client
// never splits a scrape between two configurations.
func (c *Client) Session() Session {
	return Session{c: c, httpClient: c.httpClient.Load()}
}

// Session makes requests with one HTTP client.
type Session struct {
	c          *Client
	httpClient *http.Client
}

// Ready returns nil if Pushgateway's readiness endpoint answers 200.
func (s Session) Ready(ctx context.Context) error {
	resp, err := s.get(ctx, RequestReady, s.c.readyURL, "")
	if err != nil {
		return err
	}
	// As in the other reads, an error from closing the body does not fail
	// the request: the status has already been checked.
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil
}

// get sends a GET request with fixed headers. It returns the response only
// if its status is 200. The caller closes the body.
func (s Session) get(ctx context.Context, request Request, target, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &Error{Request: request, Kind: KindUnreachable, Err: err}
	}
	req.Header.Set("User-Agent", s.c.userAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, classify(ctx, request, KindUnreachable, "", err)
	}
	if resp.StatusCode != http.StatusOK {
		// The body is not read: an error answer is examined on Pushgateway,
		// and it can quote pushed data.
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, &Error{
			Request: request,
			Kind:    KindStatus,
			Err:     fmt.Errorf("status %s", resp.Status),
		}
	}
	return resp, nil
}

// classify returns an Error of the given kind and reason, unless the failure
// was caused by the context's deadline or cancellation.
func classify(ctx context.Context, request Request, kind Kind, reason string, err error) *Error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		kind = KindTimeout
	case errors.Is(ctx.Err(), context.Canceled):
		kind = KindCanceled
	}
	return &Error{Request: request, Kind: kind, Reason: reason, Err: err}
}

// invalid returns an Error for an invalid response. The reason is taken from
// the reasonError that err wraps, and is "unknown" if there is none.
func invalid(request Request, err error) *Error {
	reason := "unknown"
	if re, ok := errors.AsType[*reasonError](err); ok {
		reason = re.reason
	}
	return &Error{Request: request, Kind: KindInvalid, Reason: reason, Err: err}
}

// reasonError attaches a reason, written in the code, to an error from
// reading a response.
type reasonError struct {
	reason string
	err    error
}

func (e *reasonError) Error() string { return e.err.Error() }
func (e *reasonError) Unwrap() error { return e.err }

func withReason(reason string, err error) error {
	return &reasonError{reason: reason, err: err}
}
