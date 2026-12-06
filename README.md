# pushgateway-ttl-proxy

A read-only scrape proxy for Prometheus Pushgateway. This project is in the design stage.

Jobs push to Pushgateway as usual. Prometheus scrapes the proxy, which omits pushed metric families whose last write is at least one configured TTL old. The data remains available directly from Pushgateway.

For example, suppose a job pushes a file count and later posts a duration to the same group. Each family expires relative to its own write. Posting the duration leaves the file count's expiry unchanged. Pushing the same file count again refreshes it.

See the [design](docs/design.md) for freshness semantics, failure handling and planned compatibility tests.

## License

[Apache License 2.0](LICENSE)
