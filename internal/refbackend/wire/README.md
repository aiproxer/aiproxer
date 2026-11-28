# Reference backend request schemas

The emulators compile the bundled JSON Schema documents locally. Each snapshot contains the request schema and the definitions reachable from it. Vendor documentation text, examples, and SDK generation metadata are omitted. Local references point into `$defs`. The original sources are pinned below.

| Snapshot | Vendor source | Request root |
| --- | --- | --- |
| `openai.json` | [OpenAI OpenAPI commit `4f17927eb7dc9208b17cfeacf0a125a649850ebc`](https://github.com/openai/openai-openapi/blob/4f17927eb7dc9208b17cfeacf0a125a649850ebc/openapi.json) | `CreateChatCompletionRequest` and `CreateResponse` |
| `anthropic.json` | [Anthropic's SDK OpenAPI snapshot at `v1.84.0`, commit `1e8e13c0083486d9647da54e37bc50b4286195a2`](https://github.com/anthropics/anthropic-sdk-go/blob/1e8e13c0083486d9647da54e37bc50b4286195a2/scripts/mock-spec.json.gz) | `CreateMessageParams` |
| `gemini.json` | [Google Generative Language API Discovery v1beta](https://generativelanguage.googleapis.com/$discovery/rest?version=v1beta), revision `20261126`, source SHA-256 `466b1dad5b8e0a6e0efd78a2966acb247b4f2d53273ef1798bbad88909c6476a` | `GenerateContentRequest` |

The OpenAI input item schema lists overlapping representations of valid input messages. Use `anyOf` for that union so stock SDK messages conform even when they satisfy more than one branch. Chat assistant messages require content or a call field. Responses requests may supply a conversation or a previous response ID. [Chat API reference](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) · [Responses API reference](https://developers.openai.com/api/reference/resources/responses/methods/create)

Claude Messages applies the published rules for the placement of system messages, including the top-level field for initial instructions. The emulator treats fixture model IDs as opaque. The Alibaba compatibility fixture explicitly makes the budget optional for enabled thinking. [Claude system message placement](https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages#limitations) · [Alibaba Cloud Messages compatibility](https://www.alibabacloud.com/help/en/model-studio/anthropic-api-messages)

Gemini Discovery references are converted into JSON Schema references. Discovery's `any` type becomes an unconstrained schema. The generate-content contract requires the model path, conversation contents, and parts. Content roles are `user` or `model`, with omission or a blank role allowed. The snapshot checks the part data union and text-only system instructions. [Gemini GenerateContent REST reference](https://aistudio.google.com/api-reference/generate-content/generate-content)

Some regular expressions use equivalent Go-compatible syntax. Validation covers structural wire rules. Model-specific feature availability, remote resource existence, signed content, and vendor runtime behavior are outside these snapshots.
