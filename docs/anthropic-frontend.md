# Anthropic Messages frontend

The `anthropic` frontend serves `POST /v1/messages` for clients that speak the
Anthropic Messages API, translating them into canonical calls. This page covers
the operator-visible behaviour of cache controls, request-level `output_config`,
and per-message controls on inline `role: system` messages.

## `empty_system_messages`

```yaml
plugins:
  frontends:
    - id: anthropic
      enabled: true
      config:
        empty_system_messages: serve   # default
```

| Value | Behaviour |
| --- | --- |
| `serve` (default) | Serve the turn after the reductions below. The first request that produces each reduction class emits its generation-scoped notice. |
| `reject` | Refuse any request that carries a contentless inline system carrier, before routing. |

An unknown value fails plugin configuration decoding, and a generation whose
resolved policy is unknown fails at composition instead of serving.

## `per_message_controls`

```yaml
plugins:
  frontends:
    - id: anthropic
      enabled: true
      config:
        per_message_controls: serve   # default
```

| Value | Behaviour |
| --- | --- |
| `serve` (default) | Serve the message after the reductions below. The first request that produces each reduction class emits its generation-scoped notice. |
| `reject` | Refuse any inline `role: system` message that declares a control this frontend cannot forward (`output_config` or `clear_at`), before routing. A contentless carrier without controls stays governed by `empty_system_messages`. |

## `cache_control_policy`

```yaml
plugins:
  frontends:
    - id: anthropic
      enabled: true
      config:
        cache_control_policy: serve   # default
```

| Value | Behaviour |
| --- | --- |
| `serve` (default) | Preserve supported block breakpoints on a capable direct Anthropic candidate. Report unsupported positions and omit only that semantic for incapable candidates, with one content-free downgrade record per attempt. |
| `reject` | Refuse unsupported breakpoint positions before routing. Exclude candidates that cannot represent the client's automatic directive or ordered breakpoints before contacting them; a capable fallback can still serve the request. |

A top-level `cache_control: null` is equivalent to omission and allows configured
operator enrollment. Null controls on blocks are not breakpoints. The frontend
rejects malformed or duplicate directives in either mode. It does not turn block
breakpoints into automatic caching, reorder them, or change the position of content.
It also refuses layouts Anthropic would reject: more than four explicit breakpoints,
more than three when a top-level directive is present, a one-hour marker after a
shorter one, or a conflicting marker on the last eligible block. A top-level
directive occupies that last block, so its TTL also follows block TTL order; an
unmarked eligible block after the last marker leaves no conflict there. This policy also
applies to the Claude Code hybrid external arm; hybrid native forwarding keeps the
original wire body. See [prompt caching](prompt-cache.md) for client TTL precedence,
operator fallback enrollment, and provider support.

## What the frontend can carry

Interactive Messages requests carry `stop_sequences`, `thinking` and legacy
`top_k` through routing. Anthropic Messages backends receive them on the legacy
`2023-06-01` upstream contract when the chosen model accepts them. Application
`metadata.user_id` stays scoped to the Anthropic protocol. A client using
`anthropic-version: 2026-10-21` receives a field-specific error for `top_k`.

`routing.protocol_compatibility` controls candidate selection when the target
cannot preserve these generation controls. The default, `degrade`, reports each
unsupported field once per dispatched attempt in `protocol_field_degraded`
and `aip_protocol_field_degradations_total`. The report carries field names
and reasons, with no field values. Set the policy to `reject` to exclude those
candidates before sending an upstream request.

OpenAI Chat can take up to four stop sequences when the model supports
`stop`. Gemini can take up to five, and Gemini 2.5 models accept numeric
thinking budgets within model-specific limits. Gemini models with fixed
top-k cannot carry a different sampling threshold. Responses has no stop
sequence parameter. For supported OpenAI models, AIProxer maps enabled
thinking to low effort and adaptive thinking to medium effort, reporting the
loss of exact thinking behavior. An explicit request to disable thinking
uses `none` only where the model supports it. The separate
`routing.attempt_policy` continues to govern replay of prior reasoning.

The request-level `output_config.effort` is carried onto the canonical
generation options (`Options.ReasoningEffort`). A native Anthropic backend
forwards it upstream as `output_config.effort`. A compatible backend leaves the
field off because those upstreams are not guaranteed to accept it; capability
negotiation then strips the canonical effort and logs the downgrade, so the
loss is explicit rather than silent.

Every other request-level `output_config` field (`format`, unknown siblings, or
a value that is not an object) is reported, never silently dropped. A malformed
or empty `effort` is reported and not guessed.

## What the frontend cannot carry

Claude Code 2.1.322 in `--bare` mode sends a per-turn control message:

```json
{"role": "system", "content": [], "output_config": {"effort": "medium"}}
```

The vendor SDK documents two per-message fields on a `role: "system"` input
message: `clear_at` (a rendering lifetime) and `output_config` (per-turn output
configuration; `format` stays request-level only). The canonical call has no
per-message carrier for either, and the frontend does not forward per-turn
`output_config.effort`, so serving this message reduces real semantics. The
request-level value is forwarded independently; a carrier's per-turn effort is
reported whenever it declares one, so a notice never implies that a matching
request-level value made something safe.

A `role: "system"` message that **does** carry content and also declares
`output_config` (or `clear_at`) keeps its content and position, but the
per-message control is dropped and reported. Forwarding per-message generation
controls through the canonical call is a public-contract slice of its own and is
deliberately deferred; this page does not claim those controls are preserved.

## Content-bearing inline system messages

A `role: "system"` message that carries text keeps its role and its original
history position: it reaches the Anthropic Messages backend as a `system`-role
wire message, never hoisted into the top-level `system` field and never coerced
onto a user turn. Its text is trimmed of leading and trailing whitespace like
every text block the frontend accepts, so the text is not guaranteed
byte-for-byte.

The adapter applies the vendor placement rules to the canonical projection it
represents, before upstream I/O: a system message cannot be the first entry,
must follow a user message, and must be last or followed by an assistant turn.
Any other shape returns `400 invalid_request_error` locally. Anthropic also
allows a system message after an assistant turn that ends in a server-tool
result; this adapter does not represent server-tool results, so that shape is
refused by the same local check. Only text blocks are accepted there; a non-text
part is refused the same way.

Whether a model accepts an inline system message is decided by the provider, not
by a model list in the proxy. Anthropic documents the shape as supported on
selected models, for example Claude Opus 5.5 (the model in the captured Claude
Code trace), and documents Claude Sonnet 5 as an exception that answers 400.
When the upstream answers 400 to a request that carries an inline system
message, the proxy returns `400 invalid_request_error` with the fixed message
`upstream rejected the mid-history system message`; the provider body is not
forwarded, and the same credential is not retried; the route may still try its
remaining candidates. Clients that implement the documented fallback for a 400 can then retry without system turns.
An upstream 400 without an inline system message, and any 429, 5xx, or transport
failure, keep their existing handling.

The frontend therefore classifies every reduction instead of calling it
loss-free:

| Class | Meaning |
| --- | --- |
| `empty_content` | The contentless carrier was removed from the canonical history. |
| `per_turn_effort_not_forwarded` | The carrier declared an `output_config.effort` this frontend does not forward (matching or differing from the request-level value). |
| `message_fields_not_forwarded` | The carrier declared a field this frontend does not model, such as `clear_at`, an unknown `output_config` sibling, an unknown message field, or a non-string `output_config.effort`. |
| `request_effort_not_forwarded` | The request-level `output_config.effort` was present but not a non-empty string, so no canonical value could be derived. |
| `request_output_config_fields_not_forwarded` | The request-level `output_config` carried a field this frontend does not model (`format`, an unknown sibling, or a non-object value). |
| `content_system_per_turn_effort_not_forwarded` | A served content-bearing system message declared a per-turn `output_config.effort` this frontend does not forward. |
| `content_system_fields_not_forwarded` | A served content-bearing system message declared another field this frontend does not model, such as `clear_at`. |

## Operator notice

The generation-scoped notices emit one warning per reduction class. A class that
first appears on a later request still gets its own notice.

```text
anthropic: empty inline system carrier reduced (not loss-free); set empty_system_messages=reject to refuse
  class=empty_content count=1 scope=first_request_with_this_class_in_this_handler_generation
anthropic: empty inline system carrier reduced (not loss-free); set empty_system_messages=reject to refuse
  class=per_turn_effort_not_forwarded count=1 scope=first_request_with_this_class_in_this_handler_generation
anthropic: request output_config reduced (not loss-free); unsupported fields are not forwarded
  class=request_output_config_fields_not_forwarded count=1 scope=first_request_with_this_class_in_this_handler_generation
anthropic: inline system message controls not forwarded (not loss-free); set per_message_controls=reject to refuse
  class=content_system_per_turn_effort_not_forwarded count=1 scope=first_request_with_this_class_in_this_handler_generation
```

`class` comes from a closed label set and `count` is the number of carriers,
fields, or messages in that request that declared the class. The notice never
contains client text, a path, an effort value, or another message-field value;
its `scope` says it describes the first request in this handler generation that
produced that class, so it is not a request or total counter.

The frontend also emits `protocol_field_degraded` and increments
`aip_protocol_field_degradations_total` once per affected field on each request
it decodes under the serve policy. The reports cover a dropped request-level
`output_config.format` JSON schema, per-message `messages.output_config.effort`,
`messages.clear_at: "next_user_message"` on a text-only system message without
`output_config` or block cache controls, and a valid `cache_control` directive
on an unsupported message block. Repeated
occurrences of the same field in one request produce one report. Malformed or
unknown values and a contentless carrier with no control can still produce a
generation-scoped notice. Strict frontend refusals do not produce a served-loss
report.

## Always refused

These keep their existing refusals regardless of the policy:

- an empty `user` or `assistant` turn, in the middle of history or as the only turn;
- an empty shorthand string system content (`"content": ""`), which is a
  different wire shape from an empty array;
- a history made only of contentless carriers.

## `check-config` coverage

`aipstd check-config` runs the structural validator: effective-config load,
structural registry, default-route and inventory projection. It does **not**
decode every frontend plugin subtree, and the `anthropic` frontend is one of the
subtrees it does not schema-decode. Observed behaviour on this slice:

| Config | `check-config` | `serve` (generation compile) |
| --- | --- | --- |
| `empty_system_messages: serve` / `reject` / absent | `configuration is valid` | serves |
| `empty_system_messages: bogus` | `configuration is valid` | refuses: `compose request plane: anthropic: empty_system_messages must be "serve" or "reject", got "bogus"` |

So `check-config` is structural evidence, not a complete plugin-config audit: a
typo in this key (or in another frontend key such as `namespace_tools`) passes
`check-config` and fails at startup/reload compilation instead. Unit tests in
`internal/plugins/frontends/anthropic` are the authoritative behaviour proof for
this policy.
