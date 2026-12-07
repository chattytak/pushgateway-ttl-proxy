# pushgateway-ttl-proxy

A read-only scrape proxy for Prometheus Pushgateway that omits metric families older than a configured TTL.

This project is not part of the Prometheus project and is not endorsed by it.

## What it does

Jobs push to Pushgateway as usual. Prometheus scrapes the proxy instead of Pushgateway, and the proxy serves Pushgateway's metrics without the pushed metric families whose last write is at least one TTL old.

- **Per-family TTL.** Each metric family in a push group expires relative to its own last write. Posting one family to a group leaves the expiry of the group's other families unchanged, and pushing a family again, even with the same value, refreshes it.
- **No deletion.** Pushgateway keeps everything it stores. Expired data is only omitted from scrapes through the proxy, and remains available from Pushgateway directly.
- **Read-only.** The proxy serves GET only. Pushes, deletions, the web UI and the API stay on Pushgateway.

`push_time_seconds`, `push_failure_time_seconds` and Pushgateway's own metrics never expire.

### Abandoned groups

The proxy never deletes anything from Pushgateway, and Pushgateway [keeps every pushed series until it is deleted](https://prometheus.io/docs/practices/pushing/). When a grouping key contains a value that changes over time, such as a pod name or a job run ID, every new value creates a group that is never pushed again. The proxy hides the data of such groups, but they stay in Pushgateway's memory and persistence file, and the proxy still reads them on every scrape.

To remove them, use stable grouping keys and let jobs delete their own groups when they are done, or run a separate tool that deletes groups whose `push_time_seconds` is older than a limit. Several open-source tools do this. Set that limit to at least `--ttl`. Every family in such a group is then already hidden by the proxy, so deleting the group changes nothing in the proxied scrapes except that its `push_time_seconds` and `push_failure_time_seconds` disappear.

## Getting started

Run the proxy next to Pushgateway:

```sh
docker run -d -p 10091:10091 ghcr.io/chattytak/pushgateway-ttl-proxy:v0.1.0 \
  --ttl=1h --pushgateway.url=http://pushgateway:9091
```

Then point Prometheus at the proxy:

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

The first job is an existing Pushgateway job with the target changed, and keeps `honor_labels: true` so that pushed `job` and `instance` labels win. Remove any job that scrapes Pushgateway directly, or Prometheus ingests the same series with and without expiry.

### Different TTLs for different jobs

The proxy applies one TTL to everything. To give some jobs a different TTL, run one proxy per TTL against the same Pushgateway, and let Prometheus keep each job's series from exactly one of them:

```yaml
scrape_configs:
  # Everything except the daily backups, with a short TTL
  - job_name: pushgateway
    honor_labels: true
    static_configs:
      - targets: ["pushgateway-ttl-proxy-2m:10091"]
    metric_relabel_configs:
      - source_labels: [job]
        regex: "backup-.*"
        action: drop

  # The daily backups, with a TTL longer than a day
  - job_name: pushgateway-daily
    honor_labels: true
    static_configs:
      - targets: ["pushgateway-ttl-proxy-26h:10091"]
    metric_relabel_configs:
      - source_labels: [job]
        regex: "backup-.*"
        action: keep
```

The `keep` and `drop` rules must match exactly the opposite series, so that no series is ingested twice or lost. Each proxy reads the whole Pushgateway on every scrape. The proxy itself has no per-job TTL; see [#27](https://github.com/chattytak/pushgateway-ttl-proxy/issues/27) for why.

Binaries for Linux on amd64 and arm64 are attached to each [release](https://github.com/chattytak/pushgateway-ttl-proxy/releases), with checksums, SBOMs and build provenance attestations. Verify an archive or the image with `gh attestation verify`.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--ttl` | required | Time after the last write of a family to a group at which its samples are omitted, in Go duration syntax such as `90s`, `2m` or `1h30m`. There is no day unit, so one day is `24h`. `0` disables expiry. |
| `--pushgateway.url` | required | Pushgateway's URL with scheme, host and port only, such as `http://localhost:9091`. |
| `--pushgateway.route-prefix` | empty | Pushgateway's `--web.route-prefix` in effect. If Pushgateway takes its prefix from `--web.external-url`, set that path here. |
| `--pushgateway.telemetry-path` | `/metrics` | Pushgateway's `--web.telemetry-path`. |
| `--pushgateway.timeout` | `10s` | Time limit for all requests to Pushgateway of one scrape. When it expires, the scrape fails with 504. |
| `--pushgateway.http-config-file` | empty | A file in the format of Prometheus's [`http_config`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#http_config) for TLS and authentication towards Pushgateway. Reread on SIGHUP. |
| `--web.listen-address` | `:10091` | Address to listen on. Repeatable. |
| `--web.config.file` | empty | [Web configuration](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md) for TLS and basic authentication, as in Pushgateway. |
| `--web.systemd-socket` | off | Use systemd socket activation instead of port listeners. Linux only. |
| `--web.route-prefix` | empty | Prefix for the proxy's endpoints. |
| `--web.telemetry-path` | `/metrics` | Path of the proxied metrics. |
| `--log.level` | `info` | `debug`, `info`, `warn` or `error`. |
| `--log.format` | `logfmt` | `logfmt` or `json`. |

Endpoints, all under `--web.route-prefix`:

| Path | Behavior |
|---|---|
| `/metrics` | Pushgateway's metrics with expired samples omitted |
| `/-/healthy` | 200 while the proxy can respond |
| `/-/ready` | 200 if Pushgateway's `/-/ready` returns 200, otherwise 503 |
| `/proxy/metrics` | The proxy's own metrics |

Other methods get 405 and other paths 404. When Pushgateway is unreachable or returns an error, a scrape fails with 502, or 504 on timeout.

## Deploying on Kubernetes

These examples are starting points to copy and adapt. Both use `/-/healthy` for liveness and `/-/ready` for readiness, and run without root, privilege escalation or a writable root filesystem.

### Sidecar

The proxy runs in the Pushgateway Pod. The Service exposes 9091 for pushers and 10091 for Prometheus.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pushgateway
spec:
  replicas: 1
  selector:
    matchLabels:
      app: pushgateway
  template:
    metadata:
      labels:
        app: pushgateway
    spec:
      securityContext:
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: pushgateway
          image: prom/pushgateway:v1.11.5
          ports:
            - name: push
              containerPort: 9091
          readinessProbe:
            httpGet:
              path: /-/ready
              port: push
          livenessProbe:
            httpGet:
              path: /-/healthy
              port: push
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
        - name: ttl-proxy
          image: ghcr.io/chattytak/pushgateway-ttl-proxy:v0.1.0
          args:
            - --ttl=1h
            - --pushgateway.url=http://localhost:9091
          ports:
            - name: scrape
              containerPort: 10091
          readinessProbe:
            httpGet:
              path: /-/ready
              port: scrape
          livenessProbe:
            httpGet:
              path: /-/healthy
              port: scrape
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
---
apiVersion: v1
kind: Service
metadata:
  name: pushgateway
spec:
  selector:
    app: pushgateway
  ports:
    - name: push
      port: 9091
      targetPort: push
    - name: scrape
      port: 10091
      targetPort: scrape
```

A Pod receives traffic only when all its containers are ready. The proxy's readiness follows Pushgateway's, so pushers are not cut off in any case where Pushgateway alone would not be.

### Standalone

The proxy runs as its own Deployment and can be updated and scaled separately.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pushgateway-ttl-proxy
spec:
  replicas: 1
  selector:
    matchLabels:
      app: pushgateway-ttl-proxy
  template:
    metadata:
      labels:
        app: pushgateway-ttl-proxy
    spec:
      securityContext:
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: ttl-proxy
          image: ghcr.io/chattytak/pushgateway-ttl-proxy:v0.1.0
          args:
            - --ttl=1h
            - --pushgateway.url=http://pushgateway:9091
          ports:
            - name: scrape
              containerPort: 10091
          readinessProbe:
            httpGet:
              path: /-/ready
              port: scrape
          livenessProbe:
            httpGet:
              path: /-/healthy
              port: scrape
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
---
apiVersion: v1
kind: Service
metadata:
  name: pushgateway-ttl-proxy
spec:
  selector:
    app: pushgateway-ttl-proxy
  ports:
    - name: scrape
      port: 10091
      targetPort: scrape
```

## Supported Pushgateway versions

| Pushgateway | Status |
|---|---|
| v1.11.5 and later | Supported. Each release is tested against v1.11.5, and CI checks the latest Pushgateway release daily. |
| v1.2.0 to v1.11.4 | Untested. They may work. |
| Before v1.2.0 | Not working: they lack the query API that the proxy reads write times from. |

## Design

The [design document](docs/design.md) explains the freshness semantics, why expiry is per family, failure handling, compatibility promises and how the project is tested.

## License

[Apache License 2.0](LICENSE). The software is provided "as is", without warranty of any kind, and the authors are not liable for any damages arising from its use. See sections 7 and 8 of the license. See [NOTICE](NOTICE) for attributions. Release archives and images also carry the licenses and notices of the dependencies they include.
