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

package pushgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
)

// metricsFormat is delimited protobuf with unescaped names: the stored
// families as they are.
var metricsFormat = expfmt.NewFormat(expfmt.TypeProtoDelim).WithEscapingScheme(model.NoEscaping)

// groupLabelsKey is the key of a group's grouping labels in the query API
// response. Every other key whose value is a JSON object is a family.
const groupLabelsKey = "labels"

// QueryAPI reads /api/v1/metrics and returns each group's labels and, for
// each family, its write time and the labels of its samples.
//
// The response is invalid if its status is not success, if data is missing,
// if a group has no labels, if a family has a missing or unparsable
// time_stamp or no metrics, or if a sample has no labels. Other keys,
// including any that later Pushgateway releases add, are ignored, except
// that a key whose value is a JSON object is read as a family.
func (s Session) QueryAPI(ctx context.Context) ([]expiry.Group, error) {
	resp, err := s.get(ctx, RequestQueryAPI, s.c.queryAPIURL, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, classify(ctx, RequestQueryAPI, KindInvalid, "query API response could not be read", err)
	}
	groups, err := decodeQueryAPI(body)
	if err != nil {
		return nil, invalid(RequestQueryAPI, err)
	}
	return groups, nil
}

func decodeQueryAPI(body []byte) ([]expiry.Group, error) {
	var resp struct {
		Status string                        `json:"status"`
		Data   *[]map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, withReason("query API response is not valid JSON", err)
	}
	if resp.Status != "success" {
		return nil, withReason("query API status is not success", fmt.Errorf("status %q", resp.Status))
	}
	if resp.Data == nil {
		return nil, withReason("query API data is missing", errors.New("data is missing"))
	}

	groups := make([]expiry.Group, 0, len(*resp.Data))
	for i, raw := range *resp.Data {
		g, err := decodeGroup(raw)
		if err != nil {
			return nil, fmt.Errorf("group %d: %w", i, err)
		}
		groups = append(groups, g)
	}
	return groups, nil
}

func decodeGroup(raw map[string]json.RawMessage) (expiry.Group, error) {
	var g expiry.Group
	labels, ok := raw[groupLabelsKey]
	if !ok {
		return g, withReason("group labels are missing", errors.New("labels are missing"))
	}
	if err := json.Unmarshal(labels, &g.Labels); err != nil {
		return g, withReason("group labels are not valid", fmt.Errorf("labels: %w", err))
	}
	if g.Labels == nil {
		return g, withReason("group labels are missing", errors.New("labels are missing"))
	}

	for name, value := range raw {
		if name == groupLabelsKey || !isObject(value) {
			continue
		}
		f, err := decodeFamily(name, value)
		if err != nil {
			return g, fmt.Errorf("family %q: %w", name, err)
		}
		g.Families = append(g.Families, f)
	}
	return g, nil
}

func decodeFamily(name string, raw json.RawMessage) (expiry.Family, error) {
	var family struct {
		TimeStamp *time.Time `json:"time_stamp"`
		Metrics   *[]struct {
			Labels map[string]string `json:"labels"`
		} `json:"metrics"`
	}
	if err := json.Unmarshal(raw, &family); err != nil {
		return expiry.Family{}, withReason("family is not valid", err)
	}
	if family.TimeStamp == nil {
		return expiry.Family{}, withReason("family time_stamp is missing", errors.New("time_stamp is missing"))
	}
	if family.Metrics == nil {
		return expiry.Family{}, withReason("family metrics are missing", errors.New("metrics are missing"))
	}

	f := expiry.Family{Name: name, WriteTime: *family.TimeStamp}
	for i, m := range *family.Metrics {
		if len(m.Labels) == 0 {
			return expiry.Family{}, withReason("metric labels are missing", fmt.Errorf("metric %d has no labels", i))
		}
		f.Samples = append(f.Samples, m.Labels)
	}
	return f, nil
}

func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// Metrics reads the metrics endpoint as delimited protobuf with unescaped
// names, regardless of what the scraper accepts.
//
// The response is invalid unless its content type is delimited protobuf. If
// it states a name escaping scheme, that must be allow-utf-8. Pushgateway
// releases that predate name escaping state none and send names unescaped.
func (s Session) Metrics(ctx context.Context) ([]*dto.MetricFamily, error) {
	resp, err := s.get(ctx, RequestMetrics, s.c.metricsURL, string(metricsFormat))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	contentType := resp.Header.Get("Content-Type")
	if err := checkMetricsContentType(contentType); err != nil {
		return nil, invalid(RequestMetrics, err)
	}

	// The decoder validates names as UTF-8 only when the format states
	// allow-utf-8, so it gets metricsFormat rather than the response's
	// content type.
	dec := expfmt.NewDecoder(resp.Body, metricsFormat)
	var families []*dto.MetricFamily
	for {
		f := &dto.MetricFamily{}
		err := dec.Decode(f)
		if errors.Is(err, io.EOF) {
			return families, nil
		}
		if err != nil {
			return nil, classify(ctx, RequestMetrics, KindInvalid, "metrics response could not be read or decoded", err)
		}
		families = append(families, f)
	}
}

func checkMetricsContentType(contentType string) error {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return withReason("metrics content type is not valid", fmt.Errorf("content type %q: %w", contentType, err))
	}
	if mediaType != expfmt.ProtoType || params["proto"] != expfmt.ProtoProtocol || params["encoding"] != "delimited" {
		return withReason("metrics content type is not delimited protobuf", fmt.Errorf("content type %q is not delimited protobuf", contentType))
	}
	if escaping, ok := params[model.EscapingKey]; ok && escaping != model.AllowUTF8 {
		return withReason("metrics names are escaped", fmt.Errorf("content type %q has escaped names", contentType))
	}
	return nil
}
