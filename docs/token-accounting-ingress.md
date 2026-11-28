# Ingress token counting: unknown, not zero and not a refusal

Token accounting measures the client-visible request size at the frontend ingress
(`accounting.enabled: true`). The count is used by the usage-authority request
stage and by the attempt-stage quota rules. It is **not** used by money: retail
rating, quotes, holds and settlement read provider evidence or the conservative
held maximum instead.

Some requests cannot be counted locally:

- the prompt is large enough that the `accounting.count_timeout` wall-clock
  budget expires while the local tokenizer works;
- the request contains a part the local tokenizer cannot count (`file_ref`,
  `video_ref`, nested `tool_result` parts).

Neither is a client mistake and neither is a backend failure, so the default
posture **serves the request with an unknown input count**. The count stays
absent; it never becomes a measured zero.

## Postures

| `accounting.preflight.mode` | Ingress count unavailable |
| --- | --- |
| `advisory` (default) | Serve. `input_token` stays absent. One structured log and one accounting observation record the degradation. Every policy consumer decides for itself (see below). |
| `required` | Refuse before any backend open, with HTTP **503** and the client-safe message `token accounting unavailable`. This is the strict opt-in. |

`required` is the same switch the preflight limit checks use, so a deployment
that already enforces hard token limits needs no new setting to also refuse an
unmeasurable ingress count. Its refusal is a retryable unavailability, not the
generic `internal error`.

## What each consumer does with an unknown count

- **Usage-authority rules** receive "no amount". A rule whose evidence is
  unavailable resolves through its own configured `failure_behavior`:
  `fail_closed` denies with reason `unavailable`, `fail_open` admits as an
  advisory decision without a fabricated 0-token reservation. A measured count
  is reserved exactly as before.
- **Advisory windows** are not credited with a fabricated zero. When no final
  fact carries the reserved unit, settlement keeps the store's conservative
  estimated-usage fallback instead of recording 0 consumption.
- **Metering facts and reports** keep `input_token` absent. A usage row for that
  request reports the quantity as unknown rather than `0`.
- **Money** is unaffected: billing admission, quotes, holds and retail rating
  never read ingress quantities.

## What to watch

The degradation is explicit, not hidden:

- Log line `token_accounting_ingress_count_unavailable` at info level with
  `reason_class` (`deadline_exceeded`, `unsupported_model`, `provider_unavailable`,
  `canceled`), `preflight_mode`, and the request `call_id`. It carries a reason
  class only: no prompt content, part payload, or tokenizer text. The count
  error detail is emitted separately at debug level, truncated.
- The existing token-accounting observation series
  (`aip_token_accounting_observations_total` and
  `aip_token_accounting_observation_seconds`) with `status=unavailable` and the
  `unavailable` reason label, plane `client_visible`, source `local_tokenizer`.
  The `aip_token_accounting_observation_seconds` histogram shows how close the
  counts run to the budget.
- Request-level outcome: with `required`, HTTP 503 `token accounting unavailable`;
  with `advisory`, a normal response whose ingress fact has no input token.

To raise the budget instead of degrading, set `accounting.count_timeout` above
the default `750ms`. Do not rely on the count for exact metering when parts are
unrepresentable: those counts stay unknown by design.

## Configuration

```yaml
accounting:
  enabled: true
  count_timeout: 750ms        # bounds provider/local CountCall and stream reconstruction counts
  preflight:
    mode: advisory            # advisory (degrade) | required (refuse with 503)
```

See [`config/config.yaml`](../config/config.yaml) for the surrounding token
accounting block, and
[`docs/execerr-classification.md`](execerr-classification.md) for how the strict
refusal reaches each frontend's wire shape.
