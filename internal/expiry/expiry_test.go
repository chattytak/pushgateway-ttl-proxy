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

package expiry_test

import (
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"

	"github.com/chattytak/pushgateway-ttl-proxy/internal/expiry"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(seconds int) time.Time {
	return t0.Add(time.Duration(seconds) * time.Second)
}

// gauge returns a gauge family with one metric per label set. Each label set
// alternates names and values.
func gauge(name string, value float64, labelSets ...[]string) *dto.MetricFamily {
	f := &dto.MetricFamily{Name: new(name), Help: new("help"), Type: dto.MetricType_GAUGE.Enum()}
	for _, ls := range labelSets {
		f.Metric = append(f.Metric, &dto.Metric{Label: pairs(ls...), Gauge: &dto.Gauge{Value: new(value)}})
	}
	return f
}

func pairs(kv ...string) []*dto.LabelPair {
	var ps []*dto.LabelPair
	for i := 0; i < len(kv); i += 2 {
		ps = append(ps, &dto.LabelPair{Name: new(kv[i]), Value: new(kv[i+1])})
	}
	return ps
}

func labels(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func names(families []*dto.MetricFamily) []string {
	var ns []string
	for _, f := range families {
		ns = append(ns, f.GetName())
	}
	return ns
}

func assertFamilies(t *testing.T, got, want []*dto.MetricFamily) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got families %v, want %v", names(got), names(want))
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("family %d:\ngot  %v\nwant %v", i, got[i], want[i])
		}
	}
}

// expired returns only the identity set from expiry.Expired.
func expired(groups []expiry.Group, now time.Time, ttl expiry.TTLFunc) expiry.Set {
	set, _ := expiry.Expired(groups, now, ttl)
	return set
}

func oneFamilyGroup(groupLabels map[string]string, family string, written time.Time, samples ...map[string]string) expiry.Group {
	return expiry.Group{
		Labels:   groupLabels,
		Families: []expiry.Family{{Name: family, WriteTime: written, Samples: samples}},
	}
}

func TestExpiredAtTTLBoundary(t *testing.T) {
	g := oneFamilyGroup(labels("job", "a"), "x", at(0), labels("job", "a", "instance", ""))
	id := expiry.NewIdentity("x", labels("job", "a", "instance", ""))
	ttl := expiry.ConstantTTL(time.Minute)

	if !expired([]expiry.Group{g}, at(60), ttl).Contains(id) {
		t.Error("a family whose age equals the TTL is not expired")
	}
	if expired([]expiry.Group{g}, at(60).Add(-time.Nanosecond), ttl).Contains(id) {
		t.Error("a family just under the TTL is expired")
	}
	if expired([]expiry.Group{g}, at(-10), ttl).Contains(id) {
		t.Error("a family written after the receipt time is expired")
	}
}

func TestExpiredWithTTLZeroOrLess(t *testing.T) {
	g := oneFamilyGroup(labels("job", "a"), "x", at(0), labels("job", "a"))
	now := t0.Add(10 * 365 * 24 * time.Hour)
	for _, ttl := range []time.Duration{0, -time.Second} {
		if set := expired([]expiry.Group{g}, now, expiry.ConstantTTL(ttl)); len(set) != 0 {
			t.Errorf("TTL %v: got %d expired identities, want none", ttl, len(set))
		}
	}
}

func TestExpiredNeverIncludesPushTimeFamilies(t *testing.T) {
	g := expiry.Group{
		Labels: labels("job", "a"),
		Families: []expiry.Family{
			{Name: "push_time_seconds", WriteTime: at(0), Samples: []map[string]string{labels("job", "a")}},
			{Name: "push_failure_time_seconds", WriteTime: at(0), Samples: []map[string]string{labels("job", "a")}},
		},
	}
	if set := expired([]expiry.Group{g}, at(3600), expiry.ConstantTTL(time.Minute)); len(set) != 0 {
		t.Errorf("got %d expired identities, want none", len(set))
	}
}

func TestExpiredLooksUpTTLPerGroupAndFamily(t *testing.T) {
	groups := []expiry.Group{
		oneFamilyGroup(labels("job", "short"), "x", at(0), labels("job", "short")),
		oneFamilyGroup(labels("job", "long"), "x", at(0), labels("job", "long")),
		oneFamilyGroup(labels("job", "long"), "y", at(0), labels("job", "long")),
	}
	ttl := func(groupLabels map[string]string, family string) time.Duration {
		if groupLabels["job"] == "long" && family == "x" {
			return time.Hour
		}
		return time.Minute
	}
	set := expired(groups, at(120), ttl)
	if !set.Contains(expiry.NewIdentity("x", labels("job", "short"))) {
		t.Error("x in job short is not expired")
	}
	if set.Contains(expiry.NewIdentity("x", labels("job", "long"))) {
		t.Error("x in job long is expired")
	}
	if !set.Contains(expiry.NewIdentity("y", labels("job", "long"))) {
		t.Error("y in job long is not expired")
	}
}

func TestEveryFamilyIsJudgedAtTheSameReceiptTime(t *testing.T) {
	groups := []expiry.Group{
		oneFamilyGroup(labels("job", "a"), "x", at(0), labels("job", "a")),
		oneFamilyGroup(labels("job", "b"), "x", at(1), labels("job", "b")),
	}
	calls := 0
	ttl := func(map[string]string, string) time.Duration {
		calls++
		return time.Minute
	}
	set := expired(groups, at(60), ttl)
	if calls != 2 {
		t.Errorf("TTL looked up %d times, want 2", calls)
	}
	if !set.Contains(expiry.NewIdentity("x", labels("job", "a"))) || set.Contains(expiry.NewIdentity("x", labels("job", "b"))) {
		t.Error("families were not judged against the given receipt time")
	}
}

// With a 60-second TTL, backup_files written for cp-1 at second 0 and for
// cp-2 at second 30 leaves only the cp-2 sample at second 60.
func TestSameFamilyInTwoGroups(t *testing.T) {
	groups := []expiry.Group{
		oneFamilyGroup(labels("job", "backup", "instance", "cp-1"), "backup_files", at(0), labels("job", "backup", "instance", "cp-1")),
		oneFamilyGroup(labels("job", "backup", "instance", "cp-2"), "backup_files", at(30), labels("job", "backup", "instance", "cp-2")),
	}
	families := []*dto.MetricFamily{gauge("backup_files", 42, []string{"instance", "cp-1", "job", "backup"}, []string{"instance", "cp-2", "job", "backup"})}

	got := expiry.Filter(families, expired(groups, at(60), expiry.ConstantTTL(time.Minute)))

	assertFamilies(t, got, []*dto.MetricFamily{gauge("backup_files", 42, []string{"instance", "cp-2", "job", "backup"})})
}

// The same /metrics output can come from different pushes, and freshness
// follows how the data was pushed.
func TestSameOutputFromDifferentPushes(t *testing.T) {
	scraped := func() []*dto.MetricFamily {
		return []*dto.MetricFamily{gauge("backup_files", 7,
			[]string{"instance", "cp-1", "job", "backup", "region", "jp"},
			[]string{"instance", "cp-1", "job", "backup", "region", "us"},
		)}
	}
	jp := labels("job", "backup", "instance", "cp-1", "region", "jp")
	us := labels("job", "backup", "instance", "cp-1", "region", "us")
	ttl := expiry.ConstantTTL(time.Minute)

	oneGroup := []expiry.Group{oneFamilyGroup(labels("job", "backup", "instance", "cp-1"), "backup_files", at(0), jp, us)}
	got := expiry.Filter(scraped(), expired(oneGroup, at(60), ttl))
	assertFamilies(t, got, nil)

	twoGroups := []expiry.Group{
		oneFamilyGroup(labels("job", "backup", "instance", "cp-1"), "backup_files", at(0), jp),
		oneFamilyGroup(labels("job", "backup", "instance", "cp-1", "region", "us"), "backup_files", at(30), us),
	}
	got = expiry.Filter(scraped(), expired(twoGroups, at(60), ttl))
	assertFamilies(t, got, []*dto.MetricFamily{gauge("backup_files", 7, []string{"instance", "cp-1", "job", "backup", "region", "us"})})
}

// X is expired in the query API response and pushed again before the metrics
// read, and Y is added in between. X is omitted and Y is returned.
func TestWritesBetweenTheTwoReads(t *testing.T) {
	groups := []expiry.Group{oneFamilyGroup(labels("job", "a"), "x", at(0), labels("job", "a", "instance", ""))}
	set := expired(groups, at(60), expiry.ConstantTTL(time.Minute))

	families := []*dto.MetricFamily{
		gauge("x", 2, []string{"instance", "", "job", "a"}),
		gauge("y", 1, []string{"instance", "", "job", "a"}),
	}
	got := expiry.Filter(families, set)

	assertFamilies(t, got, []*dto.MetricFamily{gauge("y", 1, []string{"instance", "", "job", "a"})})
}

func TestFilterKeepsPushgatewayMetricsWithSharedName(t *testing.T) {
	groups := []expiry.Group{oneFamilyGroup(labels("job", "worker"), "go_goroutines", at(0), labels("job", "worker", "instance", ""))}
	families := []*dto.MetricFamily{gauge("go_goroutines", 9, nil, []string{"instance", "", "job", "worker"})}

	got := expiry.Filter(families, expired(groups, at(60), expiry.ConstantTTL(time.Minute)))

	assertFamilies(t, got, []*dto.MetricFamily{gauge("go_goroutines", 9, nil)})
}

func TestFilterRemovesHistogramAsAWhole(t *testing.T) {
	histogram := func(job string) *dto.Metric {
		return &dto.Metric{
			Label: pairs("job", job),
			Histogram: &dto.Histogram{
				SampleCount: proto.Uint64(3),
				SampleSum:   new(1.5),
				Bucket: []*dto.Bucket{
					{UpperBound: proto.Float64(1), CumulativeCount: proto.Uint64(2)},
					{UpperBound: proto.Float64(2), CumulativeCount: proto.Uint64(3)},
				},
			},
		}
	}
	family := func(jobs ...string) *dto.MetricFamily {
		f := &dto.MetricFamily{Name: new("duration_seconds"), Type: dto.MetricType_HISTOGRAM.Enum()}
		for _, j := range jobs {
			f.Metric = append(f.Metric, histogram(j))
		}
		return f
	}
	groups := []expiry.Group{
		oneFamilyGroup(labels("job", "a"), "duration_seconds", at(0), labels("job", "a")),
		oneFamilyGroup(labels("job", "b"), "duration_seconds", at(30), labels("job", "b")),
	}

	got := expiry.Filter([]*dto.MetricFamily{family("a", "b")}, expired(groups, at(60), expiry.ConstantTTL(time.Minute)))

	assertFamilies(t, got, []*dto.MetricFamily{family("b")})
}

func TestFilterKeepsFamilyOrderAndDropsEmptyFamilies(t *testing.T) {
	groups := []expiry.Group{oneFamilyGroup(labels("job", "a"), "b", at(0), labels("job", "a"))}
	families := []*dto.MetricFamily{
		gauge("a", 1, []string{"job", "a"}),
		gauge("b", 1, []string{"job", "a"}),
		gauge("c", 1, []string{"job", "a"}),
	}

	got := expiry.Filter(families, expired(groups, at(60), expiry.ConstantTTL(time.Minute)))

	assertFamilies(t, got, []*dto.MetricFamily{gauge("a", 1, []string{"job", "a"}), gauge("c", 1, []string{"job", "a"})})
}

func TestFilterWithEmptySetReturnsEverything(t *testing.T) {
	families := []*dto.MetricFamily{gauge("a", 1, []string{"job", "a"})}
	got := expiry.Filter(families, expiry.Set{})
	assertFamilies(t, got, []*dto.MetricFamily{gauge("a", 1, []string{"job", "a"})})
}

func TestIdentity(t *testing.T) {
	metric := func(kv ...string) *dto.Metric { return &dto.Metric{Label: pairs(kv...)} }

	tests := []struct {
		name  string
		a, b  expiry.Identity
		equal bool
	}{
		{
			name:  "query API and metrics with labels in different orders",
			a:     expiry.NewIdentity("x", labels("job", "a", "instance", "i")),
			b:     expiry.MetricIdentity("x", metric("instance", "i", "job", "a")),
			equal: true,
		},
		{
			name:  "empty label value equals an absent label",
			a:     expiry.NewIdentity("x", labels("job", "a", "instance", "")),
			b:     expiry.MetricIdentity("x", metric("job", "a")),
			equal: true,
		},
		{
			name: "different family names",
			a:    expiry.NewIdentity("x", labels("job", "a")),
			b:    expiry.MetricIdentity("y", metric("job", "a")),
		},
		{
			name: "different label values",
			a:    expiry.NewIdentity("x", labels("job", "a")),
			b:    expiry.MetricIdentity("x", metric("job", "b")),
		},
		{
			name: "extra label",
			a:    expiry.NewIdentity("x", labels("job", "a")),
			b:    expiry.MetricIdentity("x", metric("job", "a", "instance", "i")),
		},
		{
			name: "value that looks like another label",
			a:    expiry.NewIdentity("x", labels("a", `1","b"="2`)),
			b:    expiry.MetricIdentity("x", metric("a", "1", "b", "2")),
		},
		{
			name:  "UTF-8 names",
			a:     expiry.NewIdentity("bäckup.files", labels("région", "東京")),
			b:     expiry.MetricIdentity("bäckup.files", metric("région", "東京")),
			equal: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a == tt.b; got != tt.equal {
				t.Errorf("equal = %v, want %v", got, tt.equal)
			}
		})
	}
}

func TestExpiredCountsFamiliesPerGroup(t *testing.T) {
	groups := []expiry.Group{
		oneFamilyGroup(labels("job", "a"), "x", at(0), labels("job", "a", "region", "jp"), labels("job", "a", "region", "us")),
		oneFamilyGroup(labels("job", "b"), "x", at(0), labels("job", "b")),
		oneFamilyGroup(labels("job", "c"), "x", at(30), labels("job", "c")),
		{
			Labels:   labels("job", "d"),
			Families: []expiry.Family{{Name: "push_time_seconds", WriteTime: at(0), Samples: []map[string]string{labels("job", "d")}}},
		},
	}
	set, families := expiry.Expired(groups, at(60), expiry.ConstantTTL(time.Minute))
	if families != 2 {
		t.Errorf("got %d expired families, want 2", families)
	}
	if len(set) != 3 {
		t.Errorf("got %d expired identities, want 3", len(set))
	}
}
