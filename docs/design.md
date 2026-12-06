# Scrape-time expiration

## Scope

The proxy serves Prometheus scrapes from a configured Pushgateway. Clients continue to write directly to Pushgateway. Filtering affects only the scrape response. Pushgateway retains its stored metrics. The design applies to standalone and sidecar deployments.

## Freshness

Use the stored metric family's `time_stamp` within its push group in `GET /api/v1/metrics`. A family expires when its age is greater than or equal to the configured TTL. All samples written as part of that family in the group share its expiry. Evaluate age against one clock reading per scrape.

With a 60-second TTL, posting family A at second 0 and family B to the same group at second 30 leaves only B visible at second 60. At second 90 both are expired. Posting A again with the same value refreshes A. An empty POST leaves the freshness of existing data unchanged. PUT replaces the group's contents according to Pushgateway semantics.

## Upstream reads

For each scrape, request the upstream metrics endpoint and the JSON query API concurrently. Use the query API to associate each family and its sample labels with its group. Use the metrics endpoint as the source of the actual payload, including histograms. Compare label names and values independent of order. Preserve Pushgateway's own process metrics.

The two reads are separate snapshots. Use the group's `push_time_seconds` as a cross-check for concurrent writes. If it differs across responses, pass the affected group through for this scrape. Pass through samples whose membership cannot be established. A successful scrape with all pushed data expired still returns the upstream process metrics. An unavailable or invalid JSON API response fails the scrape with HTTP 502.

## Compatibility and verification

Compare direct and proxied scrapes from a pinned upstream release. Verify partial POSTs, same-value refreshes, empty POSTs, full replacements, the exact TTL boundary, overlapping group labels, concurrent pushes and upstream failures. Exercise negotiated exposition formats and content encodings, including histogram families, and compare the decoded samples. Record supported combinations after testing. Verify resource use and latency under concurrent scrapes.

## Upstream references

- [Pushgateway API and grouping semantics](https://github.com/prometheus/pushgateway#api)
- [Metric family and timestamp storage](https://github.com/prometheus/pushgateway/blob/fc4e3059/storage/diskmetricstore.go)
