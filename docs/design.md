# Scrape-time expiration

## Scope

The purpose of this project is to provide logical TTL through a proxy, without physically deleting metrics from Pushgateway.

The proxy serves Prometheus scrapes from a configured Pushgateway. Clients continue to write directly to Pushgateway. Filtering affects only the scrape response. Pushgateway retains its stored metrics. The design applies to standalone and sidecar deployments.

## Architecture

```mermaid
sequenceDiagram
    participant P as Prometheus

    box rgb(180, 210, 240) Project Scope
        participant T as pushgateway-ttl-proxy
    end

    participant G as Pushgateway
    participant C as Push Clients

    C->>G: Push metrics

    P->>T: GET /metrics
    activate T

    T->>G: ① GET /api/v1/metrics
    G-->>T: JSON with time_stamp

    Note over T: Identify expired metrics

    T->>G: ② GET /metrics
    G-->>T: Original metrics

    Note over T: Filter expired metrics

    T-->>P: Filtered metrics
    deactivate T
```

## Implementation policy

Keep the implementation to the minimum necessary to provide TTL, using the Go standard library and upstream Prometheus libraries.

## Freshness

Use the stored metric family's `time_stamp` within its push group in `GET /api/v1/metrics`. A family expires when its age is greater than or equal to the configured TTL. All samples written as part of that family in the group share its expiry. Capture the proxy's clock when it receives the scrape request. Use that time for every TTL comparison in the scrape.

With a 60-second TTL, posting family A at second 0 and family B to the same group at second 30 leaves only B visible at second 60. At second 90 both are expired. Posting A again with the same value refreshes A. An empty POST leaves the freshness of existing data unchanged. PUT replaces the group's contents according to Pushgateway semantics.

The proxy therefore provides per-family TTL within each push group. It does not expire individual samples or whole groups.

### Why family write timestamps

The proxy does not see writes, because clients push directly to Pushgateway. The write time must come from Pushgateway's stored state. Each signal Pushgateway exposes was considered:

- Sample timestamps cannot carry the write time. Pushgateway [rejects pushes with timestamps](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L223-L246), and Prometheus assigns the scrape time to pushed samples.
- `push_time_seconds` is per group. Pushgateway [rewrites it on every successful write to the group](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L297). Expiring by it would let a POST of one family refresh every other family in the group.
- Value changes cannot detect a same-value push, and tracking them would make the proxy stateful.
- Each stored family has its own write time. A write request [stamps only the families it contains](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L303-L308) with the [time the push was received](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/handler/push.go#L120-L136). PUT first [deletes the group's other families](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L288-L295). The query API exposes this value as the family's [`time_stamp`](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/api/v1/api.go#L124-L147). It is not part of the `/metrics` exposition.

The behaviors in the example above follow directly from this storage model. Because the timestamp is available only from the query API, each scrape reads Pushgateway twice, as described below.

`push_time_seconds` and `push_failure_time_seconds` are stored as families with their own timestamps. The proxy never expires them, so a group whose data has all expired still shows when it was last pushed.

### Clocks

`time_stamp` comes from Pushgateway's clock and is compared with the proxy's clock. Any skew between the two hosts shifts the effective TTL. A sidecar deployment shares the node's clock.

## Upstream reads

1. On receipt of a scrape, fetch and validate `GET /api/v1/metrics` from Pushgateway. If the request fails or the response is invalid, return HTTP 502.
2. For each expired pushed family in its group, record the identities of its samples using the family name and complete sample labels. Compare labels independently of order. Freeze this exclusion set for the request.
3. Fetch upstream `GET /metrics` and serve its payload, omitting only matching entries. Apply the decision to the entire histogram or summary for a matching label set. Pass through identities absent from the exclusion set, including newly added series.

Always pass through Pushgateway's own process metrics and its generated `push_time_seconds` and `push_failure_time_seconds` when upstream exposes them, including after every pushed data family in a group has expired. The filter uses only family write timestamps for freshness.

### Writes between the two reads

Test with a barrier between the upstream requests. Start with an expired sample X, let the proxy finish its JSON read, then push X again and add a new label set Y before serving the metrics response. This scrape omits X, even if its value changed, and returns Y. A subsequent scrape shows X if its refresh is within TTL. Also test a family just inside its TTL at request receipt that crosses the boundary during the reads: this scrape still includes it.


## Compatibility and verification

At the start of implementation, select one stable release of official Prometheus Pushgateway and record its exact tag in the integration tests. Use direct scrapes of that release as the reference for the first proxy release. Use k0s as a deployment test environment.

Run direct and proxied scrapes with identical Accept and Accept-Encoding headers against the same pushed dataset. Compare negotiated formats and content encodings, then compare decoded metrics, allowing for upstream process metrics that change between scrapes. Ignore sample ordering and differences in compressed bytes. With all data fresh, preserve every series. With expired data, the only omissions should be the matching expired samples.

Test the same family name in two groups: with a 60-second TTL, push backup_files for cp-1 at second 0 and for cp-2 at second 30. At second 60, only the cp-2 sample should remain in that family, with its original value, labels and type.

Verify partial POSTs, same-value refreshes, empty POSTs, full replacements, the exact TTL boundary, overlapping group labels, concurrent pushes and upstream failures. Exercise negotiated exposition formats and content encodings, including histogram families, and compare the decoded samples. Record supported combinations after testing. Verify resource use and latency under concurrent scrapes.

## Upstream references

- [Pushgateway API and grouping semantics](https://github.com/prometheus/pushgateway#api)
- [Metric family and timestamp storage](https://github.com/prometheus/pushgateway/blob/fc4e3059/storage/diskmetricstore.go)
