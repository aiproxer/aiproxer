# Local-provider smoke checks

Use a provider running on your own machine to check configuration, routing,
streaming, and tool-call handling without sending data to a hosted API.
See [sample configuration](../config/config.yaml) and [backend plugin operations](backend-plugins/operator.md)
for credentials, connector installation, and transport settings.

## Build and validate

Read the Go toolchain directive in `go.mod`, install that toolchain, then:

```sh
make build
./dist/aipstd check-config --config config.yaml
./dist/aipstd inspect --config config.yaml
./dist/aipstd routes --config config.yaml
```

The sample configuration must be adapted to a connector and provider you have
installed. For OpenAI-compatible local endpoints, start with
[`custom-openai-legacy-compatible.yaml`](../config/examples/custom-openai-legacy-compatible.yaml).
Keep real credentials in environment variables; do not commit them to YAML.

## No-key local stub

The `local-stub` backend returns deterministic text, so configuration, routing,
streaming, and the diagnostics commands can be checked without a provider
account or credentials. It ships as an optional executable connector:
`make package-minimal` stages the standard set, and `make package-full` adds the
optional connectors, including `localstub`.

```sh
make package-full PACKAGE_DEST=.aip-plugins
# or stage only the connector this example needs:
go run ./tools/backendplugin/package_plugins -profile full -dest .aip-plugins/full -select localstub
./dist/aipstd check-config --config config/examples/dogfood-local-stub.yaml
./dist/aipstd routes --config config/examples/dogfood-local-stub.yaml
./dist/aipstd inventory --config config/examples/dogfood-local-stub.yaml
```

[`config/examples/dogfood-local-stub.yaml`](../config/examples/dogfood-local-stub.yaml)
discovers `.aip-plugins/full/localstub`, listens on `127.0.0.1:18080`, and routes
`dogfood-local:stub-default`. Start it and point a client at the frontend path
that `routes` prints:

```sh
./dist/aipstd serve --config config/examples/dogfood-local-stub.yaml
curl --fail http://127.0.0.1:18080/healthz
```

The stub proves the proxy path, not provider behavior. Remote extraction and
other provider-backed features stay disabled in that example.

## Check the proxy

Start your provider, configure its base URL and model, and start the proxy:

```sh
./dist/aipstd serve --config config.yaml
```

In another terminal:

```sh
curl --fail http://127.0.0.1:8080/healthz
```

Use the frontend path printed by `routes` for inference. Check both a normal
request and the same request with streaming enabled. Include the configured
frontend authentication header where required. A health response alone does
not prove inference works: verify that your provider received the request and
that the proxy returned meaningful content.

For tool-capable models, also verify that tool-call arguments are valid JSON,
that the matching tool result is accepted, and that the next model turn
completes. Local providers differ in their support for tools, reasoning fields,
and streaming.

## Optional PowerShell checks

The following scripts exercise local provider endpoints and fail if the proxy
does not return content. Read their parameter declarations before use:

- [Ollama](../scripts/ollama-text-smoke.ps1)
- [LM Studio](../scripts/lmstudio-text-smoke.ps1)
- [llama.cpp](../scripts/llamacpp-text-smoke.ps1)
- [vLLM](../scripts/vllm-text-smoke.ps1)

They require the corresponding provider to be running. Do not expose local
provider ports or proxy administration endpoints to untrusted networks.
