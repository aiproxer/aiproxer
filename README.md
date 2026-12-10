# AIProxer

**Any agent. Any model. Your subscriptions. One proxy.**

AIProxer sits between your AI agents and the models they use. Your favourite coding agent can talk to any provider, your existing subscriptions work wherever you work, and long agent sessions keep running when something upstream goes wrong.

> **Alpha / pre-release.** AIProxer is in active development and has not reached a stable release. Expect rough edges, breaking configuration changes between versions, and features that are still maturing. Try it, push it, and tell us what breaks, but don't build anything critical on it yet.

---

## The problems we solve

**Your agent decides your model.** Most AI agents are built around one vendor's API. Want to use Claude Code with a different model, or Codex with a model it doesn't ship with? Normally you can't.
→ AIProxer translates between AI APIs on the fly, so any supported agent can use any supported model.

**You pay for subscriptions you can't use where you work.** You already pay for ChatGPT, Claude, Grok, or other plans, but each one is locked to its vendor's own tools.
→ AIProxer lets you bring the subscriptions and API keys you already have to the agent of your choice. Your subscriptions stay yours: AIProxer never shares or resells a personal plan's allowance to anyone else.

**Long agent sessions die for avoidable reasons.** A rate limit, an exhausted key, a malformed tool call, or a model that quits halfway through the task, and an hour of agent work is gone.
→ AIProxer fails over between providers, repairs broken tool calls, and keeps agents on task, without interrupting your session.

**You can't see or control what your agents do.** Usage is spread across vendors, secrets slip into prompts, and nobody can say what was spent where.
→ AIProxer gives you one place to observe, protect, and control all AI traffic.

---

## What you get in the Alpha

### Connect anything to anything
- **Works with the agents you already use.** AIProxer speaks the OpenAI (Responses and Chat Completions), Anthropic Messages, and Google Gemini APIs. Agents such as Claude Code, OpenAI Codex, Gemini CLI, OpenCode, and any tool that lets you set a custom API endpoint just point at AIProxer.
- **140+ providers out of the box.** OpenAI, Anthropic, Google Gemini, xAI, Meta, DeepSeek, Mistral, Groq, Together, Moonshot/Kimi, MiniMax, Qwen, and many more, ready to use with only an API key.
- **Enterprise clouds.** Azure OpenAI, Google Vertex AI, Amazon Bedrock and SageMaker, Oracle OCI, IBM watsonx, SAP AI Core, Snowflake Cortex, Databricks, and Cloudflare.
- **Model hubs and local models.** OpenRouter, Hugging Face, NVIDIA, Cohere, and Replicate, plus Ollama, llama.cpp, LM Studio, and vLLM for models on your own hardware.
- **Mix models freely.** Use models with completely different APIs in the same session; AIProxer handles the translation.

### Bring your own subscriptions and keys
- **Subscription bridges.** Use your ChatGPT plan (through OpenAI Codex), xAI/Grok, Qwen, MiniMax, Nous Portal, and GitLab Duo accounts with other agents.
- **Your Claude subscription, your way.** Use your own Claude plan through the official Claude Code runtime, for your personal use.

For the experimental, CLI-only native-login/external-subagent split, see
[Claude Code hybrid routing](docs/claude-code-hybrid.md) (live acceptance unverified).
- **Cursor** through its official SDK is experimental and delivered as the standalone [`aiproxer-cursor-sdk`](https://github.com/aiproxer/aiproxer-cursor-sdk) backend plugin. Check the plugin release's supported host version before installing it.
- **Multiple keys per provider.** Register several API keys for one provider. Automatic quota-aware rotation, which moves to the next key before your agent sees an error, is landing during the Alpha.

### Keep long sessions alive
- **Automatic failover.** If a provider fails before it starts answering, AIProxer retries on the next provider in your route.
- **Tool-call repair.** Malformed or truncated tool calls are repaired in flight, and misnamed tools are corrected, so your agent doesn't crash on a model's mistake.
- **Agent loop guard.** Stops models from ending an agent's task before the work is actually done.
- **Stream recovery.** Interrupted responses can resume instead of starting over.

### Route smarter
- **Your routing, your rules.** Ordered failover, weighted load-sharing, and parallel "fastest wins" races, with time-to-first-token budgets.
- **Override hard-coded model names.** Map the model names your tools insist on to whatever model you actually want to use.
- **Sticky sessions** keep a conversation on the same backend when that matters.
- **Planner/executor pairing.** Let one model think and plan while another executes.

### Steer models
- **Model-specific instructions.** Fix known quirks of particular models or model families with targeted steering, without touching your agent's prompts.
- **Pre-request policies.** Check requests with a helper model before they reach the main one.

### Save tokens and money
- **Prompt-cache keep-warm** and cache-friendly routing, to cut the cost of cache misses on long sessions.
- **[Cache-health warnings and enrollment](docs/prompt-cache.md)** for monitoring cache reuse and opting in on supported backends.

### Stay safe
- **Secret-leak prevention.** AIProxer can detect your API keys and other configured secrets in outgoing prompts and redact or block them before they reach a model provider.
- **Secure by default.** Local-only by default, explicit authentication for shared deployments, and network access controls including GeoIP filtering.

### See everything
- **Usage metering** across every provider in one place.
- **Prometheus metrics and OpenTelemetry tracing** for your existing monitoring.
- **Live configuration reload** without restarting or dropping connections.

---

## AIProxer Enterprise

AIProxer Enterprise is a separate, closed-source commercial add-on for
organisations that need central governance, cost control, and compliance
across teams. It builds on this open-source core and is not included in this
repository.

This repository contains the complete open-source core.

---

## Get started

1. **Download** an available release archive for your platform (Linux, macOS, or Windows; x64 or ARM64) from [GitHub Releases](https://github.com/aiproxer/aiproxer/releases), and verify it against the published `checksums.txt`.
2. **Configure** your providers in a YAML file, starting from the sample [`config/config.yaml`](config/config.yaml). API keys are read from environment variables, never from the config file.
3. **Check and start** the proxy:

   ```bash
   aipstd check-config --config config.yaml
   aipstd serve --config config.yaml
   ```

4. **Point your agent** at `http://127.0.0.1:8080`, for example with `OPENAI_BASE_URL=http://127.0.0.1:8080/v1` or `ANTHROPIC_BASE_URL=http://127.0.0.1:8080`.

Optional connectors (enterprise clouds, subscription bridges, local runtimes) are installed separately; see the [connector guide](docs/backend-plugins/operator.md). More configuration examples are in [`config/examples/`](config/examples/), and the full documentation is in [`docs/`](docs/).

Before exposing the proxy to real traffic, read [operations limits](docs/operations-limits.md): it states what the process survives, what it needs in order to shut down safely, the configured resource bounds, and which deployment limits are supported.

### Choosing a Responses frontend

These two frontends implement distinct wire contracts, not interchangeable aliases.

| Frontend | Default create endpoint | Conversation handling |
| --- | --- | --- |
| `openai-responses` (in the sample config) | `POST /v1/responses` | Send full input history or continue by response ID with proxy authentication. Supports [OpenAI Responses namespace tools](docs/openai-responses-namespace-tools.md). |
| `openresponses` | `POST /openresponses/v1/responses` | For clients that speak the dated OpenResponses protocol. Supports `previous_response_id` continuation, compaction, and a configurable WebSocket route. |

For backward compatibility, OpenResponses HTTP create also accepts plain `input` array messages with a `user`, `assistant`, or `system` role and string `content` when `type` is omitted. This is not part of the OpenResponses schema and does not apply to compaction or WebSocket turns. New clients should send `"type":"message"`.

With proxy authentication, `POST /v1/responses` retains continuation history
in a bounded in-memory store when `store` is true, omitted, or null. Send the
returned ID as `previous_response_id` with the next input. IDs are scoped to the
authenticated principal and frontend. History expires after 24 hours or when
the frontend generation is retired. This storage supports create continuation.
Requests without an authenticated principal can send full input history.
For those requests, explicit `store: true` becomes `store: false` and logs
`store_not_retained`. Set `strict_store: true` in the frontend's plugin config
to refuse unauthenticated `store: true` with HTTP 400.

Operators serving clients that resend full history can set
`stateless_by_default: true` in the frontend's plugin config. For
authenticated requests without `previous_response_id`, an omitted or null
`store` is then treated as `store: false`: the proxy does not retain the
turn, asks the backend to do the same, logs `reason=stateless_by_default`,
and the response reports `store: false`. Explicit `store: true`/`false`,
continuation via `previous_response_id`, and unauthenticated requests are
unchanged; routes that cannot honor the opt-out return HTTP 400 before
upstream I/O.

When `store` is false, the proxy skips continuation storage and the built-in
`openai-responses` backend forwards the opt-out. Routes that cannot honor it
return HTTP 400 before upstream I/O. Otherwise, omitted or null `store` uses
the backend's storage default. [Responses storage policy](docs/backend-plugins/operator.md#responses-storage-policy)

The built-in `openai-responses` backend forwards `truncation: "auto"` and
`"disabled"`. Routes without automatic truncation support receive the full
input, which can exceed the backend's context window. Set
`strict_truncation: true` to require backend support for `"auto"`.

The `openresponses` frontend accepts the SDK defaults `include: []` and
`truncation: "disabled"`. A continuation chain starts on the frontend that
will resolve its response IDs.

---

## Open core, MIT licensed

AIProxer is free and open-source software under the MIT licence. This repository is the complete open-source core and is useful on its own for individuals and single operators. AIProxer Enterprise is a separate commercial edition for organisations.

Found a bug or missing a provider or agent? [Open an issue](https://github.com/aiproxer/aiproxer/issues). Alpha feedback directly shapes what we build next.
