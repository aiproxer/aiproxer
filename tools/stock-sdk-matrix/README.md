# Stock SDK matrix

The matrix builds `aipstd` and sends real OpenAI and Anthropic SDK requests
to its HTTP frontends. It runs Chat Completions, Responses, and Messages
against Chat Completions, Responses, Messages, and Gemini backends, in
Python and TypeScript. Each of the 24 paths checks:

- Streaming text, including exact decoded text and the terminal event.
- Leading instructions in the backend's instruction or message field.
- Two turns with the first SDK reply replayed in the second request's history.
- A function tool round trip, replaying the call ID and arguments decoded by the SDK and checking the upstream result.
- Invalid input that produces a typed SDK HTTP 400 with the protocol error envelope and zero upstream requests.

Every valid turn requires one request on the expected upstream and none on
the separately configured fallback. The bare-model cases omit the route
prefix and assert the selected path and native model against the provider
that advertises that ID. The fallback advertises a different model.

Additional focused cases run in both SDKs:

- Responses custom tool streams and replay, with exact input, result and
  item/call IDs. Native Responses carries explicit `store:false`. Chat
  receives the approved function projection while the proxy uses authenticated
  response storage for the client request.
- Anthropic Messages thinking, stop sequences and metadata, plus Anthropic
  stop sequences mapped to Gemini. The native top-k request uses the SDK's
  request header options to select API version `2023-06-01` and checks that
  version `2026-10-21` returns a typed HTTP 400 before upstream dispatch.
- Native Chat stop, seed, penalties, logit bias and message name, including
  explicit zeros, plus the typed HTTP 400 for multiple choices.

Use Go from `go.mod`, Python 3.13, and Node.js 22.18 or later. Install the
Python SDKs in a virtual environment outside the repository, then run the
same target as public CI.

```sh
python3 -m venv /tmp/aip-sdk-matrix-venv
/tmp/aip-sdk-matrix-venv/bin/python -m pip install -r tools/stock-sdk-matrix/requirements.txt
make test-stock-sdk-matrix SDK_MATRIX_PYTHON=/tmp/aip-sdk-matrix-venv/bin/python
```

The target installs the lockfile's Node.js dependencies and builds the proxy
in a temporary directory. SDK and proxy requests use loopback and dummy keys.

The target executes 156 cases. The invalid-input checks cover errors produced
at the public endpoint. Upstream status translation still needs coverage.
