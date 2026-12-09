// Package anthropic implements the Anthropic Messages–compatible HTTP frontend.
//
// # v1 subset vs vendor spec (cross-check)
//
// Legacy sampling controls follow the 2023-06-01 Messages contract. The
// 2026-10-21 vendor API removed top_k, top_p, and temperature.
// https://platform.claude.com/docs/en/api/migration-2026-10-21#sampling-parameters-are-removed
//
// | Area              | v1 status   | Tests |
// |-------------------|------------|-------|
// | POST …/messages   | Supported  | integration_test.go, decode_test.go, encode_test.go |
// | system string/blocks (text) | Supported | decode_test.go |
// | messages user/assistant | Supported | decode_test.go |
// | tools, tool_choice | Supported (decode) | decode_test.go |
// | max_tokens, sampling | Supported | decode_test.go |
// | metadata          | Application metadata reaches Anthropic Messages backends | decode_test.go |
// | top_k, stop_sequences, thinking | Preserved when the target supports them. Under the default policy, an incompatible attempt reports field loss. | internal/stdhttp/anthropic_generation_controls_test.go |
// | empty inline system message | Reduced under `empty_system_messages` (`serve` reports each unforwarded class, `reject` refuses); see anthropic-frontend.md | empty_system_message_test.go |
// | anthropic-version header | 2026-10-21 rejects top_k, including explicit zero. | internal/stdhttp/protocol_degradation_test.go |
// | tool_use on response (stream + JSON) | Supported (encode) | encode_test.go, integration_test.go |
// | thinking / extended blocks | Supported (encode, thinking + signature) | encode_test.go |
package anthropic

// ID is the reserved plugin identifier for the Anthropic frontend.
const ID = "anthropic"
