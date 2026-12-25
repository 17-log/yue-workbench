# Contributing to YUE AI Workbench

Thank you for your interest in contributing to **YUE AI Workbench**!

## Prerequisites

- **Go** 1.26+ (exact version specified in `go.mod`)
- **Python 3.9+** (for packaging scripts and integration tests)
- **NSIS 3.x** (optional, for building Windows installers on Linux/macOS)
- **Docker** (optional, for PostgreSQL integration tests and container builds)

## Building Both Editions

YUE AI Workbench uses a single codebase with a lightweight capability profile (`internal/edition`):

```bash
# Community Edition (default): single-tenant, SQLite-ready, user-configured model channels
go build -o dist/yue-server ./cmd/yue-server

# Enterprise Edition: multi-tenant platform APIs, durable PG billing, external OpenBao signing
go build -tags enterprise -o dist/yue-server-enterprise ./cmd/yue-server

# Local Desktop / CLI Assistant
go build -o dist/yue-agent ./cmd/yue-agent
```

## Running Tests & Verification

Before opening a pull request, run:

```bash
gofmt -s -w .
go vet ./...
go test ./...
go test -tags enterprise ./internal/edition/...
python3 -m unittest discover -s tests -p test_release_packaging.py
```

To run PostgreSQL race tests locally:

```bash
YUE_TEST_POSTGRES_URL="postgres://yue_test:local_test_only@127.0.0.1:5432/yue_test?sslmode=disable" \
  go test -race ./internal/management
```

## Guidelines

1. **Keep Community Edition neutral**: Never hardcode internal company domains, proprietary presets, or personal identifiers into default configs, tests, or UI copy.
2. **Preserve zero-dependency frontend & strict CSP**: Embedded web assets under `internal/web/assets/` must not load external CDNs or use inline event handlers / inline `style="..."` attributes (`TestEmbeddedPortalAssetsAndStrictCSPCompliance` enforces this).
3. **Security hygiene**: Never commit `.env`, database files, keys, or real API tokens. All new outbound HTTP clients must use `SafeHTTPClient` and `ValidateOutboundURL` (`internal/management/ssrf.go`).
4. **License**: All contributions are licensed under the [Apache License 2.0](LICENSE).
