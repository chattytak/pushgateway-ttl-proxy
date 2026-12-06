# Scrape-time expiration

## Scope

The proxy serves Prometheus scrapes from a configured Pushgateway. Clients continue to write directly to Pushgateway. Filtering affects only the scrape response. Pushgateway retains its stored metrics. The design applies to standalone and sidecar deployments.

## Freshness

Use the stored metric family's `time_stamp` within its push group in `GET /api/v1/metrics`. A family expires when its age is greater than or equal to the configured TTL. All samples written as part of that family in the group share its expiry. Capture the proxy's clock when it receives the scrape request. Use that time for every TTL comparison in the scrape.

With a 60-second TTL, posting family A at second 0 and family B to the same group at second 30 leaves only B visible at second 60. At second 90 both are expired. Posting A again with the same value refreshes A. An empty POST leaves the freshness of existing data unchanged. PUT replaces the group's contents according to Pushgateway semantics.

## Upstream reads

1. On receipt of a scrape, fetch and validate `GET /api/v1/metrics` from Pushgateway. If the request fails or the response is invalid, return HTTP 502.
2. For each expired pushed family in its group, record the identities of its samples using the family name and complete sample labels. Compare labels independently of order. Freeze this exclusion set for the request.
3. Fetch upstream `GET /metrics` and serve its payload, omitting only matching entries. Apply the decision to the entire histogram or summary for a matching label set. Pass through identities absent from the exclusion set, including newly added series.

Always pass through Pushgateway's own process metrics and its generated `push_time_seconds` and `push_failure_time_seconds` when upstream exposes them, including after every pushed data family in a group has expired. The filter uses only family write timestamps for freshness.

### Writes between the two reads

Test with a barrier between the upstream requests. Start with an expired sample X, let the proxy finish its JSON read, then push X again and add a new label set Y before serving the metrics response. This scrape omits X, even if its value changed, and returns Y. A subsequent scrape shows X if its refresh is within TTL. Also test a family just inside its TTL at request receipt that crosses the boundary during the reads: this scrape still includes it.


## Compatibility and verification

Compare direct and proxied scrapes from a pinned upstream release. Verify partial POSTs, same-value refreshes, empty POSTs, full replacements, the exact TTL boundary, overlapping group labels, concurrent pushes and upstream failures. Exercise negotiated exposition formats and content encodings, including histogram families, and compare the decoded samples. Record supported combinations after testing. Verify resource use and latency under concurrent scrapes.

## Upstream references

- [Pushgateway API and grouping semantics](https://github.com/prometheus/pushgateway#api)
- [Metric family and timestamp storage](https://github.com/prometheus/pushgateway/blob/fc4e3059/storage/diskmetricstore.go)
