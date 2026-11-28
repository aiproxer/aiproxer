# OpenAI Responses reasoning-removal diagnostics

For the built-in Responses backend at the official OpenAI API endpoint,
`openai_responses_input_transformations` is an advisory log about an upstream
completed or incomplete response. It is not a client event or a billing
observation.

A reported removal produces one record with counts by reason:
`prefix_mismatch`, `end_user_mismatch`, `model_mismatch`,
`organization_mismatch`, `turn_boundary`, and `other` for future reasons.
Records do not include upstream IDs, model or user identifiers, or content.
At debug level, `absent` means the provider omitted the field, `unavailable`
means the SDK could not decode a present value as an array, and `empty` means
the provider sent an empty array. A nonempty array can have no reported reasoning
removals. An absent or unavailable field is not evidence that reasoning survived.

Prompt-cache usage is not a reasoning signal. Likewise, a stable canonical
instruction digest does not show whether the rendered provider prefix was
cache eligible. GPT-6.2 bills top-level Responses instructions as uncached.

This observation does not advertise reasoning replay on GPT-6.2 or Sign in with
ChatGPT. OpenAI's [reasoning guide](https://developers.openai.com/api/docs/guides/reasoning)
documents encrypted envelopes by default with `store: false` or ZDR. The built-in
backend does not force either mode, and the guide is not evidence that the proxy
can replay the full trajectory exactly. No live acceptance was performed.
