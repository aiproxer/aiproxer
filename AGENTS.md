# AIProxer: help for installation and configuration agents

AIProxer (`aipstd`) is a self-hosted proxy between AI clients and model providers.
It translates supported API dialects, routes requests, and provides optional
session-reliability and safety features. This is the MIT-licensed open-source
core. It is **alpha software**: consult the documentation for limitations rather
than assuming every client/backend combination is supported.

## Install and start

- Download a matching binary from [Releases](https://github.com/aiproxer/aiproxer/releases)
  when available, and verify its published checksum.
- To build from source, use the toolchain declared in `go.mod`:
  `go build -trimpath -o aipstd ./cmd/aipstd` (use `aipstd.exe` on Windows).
  The host build needs Go; optional connectors may have additional requirements.
- Copy the annotated [`config.yaml`](config.yaml) to a local configuration file.
  [`config/examples/`](config/examples/) contains provider-specific examples;
  some require separately installed connectors or provider credentials.
- Set provider credentials through the environment variables named in that
  configuration. Never put real credentials into source control or chat output.

```sh
aipstd check-config --config /path/to/config.yaml
aipstd routes --config /path/to/config.yaml
aipstd inventory --config /path/to/config.yaml
aipstd serve --config /path/to/config.yaml
```

Validate after each edit. `routes` and `inventory` inspect configured routing and
models; they do not prove credentials or upstream availability. For a configured
backend, use `aipstd doctor --instance <backend-id> --config <path>` and then a
small real request to verify the complete path.

Point a compatible client at the configured frontend, for example
`OPENAI_BASE_URL=http://127.0.0.1:8080/v1` or
`ANTHROPIC_BASE_URL=http://127.0.0.1:8080`. Match the client's API dialect to the
enabled frontend. Client-to-proxy authentication is separate from provider
credentials; follow the selected access mode's requirements.

## Find the right guide

| Need | Read |
| --- | --- |
| Overview and getting started | [`README.md`](README.md) |
| Configuration and examples | [`config.yaml`](config.yaml), [`config/examples/`](config/examples/) |
| Optional connector installation and trust | [`docs/backend-plugins/operator.md`](docs/backend-plugins/operator.md) |
| Custom compatible providers | [`docs/custom-compatible-backends.md`](docs/custom-compatible-backends.md) |
| Deployment and operational limitations | [`docs/operations-limits.md`](docs/operations-limits.md) |
| Reload configuration | [`docs/runtime-config-reload.md`](docs/runtime-config-reload.md) |
| Database setup | [`docs/database-persistence.md`](docs/database-persistence.md) |
| Secret protection | [`docs/secrets-guard.md`](docs/secrets-guard.md) |
| Other features and client integrations | [`docs/`](docs/) |

## Safety

Keep the default loopback bind for personal use. Do not expose a listener or
management endpoint without configuring the required authentication. Do not
bypass validation, authentication, or secret protection to make a client work.
Prefer supported configuration and connectors over source edits. Ask before
changing existing services or data, and retain a rollback copy of configuration.
For troubleshooting, report the version, failing command, redacted configuration,
and relevant logs—never credentials, private transcripts, or customer data.
