# Scrape-time expiration

## Scope

The purpose of this project is to provide logical TTL through a proxy, without physically deleting metrics from Pushgateway.

The proxy serves Prometheus scrapes from a configured Pushgateway. Clients continue to write directly to Pushgateway. Filtering affects only the scrape response. Pushgateway retains its stored metrics. The design applies to standalone and sidecar deployments.

Deleting groups that are no longer pushed is out of scope. It would make the proxy write to Pushgateway, need write credentials, and lose pushes that arrive between a read and a `DELETE`. Separate tools delete groups by the age of `push_time_seconds`, and the README explains how to combine one with the proxy: with an age limit of at least the TTL, deletion removes only groups whose families are already hidden, because a successful write sets `push_time_seconds` to the same time as the `time_stamp` of the families it writes.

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

    T->>G: ② GET /metrics (protobuf, unescaped names)
    G-->>T: Stored metric families

    Note over T: Omit expired samples

    Note over T: Encode per Prometheus's Accept

    T-->>P: Filtered metrics
    deactivate T
```

### Components and libraries

The proxy's own code is the expiry decision and filter, and the glue between upstream libraries. Everything that parses, validates, renders or escapes data from outside comes from the Go standard library or the Prometheus libraries that Pushgateway and Prometheus themselves use:

```mermaid
flowchart LR
    S([Prometheus<br/>scraper])
    G([Pushgateway])
    OUT([stderr])

    subgraph proxy [pushgateway-ttl-proxy]
        direction LR

        subgraph ingress [Ingress: requests from scrapers]
            direction TB
            WEB["net/http server<br/>+ exporter-toolkit web<br/>listen, TLS, basic auth, rate limit"]:::upstream
            ROUTE["proxy<br/>routing, 405 and 404,<br/>steps of a scrape"]:::own
            NEG["client_golang promhttp<br/>Accept, Accept-Encoding, name[]<br/>render and compress"]:::upstream
        end

        subgraph core [Expiry]
            direction TB
            EXP["expiry<br/>freshness decision<br/>and filter"]:::own
        end

        subgraph egress [Egress: reads from Pushgateway]
            direction TB
            PG["pushgateway<br/>fixed URLs and headers,<br/>query API validation"]:::own
            HC["common/config<br/>HTTP client, http_config"]:::upstream
            JSON["encoding/json<br/>query API"]:::stdlib
            PB["common/expfmt + client_model<br/>protobuf /metrics"]:::upstream
        end

        subgraph startup [Startup and signals]
            direction TB
            MAIN["main<br/>assembly, flag checks,<br/>signals, reload"]:::own
            FLAGS["kingpin + exporter-toolkit<br/>+ promslog flag helpers"]:::upstream
        end

        subgraph metrics [Own metrics]
            direction TB
            SELF["selfmetrics<br/>metric definitions"]:::own
            REG["client_golang registry<br/>and collectors"]:::upstream
        end

        subgraph logs [Logs: one path for every record]
            direction TB
            LOG["logging<br/>length bound"]:::own
            SLOG["common/promslog + log/slog<br/>levels, format, escaping"]:::upstream
        end
    end

    S -- GET --> WEB --> ROUTE
    ROUTE -- "query API, then /metrics" --> PG
    PG --> HC -- GET --> G
    G -. JSON .-> JSON -.-> PG
    G -. protobuf .-> PB -.-> PG
    PG -. "groups, families" .-> EXP
    ROUTE --> EXP
    EXP -- "remaining families" --> NEG -- response --> S
    ROUTE -- record --> SELF --> REG
    MAIN --> FLAGS
    MAIN -- "assemble, listen" --> WEB

    MAIN -- log --> LOG
    WEB -- "log: ErrorLog, exporter-toolkit" --> LOG
    ROUTE -- "log: upstream failures, debug summary" --> LOG
    NEG -- "log: ErrorLog" --> LOG
    HC -- "log: standard log package, redirected by slog.SetDefault" --> LOG
    LOG --> SLOG --> OUT

    classDef own fill:#ffe0b2,stroke:#e65100,color:#000
    classDef upstream fill:#bbdefb,stroke:#0d47a1,color:#000
    classDef stdlib fill:#e0e0e0,stroke:#424242,color:#000
    linkStyle 0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16 stroke:#212121,stroke-width:2.5px
    linkStyle 17,18,19,20,21,22,23 stroke:#bdbdbd,stroke-width:1px,stroke-dasharray:3 3
```

Orange boxes are the proxy's own code, blue boxes are Prometheus libraries, and grey boxes are the Go standard library. Thick lines carry requests, data and the proxy's own metrics. Thin grey dashed lines are log records: every part that logs, including the libraries and the standard `log` package, writes through the one bounding handler into `promslog`.

| Part | Upstream code that does the work | The proxy's own code |
|---|---|---|
| Listening, TLS, authentication, rate limits | `net/http`, `prometheus/exporter-toolkit`, as in Pushgateway | Sets `ReadHeaderTimeout` |
| Routing | | `internal/proxy`: the endpoint table, 405 and 404 |
| Reading the scraper's request | `client_golang/promhttp`, as in Pushgateway: Accept, Accept-Encoding and `name[]` | None. The proxy reads no request header or parameter itself |
| Requests to Pushgateway | `prometheus/common/config` HTTP client, configured by `http_config` as in Prometheus | `internal/pushgateway`: the three fixed URLs and headers, and the classification of failures |
| Query API | `encoding/json` | The validation of the fields that freshness depends on |
| `/metrics` | `prometheus/common/expfmt` and `client_model`: protobuf decoding and name validation | Checks the content type |
| Expiry | | `internal/expiry`: identities, the freshness decision and the filter |
| Rendering the response | `client_golang/promhttp.HandlerFor` with Pushgateway's options: formats, escaping, compression | Hands it the remaining families |
| Logs | `prometheus/common/promslog` on `log/slog`, as in Pushgateway: levels, formats, escaping | `internal/logging`: the length bound |
| Flags | `kingpin` with the helpers from exporter-toolkit and promslog, as in Pushgateway | The proxy's own flags and their validation |
| Own metrics | `client_golang` registry and the Go, process and build-info collectors | `internal/selfmetrics`: the proxy's metric definitions |
| Version | `prometheus/common/version`, as in Pushgateway | None |

A flaw in any upstream part is fixed upstream and reaches the proxy through a dependency update, as described in [Threat model](#threat-model).

## Pushgateway's data model

The proxy's behavior follows from how Pushgateway stores pushes and how it exposes them in two different shapes. This section names the parts and shows which time applies to which part. The rest of this document uses these terms.

### Stored shape: groups, families and metrics

A push goes to a URL such as `/metrics/job/backup/instance/cp-1`. The labels in that path are the grouping key, and every push to the same grouping key lands in the same group. Within a group, Pushgateway stores one entry per metric family name, and each entry records when it was last written. The query API, `GET /api/v1/metrics`, returns this shape:

```
Pushgateway store
│
├─ group {job="backup", instance="cp-1"}            ← grouping key from the push URL
│   │
│   ├─ family backup_files                time_stamp = T1   ← last write of this family to this group
│   │   ├─ metric {instance="cp-1", job="backup", region="jp"}  42
│   │   └─ metric {instance="cp-1", job="backup", region="us"}   7
│   │
│   ├─ family backup_duration_seconds     time_stamp = T2
│   │   └─ metric {instance="cp-1", job="backup"}  3.5
│   │
│   ├─ family push_time_seconds           time_stamp = T2   ← generated by Pushgateway
│   │   └─ metric {instance="cp-1", job="backup"}  T2 as Unix seconds
│   │
│   └─ family push_failure_time_seconds   time_stamp = T1   ← generated by Pushgateway
│       └─ metric {instance="cp-1", job="backup"}  0, or the last failed write as Unix seconds
│
└─ group {job="backup", instance="cp-2"}
    ├─ family backup_files                time_stamp = T3
    │   └─ metric {instance="cp-2", job="backup"}  9
    ├─ family push_time_seconds           time_stamp = T3
    └─ family push_failure_time_seconds   time_stamp = T3
```

In this example, the group `cp-1` received `backup_files` at T1 and later a POST of only `backup_duration_seconds` at T2. The POST refreshed `push_time_seconds` for the whole group but left the `time_stamp` of `backup_files` at T1. `push_failure_time_seconds` is created with the value 0 at the group's first write and changes only when a write fails. These times were confirmed against Pushgateway v1.11.5.

- A metric is one label set within a family. A histogram or summary is one metric, however many buckets or quantiles it has. Its labels are the body labels with the grouping labels set on top, plus an empty `instance` label when none is given, as described in [Sample identities](#sample-identities). This document also calls a metric a sample.
- Metrics carry no timestamps of their own. Pushgateway rejects pushes that contain them.

### Exposed shape: families merged by name

`GET /metrics`, which Prometheus scrapes, has no groups. It merges every group's families of the same name into one family:

```
GET /metrics
│
├─ family backup_files
│   ├─ {instance="cp-1", job="backup", region="jp"}  42   ← from group cp-1, written at T1
│   ├─ {instance="cp-1", job="backup", region="us"}   7   ← from group cp-1, written at T1
│   └─ {instance="cp-2", job="backup"}                9   ← from group cp-2, written at T3
├─ family backup_duration_seconds
│   └─ {instance="cp-1", job="backup"}  3.5                ← from group cp-1, written at T2
├─ family push_time_seconds
│   ├─ {instance="cp-1", job="backup"}  …
│   └─ {instance="cp-2", job="backup"}  …
├─ family push_failure_time_seconds  …
└─ Pushgateway's own metrics: go_*, process_*, pushgateway_*   ← no group, never expire
```

The write times exist only in the stored shape. The proxy therefore decides expiry in the stored shape and removes metrics from the exposed shape. It matches the two by identity: the family name and the complete label set of a metric, which Pushgateway keeps unique across the whole store.

### Which time applies to what

| Time | Comes from | Covers | Used by the proxy |
|---|---|---|---|
| A family's `time_stamp` | Pushgateway's clock, when it received the last write that contained the family. Only in the query API | One family in one group, and every metric written as part of it | Yes: its age decides expiry |
| `push_time_seconds` | Pushgateway, on every successful write to the group | The whole group | No. Passed through, never expired |
| `push_failure_time_seconds` | Pushgateway: 0 at the group's first write, then the time of each failed write | The whole group | No. Passed through, never expired |
| Receipt time | The proxy's clock, once, when a scrape request arrives | Every family judged in that scrape | Yes: the age is the receipt time minus `time_stamp` |
| Scrape timestamp | Prometheus, when it ingests the scrape | Every sample it stores | No |

A family expires when the receipt time minus its `time_stamp` is at least the TTL. The whole family in that group expires together, and the same family name in another group, or another family in the same group, is judged by its own `time_stamp`.

## Implementation policy

Keep the implementation to the minimum necessary to provide TTL, using the Go standard library and upstream Prometheus libraries.

The proxy's reads from Pushgateway and the responses it serves are built from the libraries that Pushgateway and Prometheus used before the proxy stood between them, so that the proxy stays as transparent as possible and compatible with both the server and the client. The proxy depends on those libraries only through their interfaces, not on details such as the wording of their messages, so that an update or change to a library can be taken from upstream quickly.

Get upstream behavior by calling the upstream libraries. Do not reimplement what they provide by copying their code: copied code does not receive upstream fixes and breaks the rule that a dependency update brings the proxy up to date. A file that nevertheless contains code derived from a Prometheus project states its origin and the changes made, and keeps the original copyright notice, as the Apache License requires.

The repository's `NOTICE` covers the project itself and code derived from Prometheus projects. Release artifacts embed their dependencies, so each release ships a `NOTICE` that also carries the notices of the dependencies it includes.

The one exception is `github.com/alecthomas/kingpin/v2` for command-line flags. The flag helpers in `prometheus/exporter-toolkit` and `prometheus/common/promslog` require it. Using them keeps the proxy's flags identical to Pushgateway's in names, defaults and parsing, and lets upstream changes to those flags arrive with a dependency update.

The repository follows the Go layout for [a command with supporting packages](https://go.dev/doc/modules/layout): `main.go` in the root declares `package main`, and all other packages live under `internal/`. The project offers no Go API, and other modules cannot import its packages.

The project builds with the latest stable Go release. The `go` directive in `go.mod` follows what the dependencies require.

Version information comes from `version` in `prometheus/common`, as in Pushgateway. It is set at build time, printed by `--version` and exposed as `pushgateway_ttl_proxy_build_info`.

### Errors

1. A package defines its own error type only when its callers must act on the kind of failure, such as choosing a response status, a metric label or how to log it. A failure that is only reported is returned as a plain error, wrapping the original error when context is added.
2. The package that detects a failure defines its error type, and its functions return every failure they report to their callers as that type, with any lower-level error wrapped inside as the cause. A caller then never receives an error whose kind it cannot tell.
3. An error type carries only what its callers need to decide what to do: what was attempted and a kind of failure from a fixed set. Data that an attacker controls stays inside the wrapped error, so that callers can keep it to `debug` logging as the [threat model](#threat-model) requires.
4. Callers tell errors apart by type, with `errors.As`, never by their text. An error that is not of the expected type is treated as a failure of unknown kind, in the most conservative way.
5. Errors from a library are told apart only by the types and values that the library documents, never by their wording.

## Configuration

### TTL

`--ttl` is required. The proxy refuses to start without it, so expiry is never disabled by omission.

The value uses Go duration syntax, as parsed by [`time.ParseDuration`](https://pkg.go.dev/time#ParseDuration): for example `90s`, `2m` or `1h30m`. There is no day unit, so one day is `24h`. A number without a unit is rejected, except `0`.

`--ttl=0` disables expiry. The proxy then serves everything Pushgateway stores, as a direct scrape would. A negative value is rejected at startup.

One TTL applies to every family. Different TTLs for different jobs are achieved by running one proxy per TTL and selecting each job's series from one of them with `metric_relabel_configs` in Prometheus, as the README shows. Overrides inside the proxy were considered and are not planned ([#27](https://github.com/chattytak/pushgateway-ttl-proxy/issues/27)):

- The finest useful unit is the family within a group, since all its metrics share one write time. The freshness decision already looks up the TTL for each family from its group's labels and its name, and finer lookup would bring no benefit.
- Rules that Prometheus users can read would reuse `relabel_config` from `prometheus/prometheus` or the matchers of Alertmanager's routes. Both live in large modules, `prometheus/common` has no matching logic, and copying the code goes against the [implementation policy](#implementation-policy).
- A TTL is mostly needed when the senders are not fully under control, and users who know their senders well enough to write finer rules can delete stale groups instead.

### Pushgateway connection

The upstream flags mirror Pushgateway's own flags, so their values can be copied from Pushgateway's command line:

| Proxy flag | Pushgateway flag | Default |
|---|---|---|
| `--pushgateway.url` | none: scheme, host and port only, without a path | required |
| `--pushgateway.route-prefix` | `--web.route-prefix` | empty |
| `--pushgateway.telemetry-path` | `--web.telemetry-path` | `/metrics` |

The proxy builds upstream paths the way Pushgateway registers them: the metrics path joins the route prefix and the telemetry path, and `/api/v1/metrics` and `/-/ready` follow the route prefix. When Pushgateway's `--web.route-prefix` is unset, Pushgateway takes the prefix from the path of `--web.external-url`. Set `--pushgateway.route-prefix` to the prefix in effect.

`--pushgateway.timeout` bounds all upstream requests of one scrape. It uses Go duration syntax, must be positive, and defaults to 10 seconds, the same as Prometheus's default scrape timeout. When it expires, the scrape fails with 504. The proxy does not read `X-Prometheus-Scrape-Timeout-Seconds`, because that would interpret client input. A later release may honor it behind an opt-in flag.

`--pushgateway.http-config-file` optionally names a YAML file in the format of Prometheus's `http_config`, loaded with the `HTTPClientConfig` type from `prometheus/common`. It covers TLS, custom CAs, client certificates and basic authentication for a protected Pushgateway, with secrets read from files. No new configuration format is introduced.

The proxy never retries an upstream request. The next scrape is the retry. Retrying inside the proxy would lengthen scrapes and multiply load on Pushgateway when it is already struggling.

Upstream responses have no size limit. A limit would turn a large but valid store into failed scrapes.

The HTTP client comes from `prometheus/common` with the `http_config` defaults whether or not a file is given, so adding a file changes only what the file sets. It reuses connections and closes idle ones after five minutes.

### Listening

The listening flags also mirror Pushgateway's:

| Proxy flag | Pushgateway flag | Default |
|---|---|---|
| `--web.listen-address` | `--web.listen-address` | `:10091` |
| `--web.route-prefix` | `--web.route-prefix` | empty |
| `--web.telemetry-path` | `--web.telemetry-path` | `/metrics` |

`--web.telemetry-path` must start with `/` and must not equal `/-/healthy`, `/-/ready` or `/proxy/metrics` under the route prefix. The proxy refuses to start otherwise.

Pushgateway listens on `:9091` by default, so the proxy cannot share that port as a sidecar. Port 10091 is not listed in the [Prometheus default port allocations](https://github.com/prometheus/prometheus/wiki/Default-port-allocations) as of November 2026, and it avoids 9092, which that list keeps unallocated because of Kafka. The project does not register a port there.

Pushgateway gets its listening flags from `prometheus/exporter-toolkit`, and so does the proxy. This adds `--web.config.file`, which enables TLS and basic authentication on the listening side in the same format as Pushgateway and the exporters, and `--web.systemd-socket` on Linux. `--web.listen-address` can be repeated to listen on several addresses.

When users are configured, exporter-toolkit [wraps the whole server handler](https://github.com/prometheus/exporter-toolkit/blob/v0.21.0/web/tls_config.go#L434-L454) and [requires basic authentication on every path](https://github.com/prometheus/exporter-toolkit/blob/v0.21.0/web/handler.go#L137-L197), including `/-/healthy`, `/-/ready` and `/proxy/metrics`. Pushgateway behaves the same way. Probes then need credentials.

Log flags come from `promslog` in the same way. These helpers register flags with `kingpin`, which Pushgateway also uses.

Unlike Pushgateway, the proxy sets `ReadHeaderTimeout` on its HTTP server to a fixed 10 seconds, so a client that sends headers slowly cannot hold a connection indefinitely. Normal scrapers send their headers at once and see no difference. The header size limit stays at the Go default.

## HTTP endpoints

The proxy is read-only. It serves what scrapers need from Pushgateway, plus its own metrics:

| Path | Methods | Behavior |
|---|---|---|
| `--web.telemetry-path` (default `/metrics`) | GET | Pushgateway's metrics with expired samples omitted |
| `/-/healthy` | GET | 200 while the proxy can respond. Does not contact Pushgateway |
| `/-/ready` | GET | 200 if Pushgateway's `/-/ready` returns 200 within `--pushgateway.timeout`, otherwise 503, including when Pushgateway is unreachable or times out |
| `/proxy/metrics` | GET | The proxy's own metrics. See [Observability](#observability) |

All paths are under `--web.route-prefix`, as in Pushgateway.

`/-/ready` reports whether Pushgateway, the proxy's one dependency, is available, as Kubernetes [recommends for readiness probes](https://kubernetes.io/docs/concepts/workloads/pods/probes/) when an app depends on a back-end service. `/-/healthy` checks only the proxy, as a liveness probe should, so a Pushgateway outage never restarts the proxy.

`/-/ready` does not reflect data that the proxy cannot handle, such as a query API response that fails validation. Such data makes every proxy reading the same Pushgateway fail alike, so marking them unready would leave no healthy Pod to send traffic to. In a sidecar deployment it would also cut off pushes, including the deletion that removes the data. Failed scrapes remain visible as `up` of 0 in Prometheus, in the proxy's log and in its own metrics.

Any other method on any path returns 405 with `Allow: GET` and a body stating that the proxy is read-only and that pushes go to Pushgateway. GET on any other path returns 404. HEAD is not served either: Pushgateway registers its routes for GET only and [answers other methods with 405](https://github.com/julienschmidt/httprouter/blob/v1.3.0/router.go#L431-L439), and HEAD could not report the status of a scrape without performing it. This covers Pushgateway's push API, its web UI, `/api/v1/*`, `/debug/pprof/*` and `/-/quit`. The web UI embeds stored data that cannot be filtered and offers deletion. Anyone who needs these goes to Pushgateway directly.

Requests from scrapers never reach Pushgateway. The proxy's upstream requests use fixed paths and headers. Client input is interpreted only by the client library's handler, which reads the Accept and Accept-Encoding headers and the `name[]` query parameter.

A later release may serve `GET /api/v1/metrics` with expired families removed, because TTL has a clear meaning there. Before adding it, check whether API clients depend on reading `/api/v1/status` first. Paths that would only relay Pushgateway's internals, such as `/api/v1/status`, stay unserved. Information about the proxy itself uses paths that do not overlap Pushgateway's, so a client expecting Pushgateway's response never receives a different shape.

## Observability

Failures are noticed, and their severity and duration judged, through metrics and readiness. Logs are for finding out what happened once a failure has been noticed.

- A failed scrape is reported to the scraper with a status code, 502 or 504, and a short fixed message. Prometheus records it as a failed scrape and sets `up` to 0 for the job.
- The proxy's own metrics count the upstream requests by request and result, with their durations, and the expired families and metrics. They show which upstream read fails and how often.
- `/-/ready` follows Pushgateway's readiness, so that Kubernetes and similar systems stop sending requests to the proxy while Pushgateway is not ready.
- Logs use these levels:
  - `error`: the proxy itself cannot do its job and the operator must act, such as an invalid configuration, a failure to listen or a failed reload.
  - `warn`: the proxy keeps running, but one operation failed for a cause outside it that may not recur at the next one, such as a failed read from Pushgateway or a failure to write a scrape response.
  - `info`: milestones in the proxy's life, such as startup, configuration, shutdown and a successful reload.
  - `debug`: per-request details, and data that an attacker controls.
- Why Pushgateway failed is found out on Pushgateway, from its logs and probes. The proxy cannot fix it, and its logs record only the failure as the proxy saw it.

### Logs

Logging uses `promslog` from `prometheus/common` with the same flags and defaults as Pushgateway: `--log.level` (`debug`, `info`, `warn` or `error`, default `info`) and `--log.format` (`logfmt` or `json`, default `logfmt`).

- At startup, the proxy logs its version and effective configuration, excluding secrets from the HTTP client configuration.
- A per-scrape summary, such as the number of expired families and the time taken, is logged only at `debug`. Scrapes arrive every few seconds per Prometheus server, and logging each one at `info` would flood the log.

### Metrics

Prometheus already records `up` and `scrape_duration_seconds` for the proxied scrape. The proxy's own metrics add what only the proxy knows:

- `pushgateway_ttl_proxy_build_info` and the standard Go and process metrics.
- Upstream requests by request (`query_api`, `metrics`, `ready`) and result (`success`, `error`, `timeout`), as the counter `pushgateway_ttl_proxy_upstream_requests_total` and the histogram `pushgateway_ttl_proxy_upstream_request_duration_seconds`. The duration includes reading and decoding the response. A request canceled because the scraper disconnected counts as `error`. These show whether the proxy or Pushgateway is slow and which failure occurred.
- `pushgateway_ttl_proxy_last_scrape_expired_families` and `pushgateway_ttl_proxy_last_scrape_expired_metrics`: the numbers of families, counted per group, and metrics expired in the most recent scrape that read the query API. A histogram or summary counts as one. A high count for live jobs suggests a TTL that is too short.

They are served at `/proxy/metrics` under `--web.route-prefix`, on the same listener. Prometheus scrapes them as a separate job by setting `metrics_path`. The path does not overlap Pushgateway's routes and stays outside `/-/`, which Pushgateway uses for its own lifecycle endpoints.

The proxy's metrics live in their own registry. They never appear in the proxied metrics, and Pushgateway's metrics never appear at `/proxy/metrics`.

This layout differs from common Prometheus practice. Exporters such as blackbox_exporter and snmp_exporter serve their own metrics at `/metrics` and the data they fetch at another path, and kube-state-metrics serves its own metrics at `/metrics` on a separate port. The proxy keeps the proxied data at `/metrics` so that it can replace a Pushgateway scrape target without changing `metrics_path`. It cannot mix its own metrics into that output as Pushgateway does, because the proxied data already contains Pushgateway's `go_*` and `process_*` metrics, and the proxy's would duplicate them without any distinguishing label. A separate port would need a second set of listener, TLS and authentication flags beyond those exporter-toolkit registers.

## Lifecycle

At startup, the proxy validates its flags and configuration files and exits on any error. It starts even if Pushgateway is unreachable. `/-/ready` reports that state.

On SIGTERM or SIGINT, the proxy stops accepting connections, waits for scrapes in progress for up to `--pushgateway.timeout`, and exits. No scrape in progress can wait on Pushgateway longer than that.

On SIGHUP, the proxy rereads `--pushgateway.http-config-file`. If the file is invalid, it logs the error and keeps the previous configuration. Flags cannot change without a restart. exporter-toolkit reads `--web.config.file` on every request, so listener TLS and authentication changes need no signal.

## Compatibility promises

Releases follow Semantic Versioning for what the proxy itself defines:

- Flag names, meanings and defaults.
- TTL semantics: per-family expiry within each group and `--ttl=0` as no expiry.
- The proxy's own HTTP behavior: the endpoint table, 405 and 404 responses, and error statuses.
- The names and labels of the proxy's own metrics.

Changing any of these requires a new major version. The proxied content and the negotiation of formats, escaping and encodings come from Pushgateway and the Prometheus libraries and are outside these promises.

## Threat model

Anyone who can push to Pushgateway controls metric names, label values and family contents. The proxy treats everything it reads from Pushgateway as untrusted input: it validates the query API response strictly, never interprets pushed content beyond identities and timestamps, and passes no client input upstream.

The ground rule is that running the proxy must not carry more risk than running Pushgateway and the Prometheus libraries it is built from. Where an upstream library already handles untrusted input, the proxy relies on it and adds no sanitization of its own:

- Requests from scrapers are parsed by Go's `net/http` and exporter-toolkit. The headers and query parameters the proxy uses are interpreted only by the client library's handler, as in Pushgateway. The proxy does not validate, rewrite or reject request URIs, headers or values beyond that.
- Data from Pushgateway is decoded by `encoding/json` and `prometheus/common/expfmt`. Apart from the validation that freshness depends on, described in [Errors](#errors), the proxy does not sanitize metric names, label values or help text.
- Every log record goes through `promslog`, including those of the HTTP server, the client library's handler and exporter-toolkit, and the standard `log` package's output, which `slog.SetDefault` redirects. Its logfmt and JSON output escape the message and every attribute value, so logged data cannot break a line or forge a field. The proxy does not encode logged values itself, and it has no access log, so request URIs and headers are not logged.
- The proxy logs structured records, whose message and attributes are separate. Data that an attacker controls, such as pushed content or what a connecting client sends, is never part of a message and is logged only at `debug`, as an attribute.
- Unstructured lines that a library hands over with data already embedded are logged as the library wrote them, because removing the data from them would depend on the library's wording, which the proxy does not couple to.
- Length is the exception. `slog` writes values in full, and with `debug` logging the proxy logs data from Pushgateway on every failed scrape, so unbounded values would let anyone who can push grow the log by the size of what they pushed, at every scrape. Pushgateway logs pushed data only when a push arrives, not at every scrape, so this is a risk the proxy adds. One handler in front of `promslog` cuts the message and every attribute value of every record to 1,024 bytes before escaping and marks the cut. A line is therefore bounded by its fixed number of attributes. Errors from parsing the command line are printed before logging starts and contain only the operator's input.

A flaw in this handling is fixed in the upstream project and reaches the proxy through a dependency update, not through a workaround in the proxy's code.

## Freshness

Use the stored metric family's `time_stamp` within its push group in `GET /api/v1/metrics`. A family expires when its age is greater than or equal to the configured TTL. A TTL of 0 disables expiry. All samples written as part of that family in the group share its expiry. Capture the proxy's clock when it receives the scrape request. Use that time for every TTL comparison in the scrape.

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

`time_stamp` comes from Pushgateway's clock and is compared with the proxy's clock. Any skew between the two hosts shifts the effective TTL. A `time_stamp` later than the receipt time gives a negative age, so the family is fresh. A sidecar deployment shares the node's clock.

### Pushgateway restarts

With `--persistence.file`, Pushgateway [writes the store, including each family's write time](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L398-L415), and [reads it back unchanged at startup](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L429-L445). `time_stamp` is the same before and after a restart. If Pushgateway was down for longer than the TTL, restored families are already expired when it comes back, which reflects that nothing was pushed in the meantime.

## Upstream reads

1. On receipt of a scrape, fetch and validate `GET /api/v1/metrics` from Pushgateway. If the request fails or the response is invalid, fail the scrape as described in [Errors](#errors).
2. For each expired pushed family in its group, record the identities of its samples using the family name and complete sample labels. Compare labels independently of order, and ignore labels with an empty value, which Prometheus treats as absent. Freeze this exclusion set for the request.
3. Fetch upstream `GET /metrics` as delimited protobuf with unescaped names (`escaping=allow-utf-8`), regardless of what the scraper accepts. If the request fails or the response cannot be decoded, fail the scrape as described in [Errors](#errors).
4. Omit the metrics that match the exclusion set. A histogram or summary is one metric per label set, so the decision applies to it as a whole. Pass through identities absent from the exclusion set, including newly added series.
5. Serve the remaining families with the Prometheus client library's HTTP handler, configured as Pushgateway configures its own `/metrics` handler. The handler negotiates the exposition format, name escaping and content encoding from the scraper's request.

Pushgateway's own process metrics and its generated `push_time_seconds` and `push_failure_time_seconds` are never in the exclusion set, so they always pass through, including after every pushed data family in a group has expired. The filter uses only family write timestamps for freshness.

### Sample identities

A push carries labels in two places: the grouping key in the URL path and the sample labels in the body. Before storing a push, Pushgateway [sets every grouping label on each sample](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L530-L577), [overwriting a body label of the same name](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L268-L273). It adds [an empty `instance` label](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L182-L187) when none is present and sorts the labels. The query API and `/metrics` are both built from these stored labels, so an identity taken from one matches the other without any label merging in the proxy.

Identities are unique across the whole store. Pushgateway [gathers the store with each push applied before accepting it](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L383-L395) and [rejects pushes that would create duplicates](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L193-L199). For example, pushing a sample with `instance="x"` to group `{job="a"}` and the same name without labels to group `{job="a", instance="x"}` yields the same identity, and the second push fails. `/metrics` carries no group information, so the proxy relies on this uniqueness to map an expired family's samples to the scrape output.

Different pushes can produce the same `/metrics` output with different expiry. Pushing `backup_files{region="jp"}` and `backup_files{region="us"}` together to `/metrics/job/backup/instance/cp-1` stores one family write, and both samples expire together. Pushing the `jp` sample to `/metrics/job/backup/instance/cp-1` and an unlabeled `backup_files` to `/metrics/job/backup/instance/cp-1/region/us` stores two groups, and each sample expires with its own group's write. `/metrics` shows the same two samples in both cases. Freshness follows how the data was pushed, not how it looks when scraped.

A pushed family can share its name with one of Pushgateway's own metrics, for example `go_goroutines` when a Go job pushes its client library's default registry. `/metrics` then shows both in [one family, with Pushgateway's help text](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go#L170-L180). The pushed samples carry their group's labels and Pushgateway's own do not, so identities still tell them apart. Only the expired pushed samples are omitted.

With `--push.disable-consistency-check`, duplicates can be stored. Pushgateway then [fails all scrapes while they remain](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L214-L221), so the proxy's metrics read fails and it returns HTTP 502.

### Why protobuf upstream

Protobuf is not one exposition format among several. It is the form Pushgateway stores.

- Pushgateway decodes every push, [protobuf or text](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/handler/push.go#L90-L119), into `dto.MetricFamily`, the Go type generated from Prometheus's protobuf definition, and [stores it unchanged](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/interface.go#L150-L164).
- Pushgateway's `/metrics` [passes the stored families, together with its own process metrics, to the client library's HTTP handler](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/main.go#L107-L121). Every exposition format is rendered from those families on each scrape.
- Delimited protobuf with unescaped names is those families as stored. Other formats are renderings that can drop data. For example, the text format has no representation for native histograms and escapes names that are not valid legacy names.

```
                ┌─ protobuf, unescaped  … the stored families as they are
stored families ┼─ text 0.0.4           … rendered; drops native histograms, escapes names
(dto)           ├─ text 1.0.0           … rendered
                └─ future formats       … rendered from the same families
```

Reading protobuf therefore gives the proxy a copy of the stored families. Names match the query API without escaping rules. Nothing is decoded from a lossy rendering and re-encoded. The proxy then renders the response the same way Pushgateway does, after removing expired samples. A format that Pushgateway adds later is another rendering of the same families. It carries nothing that protobuf lacks, and the proxy serves it once its client library supports it.

The fixed protobuf read applies only between the proxy and Pushgateway. The scraper still receives whatever format its Accept header negotiates, within the formats the proxy's client library supports.

This design depends on two properties of Pushgateway: it stores `dto.MetricFamily`, and it exposes it as protobuf.

### Writes between the two reads

The exclusion set depends only on the query API response and the scrape's receipt time. The metrics read never changes it. If sample X is expired at the first read and is pushed again before the second read, this scrape omits X, even if its value changed. A new label set Y added in between is returned. The next scrape shows X if its refresh is within TTL. A family just inside its TTL at request receipt stays included, however long the reads take.

### Concurrency

Each scrape is handled on its own, with its own receipt time and its own two upstream reads. Concurrent scrapes, for example from a pair of Prometheus servers, are not coalesced: sharing reads would judge one scrape by another's receipt time.

The proxy has no concurrency limit of its own. Operators who need one can use the request rate limit in exporter-toolkit's web configuration file.

Both upstream responses are read completely before filtering, because the client library's handler needs the full list of families. Each scrape in progress therefore holds a decoded copy of Pushgateway's store in memory, and concurrent scrapes hold one each. The proxy's memory grows with the store size and the number of scrapers, like Pushgateway's own rendering of `/metrics`.

The project does not define performance targets for users. CI checks only that the architecture remains viable, as described in [Performance check](#performance-check).

### Errors

Prometheus treats any status other than 200 as a failed scrape and shows the status in the error. The status codes therefore tell a person what failed, not Prometheus what to do.

| Situation | Status |
|---|---|
| Pushgateway is unreachable, returns a status other than 200, or returns a response that cannot be decoded or fails validation | 502 |
| A request to Pushgateway times out | 504 |

503 is used only by `/-/ready`.

Error bodies are short fixed messages, such as `upstream metrics read failed`. Addresses and other details go to the log only, so the proxy does not expose Pushgateway internals.

The proxy completes both upstream reads and the filtering before it writes the first byte of the response. Every upstream failure is therefore reflected in the status code. When the scraper disconnects, the proxy cancels its outstanding upstream requests.

Validation of the query API response is strict for the fields that freshness depends on and ignores everything else:

- The response is invalid if `status` is not `success`, if `data` is missing, if a group has no labels, if a family in a group has a missing or unparsable `time_stamp` or no metrics, or if a sample has no labels.
- In each group, `labels` holds the grouping labels and every other key whose value is a JSON object is a family. Pushgateway writes the families into the same object as `labels`, so a pushed family named `labels` replaces the grouping labels in its response. That response is invalid.
- The metrics response is invalid unless its content type is delimited protobuf, and, if it states a name escaping scheme, the scheme is `allow-utf-8`. Pushgateway releases that predate name escaping state none and send names unescaped.
- Unknown keys, including any that later Pushgateway releases add, are ignored.

An invalid response fails the whole scrape. Guessing would either leak expired data or hide fresh data, while a failed scrape sets `up` to 0 and is noticed.

## Code structure

### Packages

```
main.go                 startup, flags, logging, signals, server assembly
internal/
  expiry/               freshness decision and filtering, pure functions only
  pushgateway/          upstream requests and response decoding
  proxy/                HTTP routing and the steps of one scrape
  selfmetrics/          the proxy's own metrics in their own registry
  logging/              the handler that bounds the length of every log record
```

Dependencies point one way: `main` uses `proxy`, and `proxy` uses `pushgateway`, `expiry` and `selfmetrics`. `pushgateway` also uses `expiry`, whose `Group` type it returns. `main` also uses `logging`. `expiry` and `logging` depend on none of them, and `expiry` has no clock and no network.

`internal/expiry`:

- `Group`: a push group from the query API, reduced to its group labels and, for each family, the name, `time_stamp` and each sample's labels.
- `Identity`: a family name and a label set, comparable regardless of label order. Labels with an empty value are ignored, because Prometheus [treats an empty label value as an absent label](https://prometheus.io/docs/concepts/data_model/#metric-names-and-labels). The same sample yields the same identity whether it comes from the query API or from protobuf.
- `TTLFunc func(groupLabels map[string]string, family string) time.Duration`: the TTL lookup from [Configuration](#ttl). The first release always returns `--ttl`.
- `Expired(groups, now, ttl) (Set, int)`: builds the exclusion set from the query API response and counts the expired families per group. It never includes `push_time_seconds` or `push_failure_time_seconds`, and includes nothing when the TTL is 0.
- `Filter(families, set) families`: removes the metrics in the set and drops families left with no metrics. Pushgateway's `/metrics` never shows an empty family either, because [gathering drops families without metrics](https://github.com/prometheus/client_golang/blob/v1.24.1/prometheus/internal/metric.go#L85-L101).

`internal/pushgateway`:

- `Client` builds the three upstream URLs from `--pushgateway.url`, `--pushgateway.route-prefix` and `--pushgateway.telemetry-path`, and holds a replaceable HTTP client.
- `Session()` takes the current HTTP client once. A scrape makes all its upstream requests through one session, so replacing the client on SIGHUP never splits a scrape between two configurations.
- `Session.QueryAPI(ctx)` reads and validates `/api/v1/metrics` into `expiry.Group` values that keep only what freshness needs: group labels, each family's `time_stamp` and each sample's labels.
- `Session.Metrics(ctx)` reads `/metrics` as delimited protobuf with `escaping=allow-utf-8`.
- `Session.Ready(ctx)` queries `/-/ready`.
- Errors distinguish unreachable, non-200, invalid, timed out and canceled, which map to 502 or 504 and to the result label of the proxy's own metrics. Canceled means the scraper disconnected, so no response is sent. Error messages carry upstream details for the log only.

`internal/proxy` routes the endpoint table, answers 405 and 404, serves `/-/healthy`, `/-/ready` and `/proxy/metrics`, and runs each scrape. A scrape passes its filtered families to `promhttp.HandlerFor` through a gatherer that returns them.

`main.go` parses flags with kingpin, sets up `version`, and `promslog` behind the bounding handler from `logging`, validates `--ttl` and the other flags, assembles the parts, listens with exporter-toolkit's `web.ListenAndServe`, and handles signals.

### Goroutines

| Goroutine | Created by | Count | Role | Ends |
|---|---|---|---|---|
| main | Go runtime | 1 | Flags, validation, assembly, then serving until the listeners close | After shutdown |
| Signals | main | 1 | Reload on SIGHUP, and `Shutdown` on SIGTERM or SIGINT | After shutdown |
| Listener | exporter-toolkit [`ServeMultiple`](https://github.com/prometheus/exporter-toolkit/blob/v0.21.0/web/tls_config.go#L326-L340) | One per `--web.listen-address` | Accepts connections | On `Shutdown` |
| Connection | net/http, one per connection | One per connection | Reads requests and runs the handler. Each scrape runs entirely here, step by step | When the connection closes |
| Upstream connection I/O | net/http client internals | One or more per upstream connection | Reads upstream responses | When idle connections close |

The proxy's own code starts one goroutine besides main, for signals, because exporter-toolkit's `ListenAndServe` blocks its caller until every listener stops. A scrape starts none.

### Steps of one scrape

All steps run in the connection's goroutine, in order:

| Step | Action | Part | On failure |
|---|---|---|---|
| 1 | Take the receipt time from the clock, once | `proxy` | |
| 2 | Bound the request context by `--pushgateway.timeout` | `proxy` | |
| 3 | Take a session with the current upstream HTTP client, once, and use it to the end of the scrape | `pushgateway.Client.Session` | |
| 4 | Read and validate the query API response, and record the request in the proxy's own metrics | `Session.QueryAPI`, `selfmetrics` | 502 or 504 |
| 5 | Build the exclusion set, and record the expired counts | `expiry.Expired`, `selfmetrics` | |
| 6 | Read the metrics as protobuf, and record the request | `Session.Metrics`, `selfmetrics` | 502 or 504 |
| 7 | Remove excluded metrics and empty families | `expiry.Filter` | |
| 8 | Render with negotiation, escaping and compression | `promhttp.HandlerFor` | Stop sending if writing fails |

The two upstream reads are sequential, not parallel. Reading the metrics after the query API is what makes [writes between the two reads](#writes-between-the-two-reads) behave as designed. If the metrics read could finish first, a family pushed again in between could be judged fresh while its older values are served.

### Shared state

| State | Written by | Read by | Protection |
|---|---|---|---|
| Startup configuration: TTL, URLs, paths | main, at startup only | Every scrape | Never changed after startup |
| Upstream HTTP client | main, on SIGHUP | Every scrape | Replaced as a whole through an atomic pointer. Scrapes in progress keep the client they took |
| The proxy's own metrics | Every scrape | `/proxy/metrics` | client_golang metrics are safe for concurrent use |
| Expired counts of the most recent scrape | Every scrape | `/proxy/metrics` | With concurrent scrapes, the last write wins |
| Logger | Everything | | `slog` is safe for concurrent use |
| Per-scrape data: time, query API response, exclusion set, families | One scrape | The same scrape | Never leaves its goroutine, so no locks are needed |

`expiry` holds no shared state. Any number of concurrent scrapes needs no locks in it.

### Signals

| Signal | Sequence |
|---|---|
| SIGTERM, SIGINT | Call `Shutdown` with a context bounded by `--pushgateway.timeout`. Listeners close, scrapes in progress finish, and the process exits. If the time runs out, remaining connections are closed and the process exits |
| SIGHUP | Read `--pushgateway.http-config-file`, build a new client and swap it in, then close the old client's idle connections. If the file is invalid, log the error and change nothing |

### Tests by package

- `expiry`: most unit tests, including the TTL boundary, a TTL of 0, writes between the two reads, and the same `/metrics` output from different pushes. They call the functions directly with a fixed time.
- `pushgateway`: validation and error classification against an `httptest` server.
- `proxy`: routing, status codes and the fixed receipt time against a fake upstream.
- Integration tests live in their own directory and use the official Pushgateway image.

## Compatibility and verification

The proxy renders responses with its own copy of the client library. When Pushgateway is built with a newer library or changes its `/metrics` handler options, the two can differ in the rendering layer only: which formats are offered, name escaping and content encodings. The data itself always comes from the running Pushgateway. The proxy keeps its client libraries at their latest releases, so the rendering layer follows the libraries rather than any Pushgateway release. Those differences are reported, not treated as failures, because the compatibility promises leave formats, escaping and encodings to the libraries.

### Integration tests

Run the proxy against the official Pushgateway container image. The reference release, `prom/pushgateway:v1.11.5`, is recorded in the tests, and `PUSHGATEWAY_IMAGE` selects another image. `watch.yml` runs the same tests daily against `prom/pushgateway:latest`. A failure there means Pushgateway changed in a way that affects the proxy's data, such as the query API, and needs a human.

The tests need no Prometheus server. Go test code pushes metrics to Pushgateway, using protobuf pushes for native histograms, and scrapes Pushgateway both directly and through the proxy with the Accept and Accept-Encoding headers that Prometheus sends. Compare decoded pushed metrics and fail on any difference, ignoring upstream process metrics that change between scrapes. Report differences in negotiated formats and content encodings in the test log and the job summary without failing. Ignore sample ordering and differences in compressed bytes. With all data fresh, preserve every series. With expired data, the only omissions should be the matching expired samples.

Tests that need expired data use a short TTL and wait well past it. They do not depend on exact timing.

Cover partial POSTs, same-value refreshes, empty POSTs, full replacements, the same family name in two groups, overlapping group labels, body labels overwritten by the grouping key, the added empty `instance` label, concurrent pushes and upstream failures. Exercise negotiated exposition formats and content encodings, including histogram families. Check the endpoint table: 405 with `Allow` for other methods, 404 for other paths, and `/-/ready` following Pushgateway's readiness. Check the error statuses, including 504 on an upstream timeout, and that error bodies carry no upstream details. Check that the proxy's own metrics and the proxied metrics never mix. Cover pushed families that share a name with Pushgateway's own metrics, and a Pushgateway restart with a persistence file. Record supported combinations after testing.

### Performance check

Every scrape reads Pushgateway twice, decodes the stores, filters and renders again. A check guards against that becoming too slow to be useful as a proxy. It is not a promise to users.

The check uses the integration test setup with generated data shaped like control-plane metrics, which are rich in histograms. It does not use data from any real environment. Store sizes are counted in text-format lines, as Prometheus counts samples, so a histogram counts each bucket, its sum and its count. This differs from the per-metric counting in the rest of this document:

| Samples | Represents |
|---|---|
| 1,000 | Typical Pushgateway use: batch jobs leaving a few values each |
| 15,000 | A Kubernetes cluster whose three control-plane nodes push their scheduler, controller-manager and etcd metrics |
| 100,000 | Headroom of several times the control-plane case |

For each size, the check repeats direct and proxied scrapes, takes the medians and writes them, with the relative overhead, to the job summary. The only failure condition is a proxied scrape of the largest store taking longer than 10 seconds, Prometheus's default scrape timeout. A failure means the architecture needs review. The relative overhead is reported but not checked, because CI machines vary and small stores make fixed costs look large.

The check is added together with the integration tests, right after the first pull request that makes the whole scrape path work, so that the architecture is measured as early as possible. It takes about ten seconds, so it runs on every pull request. The failure condition applies to the median of the proxied scrapes. The first measurement, on a development machine, took a median of 0.17 seconds directly and 0.42 seconds through the proxy for the largest store.

Each run also builds the previous version, the base of a pull request or, before a release, the latest release, and scrapes through it alternately with the other runs. If the proxied median of any size is at least 10% slower than the previous version's, the job emits a warning annotation and lists it in the job summary, without failing. Alternating runs on the same machine keeps the comparison fair, and comparing a build with itself stays within a few percent. If the previous version cannot be built, the comparison is skipped with a warning.

### Unit tests

The freshness decision takes the scrape's receipt time as an input. Unit tests supply it directly instead of waiting.

- A family whose age equals the TTL is expired. A family just under the TTL is kept.
- With a TTL of 0, nothing expires, however old the family is.
- A missing or negative `--ttl`, or a value without a unit other than `0`, stops the proxy at startup.
- Within one scrape, every family is judged against the same receipt time.
- Two groups with the same family name: with a 60-second TTL, write backup_files for cp-1 at second 0 and for cp-2 at second 30. At second 60, only the cp-2 sample remains in that family, with its original value, labels and type.
- The same `/metrics` output from different pushes: one group holding `backup_files` for `region="jp"` and `region="us"`, versus a `jp` sample in `{job="backup", instance="cp-1"}` and an unlabeled sample in `{job="backup", instance="cp-1", region="us"}`. With the `us` group written later, only the second layout keeps `us` after `jp` expires.
- Writes between the two reads: build the exclusion set from a query API response in which X is expired, then filter a metrics payload in which X has been pushed again and Y has been added. X is omitted and Y is returned.

## Continuous integration and releases

The project is meant to run unattended. Updates of dependencies and of Go reach users without a human, and a human is notified only when something does not proceed on its own.

### Branches and milestones

| Branch | Contents |
|---|---|
| `main` | The latest state of development. Every change goes here first |
| `release-X.Y` | What the `vX.Y.*` releases are made from |

The *current release branch* is the `release-X.Y` branch with the highest version. It is the only one that receives changes. The *next release branch* is the one created for the next minor release, after which it is the current one.

Every pull request to `main` has one of two milestones, which decides how the change reaches a release:

| Milestone | For | Set by | Reaches users |
|---|---|---|---|
| `patch` | Bug fixes, and updates of dependencies and Go | The author, or Dependabot through its `milestone` option | In the next patch release, through a backport to the current release branch |
| The next minor version, such as `v0.2` | Changes to collect for the next minor release | The author | In that minor release, after the maintainer closes the milestone |

`patch` stays open and is used for every patch release. A pull request to `main` without one of these milestones, or with a closed one, fails its checks.

A backport takes a change from `main` to the current release branch, adapted to it where the two differ. A cherry-pick is the git operation that applies a commit to another branch, and one step of a backport.

### From a change to a release

```mermaid
flowchart TD
    H([Human<br/>changes code or documents])
    D([Dependabot<br/>finds new versions of<br/>dependencies and Go]):::scheduled
    H4([Human<br/>fixes code that is<br/>no longer on main])

    H --> MS["Choose a milestone<br/>patch: release soon<br/>next minor version: collect"]
    D --> MSD["Milestone<br/>always patch, set automatically"]
    MS --> CKH["Pull request to main<br/>check.yml and DCO"]
    MSD --> CKD["Pull request to main<br/>check.yml and DCO"]
    CKH -- passed --> MH["Human merges"]
    CKD -- passed --> MD["merge.yml merges"]:::scheduled
    MH --> MAIN[("main")]:::branch
    MD --> MAIN

    subgraph cp ["cherry-pick.yml"]
        direction TB
        BP["backport job, every patch change<br/>dependencies: update to the same versions<br/>other changes: take only their difference"]:::scheduled
        CP["cherry-pick job<br/>apply to the current release branch"]:::scheduled
        CUT["Create the next release branch<br/>from the head of main"]:::scheduled
        BP --> CP
    end

    MAIN -- "patch: as soon as merged" --> BP
    MAIN -- "next minor version:<br/>when a human closes the milestone" --> CUT

    CP -- applied --> CKC["Pull request to release-X.Y<br/>DCO, and check.yml<br/>called by cherry-pick.yml"]:::called
    CP -- conflict --> CKR["Draft pull request to release-X.Y<br/>a human resolves the conflict<br/>check.yml and DCO"]
    CKC -- passed --> MC["merge.yml merges"]:::scheduled
    CKR -- passed --> MC

    H4 --> CK4["Pull request to release-X.Y<br/>check.yml and DCO"]
    CK4 -- passed --> M4["Human merges"]

    MC --> REL[("release-X.Y")]:::branch
    CUT --> REL
    M4 --> REL

    REL --> R{"release.yml, daily<br/>unreleased changes?"}:::scheduled
    R -- no --> NOP(["Nothing to do"])
    R -- yes --> CKP["check.yml and govulncheck"]:::called
    CKP -- failed --> N(["No tag<br/>the maintainer is notified"])
    CKP -- passed --> TAG["Push the tag"]:::scheduled
    TAG --> PUB["publish.yml<br/>publish and attest"]:::called

    classDef scheduled fill:#bbdefb,stroke:#0d47a1,color:#000
    classDef called fill:#ffe0b2,stroke:#e65100,color:#000
    classDef branch fill:#e0e0e0,stroke:#424242,color:#000
```

Blue marks what runs on a schedule, orange what another workflow calls because GitHub would not start it by itself.

| Workflow | Starts | Does |
|---|---|---|
| `check.yml` | On pull requests, and when called | Runs all [checks](#checks) |
| `cherry-pick.yml` | Every few hours | [Backports](#backports) `patch` changes, and creates the next release branch |
| `merge.yml` | Every few hours | Merges the pull requests of Dependabot and `cherry-pick.yml` whose checks passed |
| `release.yml` | Daily | [Tags a release](#automatic-releases) when the current release branch has unreleased changes, and calls `publish.yml` |
| `publish.yml` | When called | [Publishes and attests](#resuming-a-release) what is missing for a tag |
| `watch.yml` | Daily | Looks for [problems that no other workflow shows](#overdue-updates), and keeps the schedules running |

Scheduled workflows keep no state of their own. Each run looks at the branches, tags, pull requests and milestones as they are and does what is missing, so an interrupted or delayed run is made up for by the next one. Each can also be started by hand.

Two limits of `GITHUB_TOKEN` shape the workflows. Pull requests that a workflow opens do not run their checks without approval, so `cherry-pick.yml` calls `check.yml` itself and reports the result as a commit status. Tags that a workflow pushes do not start other workflows, so `release.yml` calls `publish.yml` itself.

Merging a pull request:

- Humans merge their own pull requests, and those of contributors, once the checks pass.
- `merge.yml` leaves a pull request with failed or unfinished checks alone. The [failed check](#notifications) is what notifies the maintainer.
- GitHub can refuse to let `GITHUB_TOKEN` merge a change to a workflow file. This has been seen in other repositories when the pull request and `main` had both changed that file, and is not documented for merging. `merge.yml` then fails, and the maintainer merges the pull request. Grouping the updates of GitHub Actions into one pull request keeps this rare.

### Backports

For each pull request with the `patch` milestone that was merged after the current release branch was created, oldest first, `cherry-pick.yml` runs two jobs:

1. `backport` makes a commit that fits the current release branch.
   - For an update by Dependabot, it updates the same dependencies to the same versions on the release branch, with `go get` and `go mod tidy` for Go modules and by taking over the version for the `Dockerfile`. The previous versions may differ between the branches, so applying the diff could conflict where repeating the update does not. Dependencies that the release branch does not have are skipped.
   - For any other change, it takes only the difference that the pull request made, without other changes waiting on `main`.
2. `cherry-pick` applies that commit to the release branch and opens a pull request, one for each pull request on `main`.

When a change does not apply, `cherry-pick.yml` opens a draft pull request that contains the conflict and fails once, which notifies the maintainer. The maintainer resolves the conflict in that pull request and marks it ready for review, and it then continues like any other. A pull request that stops applying because another one was merged first is rebuilt, unless a human has pushed to it. One that the maintainer closes without merging is not opened again.

Changes under `.github/` are left out of backports. They are not part of a release, the scheduled workflows run from `main`, and `GITHUB_TOKEN` cannot push commits that change workflows. The exception is a pull request that a human opens or pushes to on a release branch, whose checks run from that branch's own copy of `check.yml`. If that copy no longer works, the human updates it in the same pull request.

A bug in code that `main` no longer has cannot be fixed through `main`. The maintainer opens and merges a pull request to the current release branch, which needs no milestone.

When the maintainer closes the milestone of the next minor version, `cherry-pick.yml` creates the next release branch from the head of `main`. It contains everything on `main`, so there is nothing to backport. Creating it from an older commit could also be refused, because the workflow files would differ from those on `main`.

### Checks

`check.yml` runs these jobs, and one required check, `check`, sums them up:

| Job | Contents |
|---|---|
| test | `go vet`, `go test -race ./...` for unit tests, and no diff from `go mod tidy` |
| lint | golangci-lint with Pushgateway's configuration: `modernize`, `revive` and `staticcheck`, formatted with `gofumpt` and `goimports`. This project adds `gosec` |
| integration | Integration tests against the reference Pushgateway image |
| performance | The [performance check](#performance-check) against the reference Pushgateway image |
| release-snapshot | GoReleaser in snapshot mode: builds the archives, SBOMs and images as a release would, without publishing, and runs the image's `--version` |
| zizmor | [zizmor](https://docs.zizmor.sh/) audits the workflows and the Dependabot configuration, with its results in the job log |
| milestone | Pull requests to `main` have a [milestone](#branches-and-milestones) |

- The checks run on every pull request and again before a release, because pull requests that passed separately have not been tested together.
- Known vulnerabilities are checked only [before a release](#automatic-releases). govulncheck looks at the whole program, so with vulnerabilities in both Go and a dependency, the pull request that fixes one would fail because of the other, and neither could be merged.
- Go is the version that a `golang` image line in the `Dockerfile` names. The line exists for Dependabot, which updates it like any other image, and nothing is built from it. A new Go version is therefore tested and released like any other update.
- There is no coverage threshold.
- Actions are pinned to commit SHAs, as in Pushgateway. Workflows default to `contents: read`, give each job only the permissions it needs, and hold no secrets.

Static analysis for security covers the Go code and the workflows:

- [gosec](https://github.com/securego/gosec) runs as a golangci-lint linter, with all of its rules. It skips `_test.go` files, which are not shipped: the integration tests start `docker` with arguments built at run time and create files with loose permissions on purpose.
- zizmor audits the workflows and the Dependabot configuration.

Both must be free to use for anyone who copies this repository, including a company in a private repository, and must not change what this repository distributes under the Apache License. gosec is under the Apache License 2.0, and zizmor and its action under the MIT license. golangci-lint, which the lint job already uses, is under the GPL 3.0; it only runs in CI and is not distributed, and its output is not covered by its license. The same condition excludes CodeQL, whose terms forbid analyzing code that is not open source without a paid license, and Semgrep's rules, whose license forbids distributing them.

zizmor runs through `zizmorcore/zizmor-action` with `advanced-security: false`. With that setting the action prints the findings and fails on any of them, instead of uploading SARIF to code scanning. Code scanning on a private repository needs a paid GitHub Code Security license, so uploading would fail the condition above in a private copy.

- `.github/zizmor.yml` lowers the minimum Dependabot cooldown that zizmor accepts from its default of seven days to three, the value chosen in [Dependency updates](#dependency-updates).
- Other findings are fixed rather than ignored. Workflows and actions in this repository are called with the self-repository syntax `$/`, `actions/setup-go` does not restore caches in the jobs that build release artifacts, and a checkout in a job that pushes states `persist-credentials: true`, as the push needs the credentials.
- The action's commit SHA fixes the zizmor version. When Dependabot updates the action and the new version reports new findings, the check fails on that pull request, and the maintainer decides whether to fix or ignore each finding.

### Branch protection

A repository ruleset on `main` and `release-*` requires a pull request with zero approvals, the `check` and DCO checks and merging by rebase, forbids force pushes and deletion, and has an empty bypass list. Workflows can still create a release branch. In a personal repository only the owner and collaborators can merge, so no outside pull request reaches these branches without the maintainer merging it. GitHub's default also requires the maintainer to approve workflow runs from first-time contributors. A formal approval of the maintainer's own pull requests is not possible, because [pull request authors cannot approve their own pull requests](https://docs.github.com/en/pull-requests/collaborating-with-pull-requests/reviewing-changes-in-pull-requests/approving-a-pull-request-with-required-reviews).

When collaborators who can merge join, a second ruleset requires one approval, with the owner allowed to bypass it for pull requests only. Rulesets aggregate, so the first ruleset still requires the checks from everyone. How the two combine is tested when that happens.

### Failure recovery

A run repairs what it can by itself, and fails only when a human has to look. A failed run therefore always means something, and GitHub's notification of it is enough.

- **Retry in place.** Every step that uses the network retries until a temporary outage has had time to pass. GoReleaser, `actions/attest`, `actions/checkout`, `docker/setup-qemu-action` and `docker/setup-buildx-action` already retry on their own. Commands go through `retry`, in `.github/actions/retry`, which repeats them with growing pauses for up to ten minutes and limits the time of each attempt, so that a hanging command becomes a failed attempt: installing Go tools, downloading modules, pulling the Pushgateway image, logging in to GHCR, `gh` calls and pushing branches and tags. Other actions get three attempts: following steps call the action again, after a pause, when the previous attempt failed, using `continue-on-error` and the step's `outcome`. These are `actions/setup-go`, the Syft installer, the installation of golangci-lint and `zizmorcore/zizmor-action`. They are wrapped in actions under `.github/actions`, called with `$/`, because a job can check out a release branch whose copies are older.
- **Continue from what exists.** The next scheduled run takes over what an earlier one left unfinished. A release publishes things that cannot be undone, so its workflow [does only what is missing](#resuming-a-release).
- **Do not retry a verdict.** A failed test, a finding by a linter or govulncheck, or an untidy `go.mod` fails at once. Fetching and judging are separate steps for this reason. Where one command does both, as govulncheck and zizmor's action do, a finding is told apart from a failure and ends the retries.
- **Do not take a failed query for an empty result.** A script stops with an error when a command that supplies its data still fails after the retries, including inside a pipe or a process substitution, whose status bash otherwise ignores.

### Notifications

| What happened | Notified by | What the maintainer does |
|---|---|---|
| A pull request by Dependabot fails a check | `check.yml`, with a comment that mentions the maintainer, once | Reruns the check if the cause was temporary. Otherwise fixes it in the pull request |
| A backport fails a check | `cherry-pick.yml`, by failing once | The same |
| A backport does not apply | `cherry-pick.yml`, by failing once | Resolves the conflict in the draft pull request and marks it ready |
| GitHub refuses to merge a pull request that passed | `merge.yml`, by failing | Merges it |
| The checks before a release fail, or the release would add a vulnerability | `release.yml`, by failing | Fixes it with a `patch` pull request to `main` |
| Publishing or attesting stopped | `release.yml`, by failing | Waits for the next run, which continues. Investigates if it fails again |
| An update is overdue, or the latest Pushgateway breaks the tests | `watch.yml`, by failing | See [Overdue updates](#overdue-updates) |

The comment is needed because nobody but Dependabot is the author of its pull requests, and GitHub's documentation does not say who is notified when their checks fail. The author of any other pull request sees its checks there.

Notifications for scheduled runs go to the user who created the workflow, last changed its cron schedule or last enabled it, who needs Actions notifications enabled.

The error annotation of a failed run is understandable on its own, without opening a log or another job. There is one for each thing that failed, stating what is affected, why, what to do, and a link. For example:

```text
PR #58 cannot be merged
build(deps): bump golangci/golangci-lint-action from 9.3.0 to 10.0.0
Cause: release-snapshot failed: The Syft installer failed to install v1.57.2
Next: rerun the failed job if the cause was temporary. Otherwise fix it in the pull request.
https://github.com/...
```

The cause is read from the failed job's own annotations through the API. When a script stops, it names what it was doing.

### Overdue updates

`watch.yml` reports, by failing, what would otherwise go unnoticed because nothing else runs or fails. It does not look at pull requests, whose failures are already reported.

- **An update was not proposed.** A module required in `go.mod` on `main`, directly or indirectly, has a newer version that was published more than seven days ago, as `go list -m -u` reports it. Dependabot may not have run, or could not resolve the update. Only the modules in `go.mod` are checked, because Dependabot updates only those, while `go list -m all` also lists other modules in the module graph.
- **A fix did not arrive.** govulncheck, in binary mode, reports a vulnerability in code that the latest release's binary calls, and its fix has been available for more than seven days. A typical cause is a fix that exists only under a new module path, which Dependabot does not propose. For a module, the fix has been available since the fixed version was published, as the Go module proxy records it. For Go itself, the run counts from the publication of the vulnerability's entry in the Go vulnerability database, which may be later than the fixing Go release. Vulnerabilities without a fixed version are listed in the summary but do not fail the run, because no update can remove them.
- **Pushgateway changed.** The integration tests fail against `prom/pushgateway:latest`.

Seven days leave room for the usual path: Dependabot waits three days after a release and runs once a day, the workflows run every few hours or once a day, and GitHub has started scheduled runs more than half a day late.

GitHub disables scheduled workflows in a public repository after 60 days without repository activity. GitHub's documentation does not define repository activity. Updates are merged by GitHub Actions, and whether those count is unknown. `watch.yml` therefore re-enables the scheduled workflows through the API in a separate `keepalive` job, the only job with `actions: write`. The call needs only `GITHUB_TOKEN`. That re-enabling restarts the 60 days is a common assumption, not something GitHub's documentation states. If the schedules stop anyway, the maintainer re-enables them. Users have reported a warning email a week before scheduled workflows are disabled, but the documentation does not promise one. With the workflows re-enabled daily this way, the maintainer still received the notification of a failed scheduled run in December 2026.

## Releases and distribution

### Versions

Releases follow Semantic Versioning, independent of Pushgateway's version numbers. Work in progress is released as `0.x`, starting at `v0.1.0`. `v1.0.0` follows once real-world use has settled the behavior covered by the [compatibility promises](#compatibility-promises).

Version numbers do not track Pushgateway, because the proxy needs its own fix releases, follows the running Pushgateway without a matching release, and signals breaking changes to its own promises with its major version. The README instead states the Pushgateway version that releases are tested against, and that CI also checks the latest Pushgateway on a schedule.

An update of a dependency or of Go is released as a patch version, however large the step in the dependency's own version is, as long as the checks pass without changing this project's code. It adds no feature and leaves the compatibility promises as they are, which [Semantic Versioning's FAQ](https://semver.org/#what-should-i-do-if-i-update-my-own-dependencies-without-changing-the-public-api) treats as a patch-level change. It can still change behavior that the promises leave to the libraries, such as rendering details, and the integration tests only report those differences.

### Artifacts

- Binaries for Linux on amd64 and arm64, as tar.gz archives, with a `sha256sums.txt` checksum file. Other platforms may be added on request.
- One multi-architecture container image for the same two architectures at `ghcr.io/chattytak/pushgateway-ttl-proxy`.
- The image is based on `gcr.io/distroless/static-debian13:nonroot`, which contains CA certificates and time zone data but no shell, and runs as UID 65532. The proxy keeps no state and writes nothing to disk.

### Automatic releases

Every release is made by `release.yml`. Nobody pushes tags by hand. Daily, on the current release branch, it:

1. Completes the newest tag's release if that is [not finished](#resuming-a-release).
2. Stops if nothing that is released has changed since the newest tag.
3. Runs `check.yml` on the head of the branch, with the performance check compared against the latest release.
4. Compares the vulnerabilities that govulncheck, in binary mode, reports in the new build and in the latest release's amd64 binary, and fails if the new build adds any. Vulnerabilities that the latest release already has do not hold back other fixes.
5. Pushes an annotated tag for the commit it checked, and calls `publish.yml` with it. The first release of a branch is `vX.Y.0`, and each later one raises the patch version.

What is released is everything that goes into the binaries, the archives and the image: the Go code, `go.mod`, `go.sum`, the `Dockerfile`, the `LICENSE`, `NOTICE` and `README.md` files that the archives include, and `.goreleaser.yaml`, which decides what goes into them. Rather than listing those, the rule lists what is known not to be released, and treats every other path, including new ones, as released: `docs/`, `.github/`, `integration/`, `*_test.go`, `.golangci.yml`, `CONTRIBUTING.md` and `SECURITY.md`.

The workflow installs the latest govulncheck rather than pinning it and updating it by hand. A bad govulncheck release cannot reach the release artifacts through the Go build cache that `actions/setup-go` saves by default, because the jobs that build them do not restore caches.

The release notes are a link to the difference from the previous version. There is no changelog file: the commits say what changed.

### Build and publication

- GoReleaser builds the binaries with version information from `prometheus/common/version`, the archives, the checksums, the images with `dockers_v2`, and an SBOM for each archive with Syft.
- `publish.yml` alone receives `packages: write` and publishes with `GITHUB_TOKEN`. No other secret is needed. GitHub's documentation is inconsistent about whether a package created this way inherits the repository's visibility. With `v0.1.0-rc.1`, the first release, the package was public without any manual change, and the image could be pulled anonymously.
- `actions/attest` creates build provenance attestations for the archives and the image. Users verify them with `gh attestation verify`. The workflow runs with the context of the calling run on `main`, so the source ref recorded in the attestations is `refs/heads/main`, not the tag. `gh attestation verify` with `-R` checks the repository and not the ref.
- The repository has [immutable releases](https://docs.github.com/en/code-security/supply-chain-security/understanding-your-software-supply-chain/immutable-releases) enabled. Once a release is published, its tag cannot be moved and its assets cannot be changed. GoReleaser creates each release as a draft, uploads the assets and publishes it last, so a failed run leaves a draft, which the next run [replaces](#resuming-a-release), while a fix to a published release needs a new version.
- Pull requests do not exercise `publish.yml`, so the `release-snapshot` job builds everything a release builds. Only logging in to GHCR, pushing and attesting remain untested until a release runs.
- The workflow uses GoReleaser 2.x, the latest within that major version, and installs Syft, QEMU and Buildx for the SBOMs and the multi-architecture image. The `Dockerfile` pins the base image by digest, and Dependabot updates the digest.

### Resuming a release

A release can still stop halfway, for example when the runner is lost, and what it has already published cannot be undone. `publish.yml` therefore looks at what exists for the tag and does only what is missing, so running it again is always safe:

| State of the tag | What the workflow does |
|---|---|
| No release, or only a draft | Deletes the draft, builds, and publishes. An image already pushed for the tag is replaced |
| Published, with attestations missing | Builds nothing and attests what is missing |
| Published and attested | Nothing |

- Publishing and attesting are separate jobs, so that attesting can be repeated without building again. The attesting job reads the digests of the archives from the release's `sha256sums.txt` and that of the image from the registry. After a build in the same run, it first checks that they are the ones that were built.
- The publishing job looks at the state itself, before building, so that repeating the job alone does not rely on an earlier answer. Building again after publishing would replace the published image with a different build.
- Only build provenance counts as an attestation. GitHub adds a release attestation of its own to every immutable release.
- Pushing the tag succeeds if the tag already exists on the same commit.
- Only one run of `release.yml` is active at a time, so completing the newest tag never interferes with a release that is still running.

### License notices in artifacts

Go embeds dependencies in the binary, so every archive and image ships the licenses and `NOTICE` files of the dependencies it includes, collected with `go-licenses save`, alongside the project's own `LICENSE` and `NOTICE`. `go-licenses` skips the Go standard library, which is also compiled in, so the build adds Go's own `LICENSE`. Archives carry them under `third_party/` and the image under `/licenses/`.

## Deployment documentation

The README carries examples to copy and adapt. The project ships no Helm chart or manifest directory, which would have to follow Kubernetes and chart conventions over time.

### Prometheus scrape configuration

```yaml
scrape_configs:
  # Pushgateway's contents with expired samples omitted
  - job_name: pushgateway
    honor_labels: true
    static_configs:
      - targets: ["pushgateway-ttl-proxy:10091"]

  # The proxy's own metrics
  - job_name: pushgateway-ttl-proxy
    metrics_path: /proxy/metrics
    static_configs:
      - targets: ["pushgateway-ttl-proxy:10091"]
```

The first job is an existing Pushgateway job with the target changed. It keeps `honor_labels: true` for the same reason [Pushgateway's README gives](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/README.md?plain=1#L78-L81): pushed `job` and `instance` labels must win. The second job scrapes metrics that were not pushed, so it leaves `honor_labels` at its default. The README tells users to remove any job that scrapes Pushgateway directly, which would otherwise ingest the same series with and without expiry.

### Kubernetes examples

- Sidecar: the proxy runs in the Pushgateway Pod with `--pushgateway.url=http://localhost:9091`. The Service exposes 9091 for pushers and 10091 for Prometheus. A Pod receives traffic only when all its containers are ready. The proxy's readiness mirrors Pushgateway's, so pushers are not cut off in any case where Pushgateway alone would not be.
- Standalone: the proxy runs as its own Deployment with `--pushgateway.url` pointing at the Pushgateway Service, and can be updated and scaled separately.

Both examples use `/-/healthy` for liveness and `/-/ready` for readiness, and a security context that runs as non-root, makes the root filesystem read-only and disallows privilege escalation.

### Supported Pushgateway versions

The README keeps a compatibility table:

- Supported: the Pushgateway version each release was tested against, and later versions, which the scheduled CI job watches.
- Untested: v1.2.0 up to the tested version. They may work.
- Not working: versions before v1.2.0, which [lack the query API](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/CHANGELOG.md?plain=1#L100-L102).

## Project

### Name

The project keeps the name `pushgateway-ttl-proxy`. "Prometheus" is a [registered trademark of the Linux Foundation](https://www.linuxfoundation.org/legal/trademarks), whose [usage guidelines](https://www.linuxfoundation.org/legal/trademark-usage) say a trademark should not be part of a product name. The name does not contain it. "Pushgateway" does not appear in the Linux Foundation's trademark lists, and a search of USPTO records in December 2026 found no registration or application for it. Because Pushgateway is an official Prometheus component, the README and `NOTICE` state that the project is not part of the Prometheus project and is not endorsed by it.

### README

The README serves users and links to this document for reasons. In order:

1. Name and a one-sentence description.
2. The statement that the project is not part of or endorsed by the Prometheus project.
3. What the proxy does and does not do: per-family TTL, no deletion from Pushgateway, read-only.
4. Getting started: running the image, and the Prometheus scrape configuration.
5. Flags with meanings and defaults.
6. Deployment examples: sidecar and standalone.
7. Supported Pushgateway versions.
8. A link to this design document.
9. License and `NOTICE`.

### Dependency updates

- Dependabot opens one grouped pull request per ecosystem for Go modules, GitHub Actions and the images in the `Dockerfile`, which are the distroless base image and [Go](#checks), as Pushgateway does for its modules and actions. It opens them only to `main`, with the `patch` milestone. It checks every day, with a `cron` schedule, because the `daily` interval skips weekends. Pushgateway checks monthly and merges by hand. This project merges and releases updates without a human, and a monthly check would leave a fixed dependency unreleased for up to a month.
- Go modules include indirect dependencies, with `dependency-type: "all"`. By default Dependabot's version updates skip modules marked `// indirect` in `go.mod`, and this project uses `golang.org/x/net`, `golang.org/x/crypto` and other `golang.org/x` modules only indirectly.
- Major, minor and patch updates are treated alike: an update that passes the checks is merged and released. Dependabot does not propose a new major version of a Go module that has a different module path. Moving to one is up to the maintainer.
- The reference Pushgateway image of the integration tests is recorded in Go code, which Dependabot does not update. Changing the reference is a deliberate choice, and `watch.yml` already tests against the latest release daily.
- Dependabot waits three days after a release before proposing it, using its `cooldown` option, so that a broken or malicious release is likely to be retracted first. Security updates do not wait. Three days is Dependabot's default and the value of Renovate's presets for npm, crates.io and PyPI. Some compromised releases are caught within hours: the malicious versions of `chalk` and `debug` on npm in September 2025 were reported within half an hour and removed within seven hours. Others are not: the backdoor in xz went unnoticed for weeks, beyond any reasonable cooldown. The Go module proxy never deletes a version, so a bad release is withdrawn by retracting it, and Dependabot does not propose retracted versions.
- Dependabot security updates are enabled, so vulnerable dependencies get pull requests without waiting for the cooldown. They then follow the [same path](#from-a-change-to-a-release) as other updates. They rely on advisories reviewed by GitHub. In a sample of the Go vulnerability database from September to December 2026, GitHub had reviewed most entries for other modules before they reached the Go database, but none of the ten entries for `golang.org/x` modules. Fixes in those modules therefore arrive through the daily version updates.
- The DCO app does not require a sign-off on commits authored by bots, so Dependabot's commits pass the DCO check.

### Contributing

`CONTRIBUTING.md` asks for:

- Small fixes as pull requests directly. New features and behavior changes start with an issue, checked against the scope in this document.
- Updates to this document in the same pull request as any design change.
- `go test ./...` for unit tests. Integration tests need Docker and run with `go test -tags integration ./integration/`.
- Code that passes the CI lint configuration and formatters.
- Code derived from upstream marked as described in [Implementation policy](#implementation-policy).
- A DCO sign-off on every commit, as Pushgateway requires, checked by the DCO app. Contributors certify that they may submit the code under the Apache License.
- Commit messages in the existing form: an area, a colon and a short imperative summary.

### Security policy

`SECURITY.md` states:

- Vulnerabilities are reported through GitHub private vulnerability reporting, not public issues. No email address is published.
- Only the latest release is supported. During `0.x`, that is the latest minor version.
- Handling is best effort, with no committed response time, while there is a single maintainer.
- Vulnerabilities in Pushgateway or Prometheus go to the [Prometheus security process](https://prometheus.io/docs/operating/security/). Vulnerable dependencies are handled through Dependabot and govulncheck.
- Fixes are prepared privately, released, and then published as a security advisory, with a CVE when warranted.

### Issue and pull request templates

- Issue forms for bug reports, asking for the proxy and Pushgateway versions, flags without secrets, expected and actual results, reproduction steps and, where possible, both a direct and a proxied scrape.
- Issue forms for feature requests, opening with the project's scope and a link to this document.
- No blank issues, and a link that sends vulnerabilities to private reporting.
- A pull request template with a checklist: tests, this document, the milestone, marking of upstream-derived code, and DCO sign-off.

The project has no code of conduct while it has a single maintainer, because a code of conduct needs a working reporting contact and no email address is published. One is added when contributors join.

## Upstream references

- [Pushgateway API and grouping semantics](https://github.com/prometheus/pushgateway#api)
- [Metric family and timestamp storage](https://github.com/prometheus/pushgateway/blob/3e29338978f3046ba1a602d6cca520121ab91112/storage/diskmetricstore.go)
