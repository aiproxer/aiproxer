# GPT-6.2 Astra and Sol on the official OpenAI API

For the built-in OpenAI backends at `https://api.openai.com/v1`, the
restrictions below apply to the resolved native model IDs `gpt-6.2-astra`
and `gpt-6.2-sol`. They do not apply to similarly named deployments,
custom base URLs, or OpenAI-compatible provider profiles.

- Use Responses for tools. Chat Completions supports plain chat; the Chat
  candidate is not eligible for a request that needs tools. To serve such a
  call, configure a Responses candidate on the route. The proxy does not
  switch endpoints on its own or drop tool definitions.
- Chat accepts either `max_completion_tokens` or legacy `max_tokens`, but rejects
  requests that set both to non-null values. Both spellings set the same
  canonical output limit; official GPT-6.2 Chat sends `max_completion_tokens`.
- Omit sampling controls (`temperature` and `top_p`) and log probabilities
  (`logprobs`, `top_logprobs`, and the Responses
  `message.output_text.logprobs` include). Incompatible candidates are
  rejected before sending an inference request.
- Omit reasoning effort or use a supported value. The proxy does not turn
  `none` or `minimal` into `low`. Route overrides retain precedence.
- Flex processing is unsupported; another explicitly requested service tier
  remains subject to upstream endpoint and account support.

See OpenAI's [migration guide](https://developers.openai.com/api/docs/guides/latest-model).
This does not change the Sign in with ChatGPT preview contract, advertise new
reasoning replay support, or change where instructions are placed.
