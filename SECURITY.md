# Security policy

## Reporting a vulnerability

Report vulnerabilities through [GitHub private vulnerability reporting](https://github.com/chattytak/pushgateway-ttl-proxy/security/advisories/new), not public issues. No email address is published.

Vulnerabilities in Pushgateway or Prometheus itself go to the [Prometheus security process](https://prometheus.io/docs/operating/security/).

## Supported versions

Only the latest release is supported. While the project is at `0.x`, that is the latest minor version.

## Handling

The project has a single maintainer, so handling is best effort, without a committed response time.

Fixes are prepared privately, released, and then published as a security advisory, with a CVE when warranted.

Vulnerable dependencies are found by Dependabot and govulncheck and are fixed through dependency updates.

The proxy relies on Go and the Prometheus libraries for parsing requests and Pushgateway's data and for escaping logs, so that running it carries no more risk than running Pushgateway. The [threat model](docs/design.md#threat-model) in the design document explains the details.
