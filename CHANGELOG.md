# Changelog

All notable changes are listed here. Versions follow [Semantic Versioning](https://semver.org/). Changes to the [compatibility promises](docs/design.md#compatibility-promises) are called out.

Patch releases that only update dependencies or Go are published automatically and are listed only on the [releases page](https://github.com/chattytak/pushgateway-ttl-proxy/releases). See [automatic patch releases](docs/design.md#automatic-patch-releases).

## Unreleased

## 0.1.2 - 2026-12-12

- golang.org/x/net is updated to v0.64.0, which fixes [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051): a long, invalid hostname could make the HTTP client for Pushgateway consume excessive CPU.
- Tested against Pushgateway v1.11.5.

## 0.1.1 - 2026-12-11

- Data that pushers control is no longer logged above `debug`. An invalid response from Pushgateway is logged at `warn` with the request, the kind of failure and a reason, and its error, which can quote pushed data, only at `debug`. Errors reported while a metrics response is written are logged at `warn` without detail, and in full at `debug`.
- The body of a non-200 answer from Pushgateway is no longer read or logged. The error carries the status line.
- Tested against Pushgateway v1.11.5.

## 0.1.0 - 2026-12-07

First release.

- Serves Pushgateway's metrics to Prometheus with pushed metric families omitted once their last write in a push group is at least `--ttl` old. Pushgateway's data is never deleted.
- Read-only: GET on the metrics path, `/-/healthy`, `/-/ready` and `/proxy/metrics`. Other methods get 405 and other paths 404.
- Reads Pushgateway's metrics as protobuf and renders them with the Prometheus client library, negotiating formats and encodings as Pushgateway does.
- Listening, TLS and authentication flags from exporter-toolkit, and TLS and authentication towards Pushgateway through `--pushgateway.http-config-file`.
- Own metrics at `/proxy/metrics`: upstream request counts and durations, and the numbers of families and metrics expired in the most recent scrape.
- Every log message and value is cut to 1,024 bytes, so data from Pushgateway cannot grow log lines without bound.
- Tested against Pushgateway v1.11.5.
