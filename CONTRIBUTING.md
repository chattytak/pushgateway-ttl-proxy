# Contributing

Thank you for your interest in pushgateway-ttl-proxy.

## Before you start

- Small fixes can go straight to a pull request.
- New features and behavior changes start with an issue. Check them against the scope in the [design document](docs/design.md): the proxy provides TTL for Pushgateway's scrape output and leaves everything else to Pushgateway and the Prometheus libraries.
- A design change updates `docs/design.md`, and the code comes with it. Both can go in one pull request, or the design can go first in a pull request of its own and the code in a later one. A design that is turned down makes its code unneeded, so splitting them saves work. The choice is yours.

## Development

- Unit tests: `go test ./...`
- Integration tests need Docker: `go test -tags integration ./integration/`. They run the proxy against the official Pushgateway image.
- Code must pass the lint configuration in `.golangci.yml`, including its formatters: `golangci-lint run` and `golangci-lint fmt`.
- Code derived from a Prometheus project states its origin and the changes made, and keeps the original copyright notice, as described in the design document's [implementation policy](docs/design.md#implementation-policy). Prefer calling the upstream library to copying its code.
- User-visible changes get an entry under "Unreleased" in `CHANGELOG.md`. Changes that touch the [compatibility promises](docs/design.md#compatibility-promises) are called out.

## Commits

- Every commit carries a DCO sign-off (`git commit -s`), as in Pushgateway. The DCO check verifies it. By signing off, you certify that you may submit the change under the Apache License 2.0, as stated in the [Developer Certificate of Origin](https://developercertificate.org/).
- Commit messages start with an area, a colon and a short imperative summary, such as `proxy: answer 405 for HEAD`.

## Security issues

Do not open a public issue for a vulnerability. See [SECURITY.md](SECURITY.md).
