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

// Package expiry decides which pushed samples have expired and removes them
// from the metric families read from Pushgateway.
//
// The package has no clock, no network and no shared state. Callers pass the
// scrape's receipt time and the data read from Pushgateway, so any number of
// scrapes can use it concurrently.
package expiry

import (
	"sort"
	"strconv"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
)

// Families that Pushgateway generates for each group. They are never expired,
// so a group whose pushed data has all expired still shows when it was last
// pushed.
const (
	pushTimeFamily        = "push_time_seconds"
	pushFailureTimeFamily = "push_failure_time_seconds"
)

// Group is a push group as read from Pushgateway's query API, reduced to what
// the freshness decision needs.
type Group struct {
	// Labels are the group's grouping labels.
	Labels map[string]string
	// Families are the metric families stored in the group.
	Families []Family
}

// Family is a metric family stored in a group.
type Family struct {
	// Name is the family name, unescaped.
	Name string
	// WriteTime is the family's time_stamp: when Pushgateway received the
	// last write that contained this family for this group.
	WriteTime time.Time
	// Samples holds the complete label set of each metric in the family, as
	// stored by Pushgateway, including the grouping labels.
	Samples []map[string]string
}

// TTLFunc returns the TTL for a family in a group. A TTL of 0 or less means
// that the family never expires.
type TTLFunc func(groupLabels map[string]string, family string) time.Duration

// ConstantTTL returns a TTLFunc that applies ttl to every family.
func ConstantTTL(ttl time.Duration) TTLFunc {
	return func(map[string]string, string) time.Duration { return ttl }
}

// Identity is a family name and a label set. Two identities are equal when
// the name and the labels are equal, regardless of label order. Labels with
// an empty value are ignored, as in Prometheus, where an empty label value is
// the same as an absent label.
type Identity struct {
	key string
}

type labelPair struct {
	name, value string
}

// NewIdentity returns the identity of a sample from the query API.
func NewIdentity(family string, labels map[string]string) Identity {
	pairs := make([]labelPair, 0, len(labels))
	for name, value := range labels {
		pairs = append(pairs, labelPair{name, value})
	}
	return newIdentity(family, pairs)
}

// MetricIdentity returns the identity of a metric read from Pushgateway's
// metrics endpoint.
func MetricIdentity(family string, metric *dto.Metric) Identity {
	labels := metric.GetLabel()
	pairs := make([]labelPair, 0, len(labels))
	for _, l := range labels {
		pairs = append(pairs, labelPair{l.GetName(), l.GetValue()})
	}
	return newIdentity(family, pairs)
}

// newIdentity builds the key from quoted strings, so that no name or value
// can be mistaken for a separator.
func newIdentity(family string, pairs []labelPair) Identity {
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].name != pairs[j].name {
			return pairs[i].name < pairs[j].name
		}
		return pairs[i].value < pairs[j].value
	})
	var b strings.Builder
	b.WriteString(strconv.Quote(family))
	for _, p := range pairs {
		if p.value == "" {
			continue
		}
		b.WriteByte(',')
		b.WriteString(strconv.Quote(p.name))
		b.WriteByte('=')
		b.WriteString(strconv.Quote(p.value))
	}
	return Identity{key: b.String()}
}

// Set is a set of identities.
type Set map[Identity]struct{}

// Contains reports whether id is in the set.
func (s Set) Contains(id Identity) bool {
	_, ok := s[id]
	return ok
}

// Expired returns the identities of every sample in a family whose age at
// now is greater than or equal to its TTL, and the number of such families
// counted per group. The age is now minus the family's write time. Families
// with a TTL of 0 or less and the families that Pushgateway generates for
// each group are never expired.
func Expired(groups []Group, now time.Time, ttl TTLFunc) (set Set, families int) {
	set = Set{}
	for _, g := range groups {
		for _, f := range g.Families {
			if f.Name == pushTimeFamily || f.Name == pushFailureTimeFamily {
				continue
			}
			d := ttl(g.Labels, f.Name)
			if d <= 0 || now.Sub(f.WriteTime) < d {
				continue
			}
			families++
			for _, labels := range f.Samples {
				set[NewIdentity(f.Name, labels)] = struct{}{}
			}
		}
	}
	return set, families
}

// Filter removes the metrics whose identities are in set and drops families
// left without metrics, as Pushgateway's own metrics endpoint never shows an
// empty family. A histogram or summary is one metric, so it is kept or
// removed as a whole.
//
// Filter modifies families in place and returns the remaining families. The
// caller must own families, as it does when they were decoded for one scrape.
func Filter(families []*dto.MetricFamily, set Set) []*dto.MetricFamily {
	if len(set) == 0 {
		return families
	}
	kept := families[:0]
	for _, f := range families {
		metrics := f.Metric[:0]
		for _, m := range f.Metric {
			if !set.Contains(MetricIdentity(f.GetName(), m)) {
				metrics = append(metrics, m)
			}
		}
		clear(f.Metric[len(metrics):])
		f.Metric = metrics
		if len(metrics) > 0 {
			kept = append(kept, f)
		}
	}
	clear(families[len(kept):])
	return kept
}
