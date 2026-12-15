# CodeBuddy CLI ACP backend

`codebuddycliacp` is an optional executable backend in the full AIProxer
distribution. It starts Tencent CodeBuddy Code over ACP stdio. It is a
local-only, single-user agent runtime, not a pure inference backend.
Installing the plugin does not enable an instance.

## Setup

1. Install CodeBuddy Code (`npm install -g @tencent-ai/codebuddy-code@2.186.0`)
   with a supported Node.js runtime. Sign in interactively as the OS user that
   will run AIProxer. The connector does not receive, store, or provision
   credentials. Do not put login tokens or API keys in YAML or command arguments.
2. Install the verified connector bundle and adapt the
   [disabled example](../config/examples/codebuddy-cli-acp.yaml). Point discovery
   at the installed manifest directory. Install the executable on the proxy's
   PATH or configure its location. On Windows, the standard global npm shim is resolved to
   the adjacent package's JavaScript entry point and invoked through `node.exe`;
   no batch shell is used. Adapt the environment allowlist to the host OS.
3. Enable the instance. Run `aipstd routes` to see the account's models. A route
   has the form `codebuddy-local:codebuddy/<native-id>`. Native IDs may contain
   slashes. Set `model` in the connector config to pin an instance default;
   otherwise the default comes from the inventory's ACP session.

Discovery opens an ACP session without sending a prompt. A configured model
must be confirmed by session configuration before execution. The connector
supports text streaming and reports model-specific reasoning support in
inventory. Image input is unsupported and rejected rather than flattened into
text. The connector does not expose CodeBuddy's tools as client-callable functions.
Usage is unknown: context-window occupancy is not request token consumption.

When CodeBuddy reports a structured usage or rate limit, a collected OpenAI
or Anthropic request returns HTTP 429. If an SSE stream has already started,
the connector terminates it with a rate-limit error in the stream. An
unclassified model failure is not assumed to be quota exhaustion. The proxy
does not retry the same turn or expose raw provider diagnostics. A missing
CodeBuddy login is a backend authentication failure (HTTP 502), not a request
to reauthenticate the AIProxer client.

## Use from a coding harness

No extra harness flags, headers, or workspace settings are required. The proxy
reads the client workspace from the harness context before omitting the system
prompt. If it cannot resolve a local directory, CodeBuddy uses a private
per-instance workspace. It never falls back to the proxy's working directory.
An optional `default_workspace` overrides the private fallback.

The proxy ignores optional client tool declarations and omits unchanged
incoming system instructions by default. It logs both decisions. Required,
named, or restricted client tool choices and client tool history still reject.
User and assistant history and proxy-added instructions are preserved. To turn
off either omission, set `ignore_optional_client_tools: false` or
`omit_client_system_prompt: false` on the backend entry, not inside `config`.

CodeBuddy uses its **own tools in the configured workspace**. The harness
receives text summaries; its tools and approval UI do not execute or authorize
CodeBuddy actions. No harness-specific setup or tool bridge is required.

## Permissions and lifecycle

By default the connector selects an unambiguous, offered one-time ACP
approval, never a persistent grant. Set `auto_accept: false` to decline
permission requests instead. The ACP permission policy is **not a sandbox**. The CLI can
still load its own user and project settings, tools, hooks and MCP servers with
the OS account's permissions. Enable it only for a trusted local workspace and
account. Do not use it in a multi-user deployment.

The connector disables background tasks in the subprocess environment and
does not enable ACP filesystem or terminal delegation, multitasking, or Agent
Teams. It can reuse a live conversation only when AIProxer supplies an
authoritative session identity. Cancellation and incomplete turns retire the
affected runtime. Each instance keeps at most four conversation runtimes
by default (`max_runtimes` raises or lowers the bound; zero selects the
default bound and a negative value is rejected). A new conversation can
evict the oldest idle runtime; if no slot frees within the claim wait
(five seconds by default, `claim_wait_seconds`), the request fails rather
than starting another process.
Idle runtimes are retired automatically after `stale_kill_delay_seconds`, or
`idle_timeout_seconds` if only that timer is set. By default, retirement occurs
after five minutes of inactivity. Set `stale_kill_delay_seconds: 0` to
disable stale retirement. Resuming CodeBuddy sessions after a proxy
restart is not supported.

## Verification scope

Local Linux CLI probes with CodeBuddy 2.186.0 exercised ACP v1 initialization
and model inventory, exact model configuration, streamed output, multiple
prompts in one session, a permission denial, and a correlated cancellation.
With `CODEBUDDY_CODE_DISABLE_BACKGROUND_TASKS=1`, initialization reported
`multitaskSupport: false`. These are CLI protocol observations, not
certification of an installed AIProxer distribution on every platform.
