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

// Package integration runs the proxy binary against the official Pushgateway
// container image. It needs Docker. Run it with
//
//	go test -tags integration ./integration/
//
// PUSHGATEWAY_IMAGE selects another image, such as prom/pushgateway:latest.
// An image that is already present is not pulled again.
package integration

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
)

// referenceImage is the Pushgateway release that the first proxy release is
// tested against. Changing it is a deliberate choice; the scheduled job
// covers the latest release.
const referenceImage = "prom/pushgateway:v1.11.5"

var (
	image     = envOr("PUSHGATEWAY_IMAGE", referenceImage)
	proxyPath string
	client    = &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{DisableCompression: true},
	}
)

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if err := exec.Command("docker", "version").Run(); err != nil {
		fmt.Fprintln(os.Stderr, "integration tests need Docker:", err)
		return 1
	}
	dir, err := os.MkdirTemp("", "pushgateway-ttl-proxy-integration")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	proxyPath = filepath.Join(dir, "pushgateway-ttl-proxy")
	build := exec.Command("go", "build", "-o", proxyPath, "..")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building the proxy:", err)
		return 1
	}
	// CI pulls the image beforehand, with retries.
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		if out, err := exec.Command("docker", "pull", "-q", image).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "pulling %s: %v\n%s", image, err, out)
			return 1
		}
	}
	fmt.Fprintln(os.Stderr, "Pushgateway image:", image)
	return m.Run()
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// pushgateway is a running Pushgateway container.
type pushgateway struct {
	id  string
	url string
}

// startPushgateway runs the image with the given docker run options and
// Pushgateway flags, separated by "--".
func startPushgateway(t *testing.T, dockerArgs []string, flags ...string) *pushgateway {
	t.Helper()
	args := append([]string{"run", "-d", "-p", "127.0.0.1::9091"}, dockerArgs...)
	args = append(append(args, image), flags...)
	id := docker(t, args...)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	pg := &pushgateway{id: id}
	pg.refreshURL(t)
	pg.waitReady(t)
	return pg
}

func (pg *pushgateway) refreshURL(t *testing.T) {
	t.Helper()
	addr := docker(t, "port", pg.id, "9091/tcp")
	pg.url = "http://" + strings.Split(addr, "\n")[0]
}

func (pg *pushgateway) waitReady(t *testing.T) {
	t.Helper()
	waitFor(t, pg.url+"/-/ready")
}

func waitFor(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not become ready", url)
}

// push sends a text exposition body with the given method to a group path
// such as /metrics/job/a.
func (pg *pushgateway) push(t *testing.T, method, groupPath, body string) {
	t.Helper()
	req, err := http.NewRequest(method, pg.url+groupPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", string(expfmt.NewFormat(expfmt.TypeTextPlain)))
	do(t, req)
}

// pushProto sends families as delimited protobuf, which is required for
// native histograms.
func (pg *pushgateway) pushProto(t *testing.T, method, groupPath string, families ...*dto.MetricFamily) {
	t.Helper()
	var buf bytes.Buffer
	format := expfmt.NewFormat(expfmt.TypeProtoDelim)
	enc := expfmt.NewEncoder(&buf, format)
	for _, f := range families {
		if err := enc.Encode(f); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, pg.url+groupPath, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", string(format))
	do(t, req)
}

func do(t *testing.T, req *http.Request) {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s: %s %s", req.Method, req.URL, resp.Status, b)
	}
}

// writeTimes returns each family's time_stamp in the query API, keyed by the
// family name and the group's labels.
func (pg *pushgateway) writeTimes(t *testing.T) map[string]string {
	t.Helper()
	resp, err := client.Get(pg.url + "/api/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	times := map[string]string{}
	for _, g := range body.Data {
		for name, raw := range g {
			var f struct {
				TimeStamp string `json:"time_stamp"`
			}
			if name == "labels" || json.Unmarshal(raw, &f) != nil || f.TimeStamp == "" {
				continue
			}
			times[name+string(g["labels"])] = f.TimeStamp
		}
	}
	return times
}

// proxy is a running proxy process.
type proxy struct {
	url string
}

func startProxy(t *testing.T, pg *pushgateway, flags ...string) *proxy {
	t.Helper()
	return startProxyBinary(t, proxyPath, pg, flags...)
}

// startProxyBinary runs the proxy binary at path, such as a build of the
// previous version.
func startProxyBinary(t *testing.T, path string, pg *pushgateway, flags ...string) *proxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	args := append([]string{
		"--pushgateway.url=" + pg.url,
		"--web.listen-address=" + addr,
		"--log.level=debug",
	}, flags...)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, path, args...)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("proxy %v logs:\n%s", args, logs.String())
		}
	})
	p := &proxy{url: "http://" + addr}
	waitFor(t, p.url+"/-/healthy")
	return p
}

// get returns the status and body of a GET request, for endpoints that do
// not serve metrics.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// response is a scrape response with its decoded families.
type response struct {
	status          int
	contentType     string
	contentEncoding string
	body            string
	families        map[string]*dto.MetricFamily
}

// scrape gets url with the given Accept and Accept-Encoding headers, as
// Prometheus sends them, and decodes the body in the negotiated format.
func scrape(t *testing.T, url, accept, acceptEncoding string) response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := response{
		status:          resp.StatusCode,
		contentType:     resp.Header.Get("Content-Type"),
		contentEncoding: resp.Header.Get("Content-Encoding"),
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, err := decompress(r.contentEncoding, raw)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	r.body = string(body)
	if r.status != http.StatusOK {
		return r
	}
	r.families = map[string]*dto.MetricFamily{}
	format := expfmt.Format(r.contentType)
	if format.FormatType() == expfmt.TypeProtoDelim && format.ToEscapingScheme() != model.NoEscaping {
		// The decoder checks names against the escaping scheme it is given,
		// so give it the negotiated one.
		format = expfmt.NewFormat(expfmt.TypeProtoDelim).WithEscapingScheme(format.ToEscapingScheme())
	}
	dec := expfmt.NewDecoder(bytes.NewReader(body), format)
	for {
		mf := &dto.MetricFamily{}
		err := dec.Decode(mf)
		if errors.Is(err, io.EOF) {
			return r
		}
		if err != nil {
			t.Fatalf("GET %s: decoding %s: %v", url, r.contentType, err)
		}
		r.families[mf.GetName()] = mf
	}
}

func decompress(encoding string, raw []byte) ([]byte, error) {
	switch encoding {
	case "", "identity":
		return raw, nil
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(zr)
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(zr)
	default:
		return nil, fmt.Errorf("unknown content encoding %q", encoding)
	}
}

// normalized returns a copy of f with its metrics sorted by labels, so that
// two families compare equal regardless of metric order.
func normalized(f *dto.MetricFamily) *dto.MetricFamily {
	c := proto.Clone(f).(*dto.MetricFamily)
	key := func(m *dto.Metric) string {
		var parts []string
		for _, l := range m.GetLabel() {
			parts = append(parts, l.GetName()+"="+l.GetValue())
		}
		sort.Strings(parts)
		return strings.Join(parts, ",")
	}
	sort.Slice(c.Metric, func(i, j int) bool { return key(c.Metric[i]) < key(c.Metric[j]) })
	return c
}

// hasSample reports whether family name in families has a metric whose
// labels include all of want.
func hasSample(families map[string]*dto.MetricFamily, name string, want map[string]string) bool {
	f, ok := families[name]
	if !ok {
		return false
	}
	for _, m := range f.GetMetric() {
		got := map[string]string{}
		for _, l := range m.GetLabel() {
			got[l.GetName()] = l.GetValue()
		}
		match := true
		for k, v := range want {
			if got[k] != v {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// summary serializes writes to the GitHub Actions job summary.
var summary struct {
	sync.Mutex
	renderingHeaderWritten bool
}

// writeSummary appends markdown to the job summary when running in GitHub
// Actions.
func writeSummary(t *testing.T, markdown string) {
	t.Helper()
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Logf("writing the job summary: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprint(f, markdown)
}

// reportRenderingDifference records a difference in the rendering layer
// between direct and proxied scrapes. Differences are reported, not failed:
// formats, escaping and encodings come from the client library versions,
// which the proxy updates independently of Pushgateway.
func reportRenderingDifference(t *testing.T, format string, args ...any) {
	t.Helper()
	line := fmt.Sprintf(format, args...)
	t.Logf("rendering difference: %s", line)

	summary.Lock()
	defer summary.Unlock()
	if !summary.renderingHeaderWritten {
		writeSummary(t, fmt.Sprintf("### Rendering differences from direct scrapes of %s\n\n", image))
		summary.renderingHeaderWritten = true
	}
	writeSummary(t, "- "+line+"\n")
}
