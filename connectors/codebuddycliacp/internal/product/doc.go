// Package product implements the CodeBuddy CLI ACP backend: command
// construction, the ACP handshake, permission policy, live model inventory and
// the shared subprocess runtime wiring.
//
// CodeBuddy runs as a complete local agent. AIProxer keeps it local-only and
// does not advertise client-side filesystem, terminal or function-calling
// delegation: the CLI's own tool execution is agent-side activity, not a
// request for the downstream client to execute a tool.
package product
