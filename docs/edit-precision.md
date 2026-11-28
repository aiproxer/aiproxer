# Edit Precision

Opt-in, one-request sampling-temperature reduction after a failed file edit.

When the latest feedback in an incoming request shows that a file-edit tool call
failed, AIProxer lowers the sampling temperature of that request before the
candidate call is dispatched, so the agent's retry samples more precisely.

**Lower temperature is a recovery heuristic, not a measured improvement in edit
success.** The feature does not measure its own effect, and no claim is made
that it improves edit precision for any model. It is opt-in: it changes nothing
unless an operator enables it *and* declares which backend/model pairs accept a
`temperature`.

| Property | Value |
|---|---|
| Feature plugin id | `edit-precision` |
| Package | `internal/plugins/features/editprecision` |
| Default | Disabled |
| Contribution | One `request.AttemptTransform` on the attempt-transform plane, `FailOpen` |
| Effect | Lowers `GenerationOptions.Temperature` on the selected candidate's canonical call for one request |
| State | None; the decision is a function of the incoming request only |
| Retries | None; the feature retries, replays, and re-requests nothing |
| Observability | One content-free structured log record per evaluated candidate |

## 1. What the feature can observe

### 1.1 The authoritative trajectory

The feature reads the candidate's canonical call (`aipapi.Call`) only. It never
sees a provider response, an HTTP status, or a tool invocation.

Exactly one trajectory is authoritative:

- When `call.HasItemAuthority()` is true (`call.Items != nil`, including an empty
  slice), only `call.Items` is read. Tool-result feedback is an
  `ItemKindToolResult` item (its `ToolResult.Output` and the text parts of
  `ToolResult.Parts`), or an `ItemKindMessage` item whose role is tool.
- Otherwise only `call.Messages` is read. Tool-result feedback is `RoleTool`
  messages with `PartToolResult` content (both its `Text` and its structured
  `Content`) and `PartText`.
- `Messages` and `Items` are never scanned as two independent histories.
- Instructions (system and developer entries), assistant text, reasoning and
  compaction entries, and item kinds other than tool result are never read.

### 1.2 The latest-feedback window

The scan covers the **newest contiguous run of tool-result entries** at the end
of the authoritative trajectory:

- The walk starts at the newest entry and keeps reading while the entry is
  tool-result feedback.
- It stops at the first entry that is not: an assistant message, an assistant
  tool execution, a reasoning or compaction item, an instruction, or any other
  item kind. That stop is a hard boundary, so a failure that a later assistant
  turn already answered is never read again.
- A single terminal user message is read on its own, because some harnesses
  forward tool failures as user text. That message also ends the window: a user
  turn restarts the agent loop, so feedback behind it is stale.
- User-authored text has its fenced code blocks removed before matching (§7.3).
  Tool results keep their fences: tool output is the feedback channel.

An entry counts once per message (message authority) or once per item (item
authority), not once per part. The parts of one entry share that entry's
per-result byte budget and the window's total budget.

### 1.3 Bounded scan

| Configuration key | Default | Minimum | Meaning |
|---|---|---|---|
| `max_recent_items` | 8 | 1 | Feedback entries read, counted from the newest entry backwards |
| `max_scan_bytes_per_result` | 8192 | 1 | Bytes of one feedback entry that any pattern sees |
| `max_total_scan_bytes` | 16384 | 1 | Bytes all patterns see across the whole window, spent newest entry first |

The budgets are strict: a regular expression never sees more bytes than
`min(max_scan_bytes_per_result, remaining total)`. An oversized entry is
inspected **from its end only**, because a harness normally puts the failure
message last; the skipped head is never matched. A scan that stops on a limit
without a match is reported as a skip (§6), never silently as "nothing
matched".

### 1.4 Only forwarded feedback is observable

The proxy does not run the editor, the tool, or the harness. A failed edit is
visible only if the harness submits the failure as tool-result feedback (or as
terminal user text) on the next request. An edit that failed without reaching
the proxy cannot trigger the feature.

## 2. Built-in failure signatures

Fifteen built-in signatures, each with a stable versioned ID. Matching is
case-insensitive, and `.` spans newlines. Changing what a signature matches
requires a new ID version, so an outcome an operator already watches never
changes meaning. The matched text is never recorded; only the ID is.

| Pattern ID | Failure recognized |
|---|---|
| `cline.search-replace-mismatch.v1` | Cline: the SEARCH block does not match anything in the file |
| `cline.search-replace-inexact.v1` | Cline: the SEARCH block content does not match exactly |
| `roo.fuzzy-match-missing.v1` | Roo Code / KiloCode: no sufficiently similar match found |
| `roo.diff-apply-failed.v1` | Roo Code / KiloCode: unable to apply a diff to a file |
| `gemini.edit-string-not-found.v1` | Gemini CLI: could not find the string to replace |
| `gemini.edit-occurrence-mismatch.v1` | Gemini CLI: expected N occurrences but found M |
| `gemini.edit-zero-occurrences.v1` | Gemini CLI: 0 occurrences found |
| `aider.unified-diff-no-match.v1` | Aider `UnifiedDiffNoMatch` hunk failure |
| `aider.unified-diff-not-unique.v1` | Aider `UnifiedDiffNotUnique` hunk failure |
| `crush.old-string-not-found.v1` | `old_string` not found in content |
| `crush.old-string-not-unique.v1` | `old_string` appears multiple times in the content |
| `opencode.patch-fuzzy-match.v1` | OpenCode: patch applied with fuzzy matches |
| `opencode.apply-patch-verify-failed.v1` | OpenCode: `apply_patch verification failed` |
| `opencode.expected-lines-not-found.v1` | OpenCode: failed to find expected lines in a file |
| `generic.hunk-failed-to-apply.v1` | Generic failed patch application / hunk verification |

Not triggers: ordinary test failures, compile failures, shell errors, model
refusals, generic "the tool execution failed" wrappers, and the bare word
"error". Structured tool-result content is matched as raw bytes: a signature
inside a structured payload counts, and a payload of an unexpected shape
contributes no text rather than failing the request.

## 3. One-request semantics

For each candidate attempt of an incoming request, the feature:

1. Reads the candidate's canonical call and runs the detector (§1).
2. Resolves whether a temperature override is allowed for that candidate (§4.3).
3. Computes the adjusted temperature.
4. Writes it to that candidate's `GenerationOptions.Temperature` on a fresh
   allocation.
5. Continues the candidate; upstream execution proceeds normally.

The adjustment is:

```
if the client sent no temperature: adjusted = target
else if the client's temperature <= target: unchanged
else:                                     adjusted = target
```

The feature **never increases** a temperature and never strips one. A client
that already sent a lower value keeps its own value (reported as
`already_lower`). A client that sent no value gets the target. A candidate that
is not supported, or whose support is unknown, is left byte-for-byte as the
client sent it.

Only `GenerationOptions.Temperature` is written. `top_p`, `top_k`, reasoning
effort, reasoning probability, maximum output tokens, prompt content, tools, and
history are untouched, and no corrective instruction is injected.

The effect is one request only:

- The feature makes no extra model request, retries nothing, and replays
  nothing; ordinary routing, retry, and billing policy are unchanged.
- The reduced temperature is never persisted as a session default. A later
  request with no fresh failure feedback uses its own options.
- The A-leg (client-facing) canonical input is not modified; the write happens
  on the attempt's clone.
- Each candidate is evaluated independently. A failover from a lowered supported
  candidate to an unsupported one leaves the second candidate's options exactly
  as the client sent them.
- The transform is fail-open: it always continues the candidate, never excludes
  it, and never fails the request for a state it cannot reason about.

Streaming and non-streaming frontend requests that decode to the same canonical
trajectory reach the same decision.

## 4. Configuration

### 4.1 Enablement

The outer `plugins.features[].enabled` row is authoritative; there is no
`enabled` key inside `config` (it is rejected as an unknown key). A missing row
and a disabled row are equivalent: no transform is built, no scanner state is
allocated, and calls, routing, and responses are unchanged.

### 4.2 Configuration keys

```yaml
plugins:
  features:
    - id: edit-precision
      enabled: true            # opt-in; absent or false = feature off
      config:
        target_temperature: 0.2       # default 0.2; finite, in [0.0, 2.0]
        max_recent_items: 8           # default 8; at least 1
        max_scan_bytes_per_result: 8192  # default 8192; at least 1
        max_total_scan_bytes: 16384   # default 16384; at least 1

        model_rules:                  # default: empty (nothing is supported)
          - backend_id: "openai-responses"
            model_pattern: "^my-verified-temperature-model$"
            temperature_support: supported
            temperature: 0.2          # optional; defaults to target_temperature

          - backend_id: "my-compatible-backend"
            model_pattern: "^reasoning-only-model$"
            temperature_support: unsupported
```

A disabled, self-contained example ships as
[`config/examples/edit-precision.yaml`](../config/examples/edit-precision.yaml).

### 4.3 Support resolution

Every candidate resolves to exactly one support state. Only `supported` allows
an override; an enabled feature is never evidence that a model accepts a
temperature.

Precedence, per candidate:

1. **Built-in prohibition.** A backend whose ID starts with `openai-codex` or
   `openai-chatgpt-plan` is `unsupported`, always (§5).
2. **Any matching `unsupported` rule** makes the candidate `unsupported`, even
   if another configured rule also matches it as `supported`.
3. **The first matching `supported` rule in configuration order** makes the
   candidate `supported` and supplies its `temperature` when set, otherwise
   `target_temperature`.
4. Otherwise the state is `unknown`, which skips.

An empty `model_rules` list is a distinct state (`skipped_no_rule`): nothing is
supported. With no positive rule, no candidate is ever overridden.

A rule matches when:

- `backend_id` equals the candidate's resolved backend ID exactly (leading and
  trailing whitespace is refused at configuration time), and
- `model_pattern` is found in the candidate's effective model. The pattern is a
  case-insensitive RE2 **search**, not a full match; anchor it with `^` and `$`
  for exactness. See §7.1 for which model identity is matched.

### 4.4 Rejected configurations

These are refused when the configuration is decoded, so the feature fails at
startup rather than at request time:

- an unknown key anywhere in the subtree, including `enabled`;
- a non-finite (NaN, ±Inf) or out-of-range (`< 0` or `> 2`) temperature, global
  or per rule;
- a scan budget below 1;
- an empty, padded, or oversized (`> 128` bytes) `backend_id`;
- an empty, oversized (`> 256` bytes), or invalid RE2 `model_pattern`;
- a missing or unknown `temperature_support` value;
- two rules with the same `backend_id` and identical `model_pattern` text,
  whatever their support value;
- a `supported` rule whose `backend_id` starts with `openai-codex` or
  `openai-chatgpt-plan` (§5);
- more than 64 `model_rules`.

A configuration error is reported at startup. The request path never compiles a
regular expression: built-in signatures and every model pattern are compiled
once, at construction.

### 4.5 Where the configuration lives

The feature has no CLI flags, no environment aliases, and no external pattern
files. It is configured only through its `plugins.features` row. The
standard distribution registers the `edit-precision` factory; a deployment that
does not add an enabled row gets no feature, even when the factory is present.

## 5. Why the Codex and ChatGPT-plan routes are excluded

Two route namespaces are blocked in code, unconditionally. Both are namespaces
whose connector does not forward a temperature, so a written value would be
dropped or refused while the feature recorded `applied`.

| Namespace | Routes today | Why the namespace is blocked |
|---|---|---|
| `openai-codex` | `openai-codex`, `openai-codex-app-server`, any future `openai-codex-*` | The legacy Codex payload builder rejects `temperature`, `top_p`, and `max_output_tokens` locally, before any HTTP request is built, and the app-server route maps only `Verbosity` and `ReasoningEffort` and never reads `Temperature`. |
| `openai-chatgpt-plan` | `openai-chatgpt-plan`, the reserved `openai-chatgpt-plan-app-server`, any future `openai-chatgpt-plan-*` | The Sign in with ChatGPT (SIWC) connector's preview policy lists `temperature`, `top_p`, and `max_output_tokens` as unsupported generation options. Under the default `interoperable` posture it omits the field and records an omission; under `strict` it refuses the request. |

Any backend whose ID starts with either prefix is therefore blocked in code:

- a candidate on any such route is `skipped_unsupported` even when no rule
  mentions it, and
- a `supported` operator rule naming such a backend is a configuration error.

This is independent of configuration and cannot be relaxed from YAML.

**The SIWC case is the one that makes the distinction in §6 load-bearing.** The
SIWC route is the current ChatGPT-plan implementation, and it deliberately does
not forward a temperature: the interoperable posture omits the field with an
omission record, and the strict posture turns the same call into a rejected
request. An `applied` record on that route would therefore describe a write the
connector discarded, and under strict it would turn the feature's own write into
a request failure. Blocking the namespace is what keeps `applied` honest.

For the legacy Codex routes the feature also does not rely on the connector's
`openai_codex.ignore_unsupported_gen_params` compatibility setting: that setting
*drops* an unsupported generation option, so an override would not take effect
and the operator would see no signal. Because the feature never injects into a
blocked candidate, no feature-induced payload error is possible on either path.

The block is written against prefixes rather than a fixed list of route IDs,
because both connectors grow routes under their namespaces. Adding a route
under either namespace needs no change to this feature.

Legacy retirement: the `openai-codex` HTTP factory is scheduled to be removed by
`.kiro/specs/openai-chatgpt-plan-go-connector-migration/` Requirement 13 after
its validation gate, and the legacy `openai-codex-app-server` factory stays until
#1633. The `openai-codex` block stays in place until those routes are gone. The
`openai-chatgpt-plan` block stays because the SIWC route does not forward a
temperature today.

Future: a blocked route may in fact accept and forward a temperature. Narrowing
the block needs evidence and a later slice; nothing here prevents that, and this
document makes no claim about it today.

## 6. Telling an applied override from a skip

The feature emits exactly one structured, content-free record per evaluated
candidate, at the log message `edit-precision: candidate evaluated`. Every
record carries:

| Attribute | Meaning |
|---|---|
| `feature_id` | Always `edit-precision` |
| `outcome` | The bounded result vocabulary below |
| `pattern_id` | The built-in signature that matched, omitted when none did |
| `backend_id` | The candidate's resolved backend ID, omitted when empty |
| `trace_id` | Attempt correlation, omitted when unavailable |
| `a_leg_id` | Attempt correlation, omitted when unavailable |
| `original_temperature_present` | Whether the client's call carried a temperature |
| `applied_temperature_present` | Whether this feature wrote one |

`not_triggered` is logged at debug level, so an enabled but idle feature does not
fill the default log stream. Every outcome the feature actually decided is
logged at info level, so a skip is never silent. Read the records with:

```sh
grep 'edit-precision: candidate evaluated' proxy.log
```

| `outcome` | Meaning | `applied_temperature_present` |
|---|---|---|
| `not_triggered` | The latest feedback carries no built-in signature; the request is untouched | `false` |
| `applied` | The feature wrote the resolved temperature into the candidate's canonical call. It does not confirm that the backend forwarded or honoured it. | `true` |
| `already_lower` | The client's temperature was already at or below the target and was kept | `false` |
| `skipped_unsupported` | The backend is blocked in code, or a matching rule says unsupported | `false` |
| `skipped_unknown` | Rules exist but none names this backend and model | `false` |
| `skipped_no_rule` | No `model_rules` are configured, so nothing is supported | `false` |
| `skipped_scan_limit` | A scan budget stopped the read before the window was covered, and no signature matched | `false` |
| `internal_error` | The request carried a temperature the feature cannot reason about (non-finite or outside `[0, 2]`); the call was left as received | `false` |

Only `applied` means the feature wrote a temperature. It is not a claim that the
backend honoured the value, or even that the value reached the provider:
whether a backend accepts the temperature is the operator's assertion (§7.1),
and the feature cannot observe the outcome. The SIWC route is the concrete case:
its preview policy omits `temperature` under the default `interoperable` posture
and refuses the request under `strict`, so an omission there is not evidence that
the value was used. That is why the namespace is blocked (§5) instead of being
left to an operator rule. A skip is never reported as a written temperature.
`already_lower` means the client's own value is in force; it is not an override
by this feature.

Never recorded: tool output, file paths, patch text, prompts, matched
substrings, model names, or session identifiers. `backend_id` is the resolved
backend ID from operator configuration, not a Prometheus label. The feature adds
no metric counters; the structured records are the observable surface.

Correlate a record with the attempt it belongs to through `trace_id` and
`a_leg_id`, and with the candidate through `backend_id`. A request that fails
over logs one record per evaluated candidate, so an `applied` record followed by
a `skipped_*` record is normal.

## 7. Limits

### 7.1 Rules match the logical model, not the native wire model

`model_pattern` is matched against the effective model the host reports for the
candidate: the alias-expanded **logical** routing identity. The backend wire
model is a separate identity that the attempt seam does not carry, and this
slice adds no public contract to reach it.

Operator consequence: verify that the logical model you route to accepts a
temperature **on every native backend it can reach**. A rule cannot distinguish
two native targets behind one logical name. A `supported` rule is safe only when
the logical model's native binding on that backend accepts a temperature; the
feature cannot verify it.

### 7.2 False positives that lower the temperature once

Both are accepted, bounded, and not fixed in this slice:

- **Tool output that quotes a signature triggers.** Reading a file that contains
  one of the signature strings is the typical case. The feature reads tool
  output as feedback, so a quoted failure looks like a failure.
- **An unfenced quote of a signature in terminal user text triggers.** A pasted
  error log can lower the temperature unless it is inside a fenced code block.

In both cases the effect is one request's temperature; the feature is opt-in,
and the next request is unaffected.

### 7.3 Fence handling has three boundaries

- Fenced code blocks are removed only in **terminal user text**, and only when
  the fence marker starts a line indented by at most three columns. Tool results
  are never fence-stripped: a harness that wraps its output in a fence would
  otherwise lose every detection without any signal.
- Only **fenced** blocks are removed. A signature inside an inline single-backtick
  code span in user prose still triggers.
- Fence tracking is limited to one terminal user message, and when user prose
  exceeds the scan budget only a bounded trailing portion is inspected. A fence
  that opens before that trimmed tail is not seen, so a signature inside it can
  still trigger.

### 7.4 A provider rejection of the override is not observable

The feature cannot see an upstream `400` or any other provider response. If a
provider rejects the lowered temperature, normal error handling applies
unchanged: the runtime's existing retry and failover policy decides what
happens. The feature does not detect that rejection, does not restore the
original temperature, and does not retry.

### 7.5 A non-canonical client temperature is refused

If a triggered request to a supported candidate carries a temperature that is
NaN, infinite, or outside `[0, 2]`, the feature leaves the call exactly as
received and reports `internal_error`. An unsupported candidate reports
`skipped_unsupported` for the same request, and an untriggered request reports
`not_triggered`. It does not replace an invalid value with the target, because
that would silently turn an invalid request into a valid one and hide the
client's error.

### 7.6 Only code that the proxy already runs

Nothing here observes a tool, an editor, or a provider. A failure the harness
does not forward through the proxy is invisible (§1.4), and a response-side
signal is outside this feature's read path.

## 8. Not implemented (future work)

These are explicitly not part of the current behavior. They are listed so an
operator does not expect them:

- **Narrowly classified provider rejection, then a retry.** A future slice may
  classify a specific provider error shape at the runtime retry boundary and
  retry once with the original temperature. Today no such classification, retry,
  or HTTP replay exists.
- **Allowing a blocked route.** Needs evidence that the route accepts and
  forwards a temperature (§5). Today that covers the `openai-codex` routes and
  the `openai-chatgpt-plan` (SIWC) namespace.
- **Retiring the legacy `openai-codex` block.** The legacy HTTP factory is
  scheduled for removal by
  `.kiro/specs/openai-chatgpt-plan-go-connector-migration/` Requirement 13, and
  the legacy `openai-codex-app-server` factory stays until #1633. The block
  stays until those routes are gone.
- **Measuring the effect.** Whether a lower temperature improves edit success is
  unmeasured and out of scope. The feature is a heuristic.

## 9. Related

- Implementation: `internal/plugins/features/editprecision/` (`detector.go`,
  `signatures.go`, `config.go`, `attempt.go`, `bundle.go`, `doc.go`).
- Example: [`config/examples/edit-precision.yaml`](../config/examples/edit-precision.yaml).
- Registration: `internal/standardplugins/standard_table.go` and
  `internal/standardplugins/features_install.go`.
- Tests: `internal/plugins/features/editprecision/*_test.go`,
  `internal/standardplugins/edit_precision_feature_test.go`,
  `internal/standardplugins/edit_precision_runtime_integration_test.go`, and
  `connectors/codex/internal/codex/edit_precision_payload_test.go`.
