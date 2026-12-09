// Package editprecision owns the opt-in edit-precision feature: when the
// latest feedback in an incoming request shows that a file-edit tool call
// failed, the immediately following upstream request carries a lower sampling
// temperature so the agent's retry is more precise.
//
// The feature is one-request scoped and stateless. It reads only the incoming
// canonical call, never persists a reduced temperature, never retries, never
// replays an HTTP request, and never runs a file-edit tool. A feature bundle
// contributes it as a single fail-open attempt transform that always continues
// the candidate.
//
// Lower temperature is a recovery heuristic, not a measured improvement in edit
// success. The feature is disabled unless an operator enables it and declares
// which backend/model pairs accept a temperature.
//
// "Applied" means the feature wrote a temperature into the candidate's canonical
// call. It does not confirm that the backend forwarded or honoured the value:
// whether a backend accepts a temperature is the operator's assertion, and a
// supported rule is safe only when the logical model's native binding on that
// backend accepts it.
//
// Two route namespaces are blocked in code because their connectors do not
// forward a temperature. `openai-codex` is the legacy Codex connector, whose
// payload builder rejects a temperature and whose app-server route never reads
// one. `openai-chatgpt-plan` is the Sign in with ChatGPT (SIWC) connector, whose
// preview policy omits temperature under its default interoperable posture and
// refuses the request under strict. An omission is not evidence that the value
// was used, and a write on that route would be recorded as applied while the
// connector discarded it. A supported rule naming either namespace is a
// configuration error.
//
// Known limits:
//
//   - Tool output that quotes a signature triggers. Reading a file that contains
//     one of the signature strings, for example, lowers the temperature of one
//     request. The effect is bounded and the feature is opt-in.
//   - An unfenced quote of a signature in a terminal user message triggers.
//   - Only fenced code blocks in user-authored text are ignored. When user prose
//     exceeds the scan budget, only a bounded trailing portion is inspected, so
//     a fence that opens before that trimmed tail is not seen and a signature
//     inside it can still trigger.
package editprecision

// ID is the canonical feature identifier in plugins.features.
const ID = "edit-precision"
