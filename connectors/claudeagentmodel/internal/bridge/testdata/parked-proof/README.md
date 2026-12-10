# Parked-proof producer fixture

Generated at 1607d3c55d27d93cd166123e1ba0f58fee3d1d3b by the real
Anthropic legacy decoder and OpenAI Responses ordered decoder. JSON includes
the exact source wire, canonical output and Invocation (which Call deliberately
does not serialize). Nil canonical fields are omitted on encoding so reloading
preserves nil RawMessage rather than introducing the bytes `null`. The synthetic
fixture carries no explicit null argument/result fields; source wire is retained
unchanged. Test data is synthetic.

To regenerate, from that root revision map a new test filename under
internal/plugins/frontends/anthropic/ to this directory's generate_test.go
with a Go -overlay JSON Replace entry, then run:

```sh
PARKED_FIXTURE_OUT=/absolute/scratch/producer-calls.json go test \
  -overlay=/absolute/scratch/overlay.json ./internal/plugins/frontends/anthropic \
  -run '^TestGenerateParkedProofProducers$' -count=1
```

This root-only generation keeps root internal frontend dependencies out of the
connector module. Lifecycle tests consume these actual producer bytes through
the real engine/Manager and the existing synthetic SDK sidecar, not manually
constructed pending proofs.

The legacy base/inline/separate-text digests pinned in tests were independently
observed at that revision by starting Manager from legacy_fresh and parking the
sidecar's emitted call. They are not generated from the ordered proof under test.
