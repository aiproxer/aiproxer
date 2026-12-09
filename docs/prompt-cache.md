# Prompt cache enrollment and diagnostics

A request-side cache marker only makes a prefix eligible. Only usage from the
provider establishes that a read or write occurred. Account rotation, routing,
provider eviction and a config change can all change effective cache behavior.

## Anthropic Messages

On the direct Anthropic API, a client's top-level `cache_control` takes
precedence over operator enrollment. An explicit `5m` or `1h` is preserved;
if the client omits `ttl`, the proxy leaves it omitted so Anthropic applies
its default. If the client provides no directive, the backend sends none by
default. Set `cache_enrollment: automatic` and `cache_ttl: 5m` (or `1h`) on
that backend to supply a fallback.

Authorized renewal uses the directive from the foreground attempt, not the
operator's fallback TTL. Forwarding a client directive or block breakpoints
does not enable keep-warm or create a renewal target by itself. When a renewal
target already exists, its snapshot reproduces the foreground block markers
and TTLs.

The canonical route preserves client-authored breakpoints on tool definitions,
top-level system text blocks, and direct message text blocks when routed to the
direct Anthropic Messages backend, including omitted TTL. Nested tool-result
content, non-text blocks, and every other destination remain explicit losses or
refusals under the [Anthropic frontend policy](anthropic-frontend.md#cache_control_policy).
Incapable candidates are excluded before upstream work under `reject` and are
served with one content-free downgrade under `serve`. Operator enrollment never
adds a top-level slot when admitted block breakpoints are present, and the proxy
never synthesizes, reorders, truncates, or relocates a client marker. Anthropic
caps explicit markers at four, or three alongside a top-level directive, and
requires longer TTLs before shorter ones, including the top-level directive as
the last cacheable block; invalid client layouts are refused locally. Bedrock
Converse supports automatic caching only; ordered breakpoints
are a separate provider slice.

## Bedrock ConverseStream

Set `cache_system_prefix_ttl: 5m` (AWS default TTL) or `1h` in the
`bedrock` backend config to opt in. Omit it to leave requests unchanged.
This opt-in is deliberately limited to `us.anthropic.claude-sonnet-4-6`
in `us-east-1` on the ordinary Bedrock Runtime endpoint. Other regions,
models and custom endpoints are left unchanged. There is no cache checkpoint
without nonempty system text or when system messages occur after a conversation
message. No user, assistant or tool-result content is changed.

A single typed `cachePoint` follows the leading system content. In Bedrock's
prefix order, tools are before system content and are included if present.
Use the option only on a route with stable tools and system content and no
required client-owned cache directives; it is not a translation of those
directives. AWS requires a cumulative 1,024-token prefix for this model.
A smaller prefix doesn't cache; the proxy does not estimate tokens or call
a tokenizer to decide. Cross-region routing and account changes may prevent reuse.
See the [AWS model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-4-6.html)
and [Converse prompt caching guidance](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html#prompt-caching-converse).
A client automatic directive on the canonical route is also mapped for the
Claude families AWS documents for Converse automatic caching, using
`additionalModelRequestFields={"cache_control":{"type":"ephemeral"}}`. An
explicit `1h` is not mapped because AWS documents that top-level form with the
default lifetime; it stays an explicit reported degradation. This mapping is
separate from the operator checkpoint above: neither is derived from the other,
although both can appear in one request body when each is independently enabled.

## Reading the diagnostics

The existing collapse and write-churn diagnostics compute the cache share of
total input. They add cache reads or writes only when the provider reports them
outside its input count, and omit incomplete or non-authoritative evidence.
Missing cache-read usage is not evidence of a miss, and missing cache-write
usage is not evidence of zero writes. No provider prices or billing amounts
are inferred.

For additional advisory signals, set
`observability.metrics.prompt_cache_collapse.economics_enabled: true`
with metrics enabled. This is off by default and requires a process restart
to change. It uses existing usage and identity observations without enabling
request-body hashing or changing fast-path eligibility.

The `aip_prompt_cache_economics_total` counter reports bounded outcomes:
eligible samples, skipped evidence, known changes, suspected partial cache
regressions, and large cache-write events. Comparing requests requires launch
order, the same runtime generation and known matching principal,
backend/model and credential or account evidence. Only the first canonical
sequential attempt of each turn can participate; alternate attempts, raced
arms and wire-only requests are excluded. A smaller prompt, changed system
identity, known structural change or older completion cannot trip a comparison.

On Bedrock, the economics signals can compare requests signed with the same
explicitly configured static AWS access key on the ordinary Runtime endpoint.
The SDK default credential chain (including roles and environment credentials),
bearer authentication and custom Bedrock endpoints do not supply the required
identity.

Direct Anthropic Messages can also participate when the adapter verifies that
the successful stream was authenticated exclusively with one configured API
key on the official `https://api.anthropic.com/v1/messages` endpoint.
Verification uses the effective outbound authentication observed locally on
the completed request, not the selected pool slot: an SDK-managed bearer token,
federation authentication, an ambiguous combination of API-key and bearer
headers, a workspace selector (`anthropic-workspace-id`) or a custom
Anthropic-compatible endpoint leaves the credential unknown. A request in any
of those configurations still forwards normally; only its economics comparison
is skipped.

Routes without a verified credential skip economics comparisons with
`cache_domain_unknown` when usage is otherwise eligible. This does not disable
the existing collapse or write-churn diagnostics. Other backends qualify only
when the adapter reports a selected credential or the provider usage supplies
an account identity, and authoritative cache usage is present. The
first-sequential-attempt, runtime-generation, structural-identity and
cache-usage requirements above still apply.

A baseline requires at least 32,000 cache-read tokens and 90% cached input.
Within two minutes, a partial-loss candidate needs an absolute drop of both
4,096 tokens and 3%, not merely a lower read percentage. A large write needs
at least 8,192 explicitly reported write tokens and 25% of the prompt. Each
event is latched until recovery or the baseline expires. A first-turn write
does not qualify. These are observations and correlations, not proof that the
proxy caused a miss.

## Advisory long-context thresholds

With Prometheus metrics enabled, add a rule under
`observability.metrics.long_context.rules` to classify usage for one exact
backend instance and logical model pair. There are no built-in rules; omit
`long_context` to disable the observer. This example uses fictional IDs and
thresholds:

```yaml
observability:
  metrics:
    enabled: true
    long_context:
      rules:
        - id: example-api-context
          backend: example-api
          model: example-logical-model
          tokens: 100000
          boundary: above
          source:
            url: https://example.com/pricing
            retrieved_on: "2026-11-20"
            effective_model: example-native-model
```

The source records the vendor's effective model ID, the HTTPS documentation
URL and the date you checked it. The proxy validates the record's shape at
startup but does not fetch it or verify the tariff. Check that the documented
boundary and prompt-token definition apply to the configured endpoint and
contract. Review the rule if you repoint the backend or change its model
mapping. Subscription and compatible instances do not inherit public API
rules. Use unique rule IDs and backend/model pairs (at most 128 rules).
Changes to the rules require a restart.

`aip_long_context_samples_total{rule,outcome,reason}` counts usage samples,
not first crossings or charges. Rule IDs come from config; undeclared pairs
use an empty `rule` label. No endpoint, model, source URL or session ID is
exported by this metric.

- `above`: prompt tokens are strictly greater than `tokens` for `above`, or
  greater than or equal to `tokens` for `at_or_above`.
- `near`: at least 90% of `tokens`, rounded up to a whole token, but not above
  under the selected boundary.
- `skipped`: `no_rule` for an undeclared pair, `incomplete_usage` for usage
  that cannot establish a provider-reported, authoritative prompt total, or
  `below_window` for a prompt below the near window. If the source disagrees
  only on equality (`>` versus `>=`), use `boundary: ambiguous` to emit
  `ambiguous_boundary` at equality instead of classifying that sample.
  Leave the route undeclared if the threshold or token definition itself is
  unresolved.

Prompt normalization counts ordinary input and each cache component once,
without output tokens or estimates. No classification changes the request,
contacts the provider, or affects billing.
