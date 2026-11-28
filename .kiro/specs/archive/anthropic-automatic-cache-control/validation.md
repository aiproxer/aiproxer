# Completion evidence

[PR #2007](https://github.com/aiproxer/aiproxer-enterprise/pull/2007) closed [#1956](https://github.com/aiproxer/aiproxer-enterprise/issues/1956). The tested PR head was `08d26720c28495f23b8fe999fef1eace989652fe`; the verified implementation on main is `37447de71cf2320be80e95a5784770f8548d3444`.

| Scope | Verification on merged main |
|---|---|
| Typed carrier, projection, and candidate policy | Focused tests in `pkg/aipapi`, `internal/core/capabilities`, `internal/core/runtime`, and `internal/archtest` passed. |
| Canonical ingress, direct Anthropic dispatch, eligible renewal, and fallback | Focused tests in the Anthropic frontend and backend packages and `internal/standardplugins` passed. Mock wire assertions distinguish omission from explicit TTL, and verify client precedence, refusal before provider I/O, and foreground/renewal parity. |
| Runnable distribution | `make verify-product` passed in 31.9 seconds against a spawned stock binary and local mock providers. |
| Operator documentation | `make docs-check` passed. |

Private GitHub Actions was disabled. Exact-head local CI stand-in evidence, including the architecture and tagged suites, SQLite/PostgreSQL parity, OSS export, and OpenResponses checks, is recorded on the implementation PR. No live provider calls were made. Ordered breakpoint preservation and Bedrock Converse translation remain deferred.
