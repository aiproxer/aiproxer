# Local dogfood workflow

Use the cross-protocol rotation for day-to-day maintainer dogfooding. Use `local-stub` for no-key CI and its local reproduction. The example YAML files live under [`config/examples/`](../config/examples/).

Executable guarantees:

- Every `*.yaml` in `config/examples/` is exercised by [`runtimebundle.InspectRoutes`](../internal/infra/runtimebundle/inspect.go) in [`internal/infra/runtimebundle/example_configs_test.go`](../internal/infra/runtimebundle/example_configs_test.go) (`TestConfigExamples_passInspectRoutes`).
- Cross-frontend smoke against the standard HTTP stack lives in [`internal/stdhttp/dogfood_smoke_test.go`](../internal/stdhttp/dogfood_smoke_test.go).

For stage IDs and SDK surfaces, see [`docs/extension-points.md`](extension-points.md). For explicit runtime config reload (SIGHUP / management API, atomic rename, `check-config` dry-run), see [`docs/runtime-config-reload.md`](runtime-config-reload.md).

## Cross-protocol rotation

Run one pair per day and repeat the three-day sequence for seven days. Start a fresh session for each of the two bare model names. Drive a normal task with streaming and a follow-up turn. Include a tool call and its result when the client supports caller-executed tools. Record the client version, proxy commit, selected bare name, and effective upstream model. File failures using the [dogfood issue template](../.github/ISSUE_TEMPLATE/dogfood.md) with a synthetic request shape.

| Days | Client → upstream | Proxy config | Bare model names | Credential in the proxy process |
| --- | --- | --- | --- | --- |
| 1, 4, 7 | Codex Responses → Anthropic Messages | [dogfood-codex-anthropic.yaml](../config/examples/dogfood-codex-anthropic.yaml) | `claude-haiku-5-5`, `claude-sonnet-5-5` | `ANTHROPIC_API_KEY` |
| 2, 5 | Claude Code Messages → OpenAI Chat Completions | [dogfood-claude-code-chat.yaml](../config/examples/dogfood-claude-code-chat.yaml) | `gpt-5.4-mini`, `gpt-5.4` | `OPENAI_API_KEY` |
| 3, 6 | OpenCode Chat Completions → Gemini generateContent | [dogfood-opencode-gemini.yaml](../config/examples/dogfood-opencode-gemini.yaml) | `gemini-3.6-flash`, `gemini-3.8-flash` | `GEMINI_API_KEY` |

Each example declares its two native IDs inline. The corresponding provider account needs API access to both models. Keep provider keys in the proxy process. The examples use single-user loopback listeners. For clients that expect an auth token, export a separate disposable local value as `AIP_DOGFOOD_CLIENT_TOKEN`.

- **Bare model switching depends on #2214.** The current request path resolves both names to the configured default. To isolate translation before that fix, send a fully qualified `X-AIP-Route` header such as `gemini:gemini-3.8-flash` on a synthetic request. An explicit override checks the backend path. Count a bare-model slot only when each bare name reaches its corresponding upstream model without a route header.
- **Use the function-only Codex profile below for Anthropic.** The stock Codex profile can advertise OpenAI-hosted tools such as web search, which this Anthropic route cannot execute.

Check the effective upstream model using the `X-AIP-A-Leg-Id` response header or the matching A-leg ID from the proxy log. The example diagnostics expose the attempt on loopback. Substitute the port for the active example.

```bash
curl --fail --silent --show-error --get \
  --data-urlencode "a_leg_id=${AIP_DOGFOOD_A_LEG_ID:?set the A-leg ID}" \
  http://127.0.0.1:18141/admin/attempts |
  jq -r '.[] | [.BackendID, .EffectiveModel, .Outcome] | @tsv'
```

### Codex to Anthropic

Start the proxy from the repository root. Codex sends OpenAI Responses requests to the `openai-responses` frontend at `/v1/responses`. The example enables `stateless_codex` on this dedicated mount. For requests with `store:false`, the proxy reports the omission of `client_metadata`, the encrypted-reasoning inclusion, the reasoning summary preference, and `prompt_cache_key`. Reasoning effort and caller-supplied conversation history stay in the request path. The proxy skips response storage, and Anthropic Messages uses the history supplied on each request. The profile also reports and omits Anthropic thinking blocks because Codex cannot replay them as Responses reasoning items. Codex replays the function call and result on the next request, with reduced reasoning continuity.

```bash
: "${ANTHROPIC_API_KEY:?load the provider key into the proxy shell}"
go run ./cmd/aipstd check-config --config config/examples/dogfood-codex-anthropic.yaml
go run ./cmd/aipstd serve --config config/examples/dogfood-codex-anthropic.yaml
```

In the client shell, select the custom Responses provider for this invocation. Repeat with `claude-sonnet-5-5` after checking the first model. The function-only profile disables optional client features that advertise server-native tools. Record the launch flags with the finding. [Codex configuration reference](https://developers.openai.com/codex/config-reference) · [Anthropic model IDs](https://platform.claude.com/docs/en/models/overview)

```bash
: "${AIP_DOGFOOD_CLIENT_TOKEN:?export the local client token}"
codex --model claude-haiku-5-5 \
  -c 'model_provider="aip-dogfood"' \
  -c 'model_providers.aip-dogfood.name="AIProxer dogfood"' \
  -c 'model_providers.aip-dogfood.base_url="http://127.0.0.1:18141/v1"' \
  -c 'model_providers.aip-dogfood.wire_api="responses"' \
  -c 'model_providers.aip-dogfood.env_key="AIP_DOGFOOD_CLIENT_TOKEN"' \
  -c 'web_search="disabled"' \
  --disable multi_agent --disable goals --disable view_image \
  --disable browser_use --disable in_app_browser --disable apps
```

### Claude Code to Chat Completions

```bash
: "${OPENAI_API_KEY:?load the provider key into the proxy shell}"
go run ./cmd/aipstd check-config --config config/examples/dogfood-claude-code-chat.yaml
go run ./cmd/aipstd serve --config config/examples/dogfood-claude-code-chat.yaml
```

In the client shell, use the loopback Messages endpoint. The Read-only tool profile gives a small caller-executed tool loop. Repeat with `--model gpt-5.4`. [Claude Code gateway setup](https://code.claude.com/docs/en/llm-gateway-connect) · [GPT-5.4 mini](https://developers.openai.com/api/docs/models/gpt-5.4-mini) · [GPT-5.4](https://developers.openai.com/api/docs/models/gpt-5.4)

```bash
env -u ANTHROPIC_API_KEY \
  ANTHROPIC_BASE_URL=http://127.0.0.1:18142 \
  ANTHROPIC_AUTH_TOKEN="${AIP_DOGFOOD_CLIENT_TOKEN:?set the local client token}" \
  ANTHROPIC_DEFAULT_HAIKU_MODEL=gpt-5.4-mini \
  ANTHROPIC_DEFAULT_SONNET_MODEL=gpt-5.4-mini \
  ANTHROPIC_DEFAULT_OPUS_MODEL=gpt-5.4 \
  claude --model gpt-5.4-mini --tools Read
```

### OpenCode to Gemini

```bash
: "${GEMINI_API_KEY:?load the provider key into the proxy shell}"
go run ./cmd/aipstd check-config --config config/examples/dogfood-opencode-gemini.yaml
go run ./cmd/aipstd serve --config config/examples/dogfood-opencode-gemini.yaml
```

Save this OpenCode v2 provider configuration as `opencode.json` in a dogfood project. Start OpenCode there with `opencode --standalone` and choose the two entries under `/models` in separate sessions. The provider prefix selects the local client configuration. The explicit `modelID` values are the bare names sent to the proxy. [OpenCode custom providers](https://opencode.ai/docs/providers) · [Gemini 3.6 Flash](https://aistudio.google.com/docs/models/gemini-3.6-flash) · [Gemini 3.8 Flash](https://aistudio.google.com/docs/models/gemini-3.8-flash)

```json
{
  "$schema": "https://opencode.ai/config.json",
  "providers": {
    "aip-dogfood": {
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {
        "baseURL": "http://127.0.0.1:18143/v1",
        "apiKey": "{env:AIP_DOGFOOD_CLIENT_TOKEN}"
      },
      "models": {
        "gemini-3.6-flash": { "modelID": "gemini-3.6-flash" },
        "gemini-3.8-flash": { "modelID": "gemini-3.8-flash" }
      }
    }
  }
}
```

```bash
: "${AIP_DOGFOOD_CLIENT_TOKEN:?export the local client token}"
opencode run --standalone --model aip-dogfood/gemini-3.6-flash "Reply with OK."
opencode run --standalone --model aip-dogfood/gemini-3.8-flash "Reply with OK."
```


## No-key CI and local validation

Use [`config/examples/dogfood-local-stub.yaml`](../config/examples/dogfood-local-stub.yaml) as the default **no-key** configuration (deterministic external `local-stub` connector, all standard frontends enabled for validation). Stage the connector first with `make package-full PACKAGE_DEST=.aip-plugins` (see [`docs/backend-plugins/authoring.md`](backend-plugins/authoring.md) and the operator guide [`docs/backend-plugins/operator.md`](backend-plugins/operator.md)).

Protocol-focused stub examples (same inspect coverage):

| File | Intent |
| --- | --- |
| `dogfood-local-stub.yaml` | General local stub; multi-frontend |
| `dogfood-tool-call-repair.yaml` | Terminal-comma tool-args repair smoke (ADR 0007) |
| `dogfood-tool-call-repair-pending.yaml` | Schema-determined pending-value (`default`) repair smoke |

| `dogfood-tool-call-repair-optout.yaml` | Explicit rollback: malformed tool args pass through unchanged |
| `openai-responses-stub.yaml` | OpenAI Responses-shaped smoke |
| `openai-legacy-stub.yaml` | Legacy OpenAI chat smoke |
| `anthropic-stub.yaml` | Anthropic Messages smoke |
| `gemini-stub.yaml` | Gemini generateContent smoke |

## Commands (from repository root)

Substitute `CONFIG` with the example path you want.

**1. Validate configuration (no listener)**

```bash
go run ./cmd/aipstd check-config --config CONFIG
```

**2. Inspect effective routing (no listener)**

```bash
go run ./cmd/aipstd routes --config CONFIG
```

The JSON includes `effective_default_route`, `effective_default_route_source`, `effective_default_route_model`, `backends`, `model_aliases`, and **`credential_posture`**: `all_local_stub` when every **enabled** backend row uses factory kind `local-stub`, `live_provider` when any enabled backend is not `local-stub`, and `no_enabled_backends` when no backends are enabled. This distinguishes no-key stub operation from hosted backends **without** exposing API keys or other secrets (see requirement 6.3 in the stage-five spec).

`effective_default_route_source` names where the route comes from: `configured`
(the operator named `routing.default_route`), `canonical_default_model` (the
compile-time default of the first enabled backend kind), or
`discovered_inventory` (the default model the backend instance designated in its
runtime inventory). `effective_default_route_model` is the model the route
names; it is empty for a composite route (failover, weighted, parallel),
because such a route can run more than one model.

When the configuration resolves to no default route — an enabled backend whose
kind discovers its models at runtime and whose instance designated no default
model, and no `routing.default_route` — `effective_default_route` is empty and
`effective_default_route_note` names the remedy.

**3. Inspect plugin and extension inventory (no listener)**

Requires registry context: pass the same `--config` path. Example:

```bash
go run ./cmd/aipstd inventory --config CONFIG
```

### Updating CLI JSON goldens (tests)

[`cmd/aipstd/golden_normalize_test.go`](../cmd/aipstd/golden_normalize_test.go) compares `aipstd routes` and `aipstd inventory` output to files under [`cmd/aipstd/testdata/dogfood-local-stub/`](../cmd/aipstd/testdata/dogfood-local-stub/) for [`config/examples/dogfood-local-stub.yaml`](../config/examples/dogfood-local-stub.yaml). If those tests fail after a deliberate change to route or inventory shape:

1. Re-run the same commands locally and capture JSON (or let the test print the diff).
2. Keep the **normalization contract** in `golden_normalize_test.go` in mind: list fields such as `backends` and `frontends` are sorted by `id` (and nested extension lists as documented there) so order flips do not spuriously fail.
3. Update the `*.golden.json` files to match the new **intended** operator-visible shape; do not relax assertions to hide accidental regressions.

**4. Serve**

Explicit:

```bash
go run ./cmd/aipstd serve --config CONFIG
```

Legacy equivalent (same behavior):

```bash
go run ./cmd/aipstd --config CONFIG
```

**5. Minimal request**

After serving with a stub example, exercise the mounted frontend URLs with your client of choice, or rely on the default-suite harness tests above for deterministic stubs. Safe-tail policy is intentionally narrow: a terminal comma is removed only after a complete value; a pending final root property is completed only from an exact compiled-schema `const`, single-valued `enum`, or `default`. The enabled terminal-comma and pending-value fixtures above are exercised by the standard dogfood smoke tests. No `{}` fallback, type-derived `null`, partial-token completion, nested pending path, or escape deletion is performed. The explicit opt-out example is the complete rollback and must replay the malformed original arguments.

**Note:** Stub examples often set `diagnostics.enabled: false`, so **`/healthz` is not mounted** until you enable diagnostics and set `diagnostics.health_path` (default `/healthz`). A quick TCP check is a `GET` on a mounted frontend path (for example **`GET /v1/responses`** returns **405** Method Not Allowed when the OpenAI Responses surface is enabled—proving the listener and mux are up).

## Diagnostics

Stub examples keep diagnostics disabled or loopback-safe where possible. If you enable diagnostics on a non-loopback listener, use [`README.md`](../README.md) guidance: bind safely and/or set `diagnostics.shared_secret` and header `X-AIP-Diagnostics-Secret`.

## Optional live-provider workflows

For additional hosted-provider setups, see [`config/config.yaml`](../config/config.yaml). Run live smoke only in an environment with the provider access it needs.

### vLLM CPU smoke (WSL, no GPU keys)

Proven maintainer path for exercising the **vLLM** OpenAI-compatible backend without hosted API keys: run a tiny CPU model in **WSL**, then drive [`scripts/vllm-text-smoke.ps1`](../scripts/vllm-text-smoke.ps1) from Windows PowerShell. The script defaults to `http://localhost:8000/v1`; pass **`-VllmBaseUrl`** when vLLM listens elsewhere. The script requires a non-empty proxy response by default; use `-ExpectedResponsePattern` only with models that reliably follow the exact smoke prompt.

**1. Start vLLM in WSL** (example venv `~/venvs/vllm-cpu`; model `facebook/opt-125m`; port **18000**):

```bash
python3 -m venv ~/venvs/vllm-cpu
source ~/venvs/vllm-cpu/bin/activate
pip install --upgrade pip
pip install uv
uv pip install vllm \
  --extra-index-url https://wheels.vllm.ai/nightly/cpu \
  --index-strategy first-index \
  --torch-backend cpu

cat > /tmp/vllm-chat-template.jinja <<'EOF'
{% for message in messages %}{% if message['role'] == 'user' %}User: {{ message['content'] }}
{% elif message['role'] == 'assistant' %}Assistant: {{ message['content'] }}
{% elif message['role'] == 'system' %}System: {{ message['content'] }}
{% endif %}{% endfor %}Assistant:
EOF

vllm serve facebook/opt-125m \
  --host 0.0.0.0 \
  --port 18000 \
  --api-key vllm \
  --dtype float \
  --max-model-len 128 \
  --served-model-name opt-125m \
  --chat-template /tmp/vllm-chat-template.jinja
```

The explicit chat template is required for **`/v1/chat/completions`** smoke (including the script's direct preflight and proxy path). Without it, chat requests against base models such as `opt-125m` typically fail with a missing chat-template error.

**2. Run the smoke script from the repository root (Windows PowerShell):**

```powershell
.\scripts\vllm-text-smoke.ps1 `
  -VllmBaseUrl http://127.0.0.1:18000/v1 `
  -VllmApiKey vllm `
  -Model opt-125m
```

WSL2 forwards `127.0.0.1:18000` on Windows to the listener in WSL. On success the script prints `vllm-text-smoke: PASS` and removes its temp config/logs directory; on failure it leaves logs under `%TEMP%\aip-vllm-smoke-*` for inspection.

## Maintainer integration gate (spec task 5.2)

After doc or wiring changes, run repository quality checks and the stage-focused test list from `.kiro/specs/archive/go-stage-five-dogfood-alpha-extension-proof/tasks.md` task **5.2**:

```bash
make quality-checks
go test -parallel=8 ./cmd/aipstd ./internal/core/config/... ./internal/core/diag/... ./internal/plugins/backends/localstub/... ./internal/plugins/features/... ./internal/stdhttp/... ./internal/core/runtime ./internal/pluginreg/... ./internal/archtest/...
```

**Environment notes:** `make test-race` is skipped on Windows (see `Makefile`); nightly CI runs strict race on Linux (`.github/workflows/race-fuzz-nightly.yml`). Optional Postgres-backed tests skip unless `AIP_TEST_POSTGRES_DSN` / `AIP_MANAGED_POSTGRES_DSN` are set (see PR CI workflow). These are normal skips, not failures.
