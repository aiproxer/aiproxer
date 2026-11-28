# Stock client request corpus

Each request file records the client, installed version, endpoint path, and
JSON body. Requests came from the named stock client or official Python SDK
against a local capture endpoint using synthetic prompts and credentials.
Only the sanitized body and source metadata are committed.

Agent prompt text, tool descriptions, and client-generated IDs were replaced
with test values. Tool lists were reduced to representative declarations and
external tool namespaces were removed. The fixtures retain the original
request fields, types, roles, order, and content block shapes. No request
headers or raw captures are included.

The producer test mounts the matching standard frontend. The OpenAI SDK
Responses body also exercises the OpenResponses mount with its route prefix
and a synthetic session header. The Gemini SDK body uses the stock proxy's
`/v1beta/` mount. Its fixture records the original `/v1/` capture path.
SystemOne serves decisions and has no matching inference-client request in
this corpus. Its own contract tests cover that operation.

The canonical files record what reaches the executor, including invocation
metadata. They omit generated call and A-leg IDs and the synthetic
OpenResponses session header. Each golden includes the digest of the compacted
capture body so even edits to fields the frontend cannot currently represent
require review. Review changed goldens against the
capture and the relevant protocol reference before accepting them.

Run the producer and consumer contracts.

```sh
go test ./internal/testkit/contract/backend -run '^TestClientCorpus_' -count=1
```

After reviewing a deliberate canonical change, regenerate the producer files
with the producer's update flag.

```sh
go test ./internal/testkit/contract/backend -run '^TestClientCorpus_Producers$' -update-client-corpus
```

The consumer test uses stock in-process backend factories and a loopback
collector. It exercises the stock executor's candidate admission and checks
whether the encoder sends a request or returns a named rejection. Optional
executable connectors and individual profile variants have separate contract
suites.

The Claude Code capture retains the original `thinking` and
`context_management` controls. The producer currently leaves both out of the
canonical call. The golden records that gap, and the original input stays
available for [#2215](https://github.com/aiproxer/aiproxer-enterprise/issues/2215).
See the vendor documentation for the controls' effects.
[Thinking](https://platform.claude.com/docs/en/build-with-claude/thinking) ·
[Context editing](https://platform.claude.com/docs/en/build-with-claude/context-editing)
