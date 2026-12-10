# Pre-envelope record fixtures

Writer `9edd064d304de711c3f159632a584253c446b0f9` is the archived
grouped-history predecessor, before MessageEnvelope and RawOutput. It already
uses exact string arguments. The old request instruction is excluded by the
actual record writer, as it is in Responses continuation records.

Generate in external scratch (from a checkout containing the writer object):

```sh
git archive 9edd064d304de711c3f159632a584253c446b0f9 | tar -x -C "$scratch/predecessor"
cp testdata/preenvelope_record_writer.go.txt "$scratch/predecessor/internal/plugins/frontends/openairesponses/preenvelope_pin_test.go"
cp testdata/missing_carriers_writer.go.txt "$scratch/predecessor/internal/plugins/frontends/openairesponses/loss_pin_test.go"
cd "$scratch/predecessor"
RECORD_PIN="$scratch/preenvelope_record.json" LOSS_PIN="$scratch/missing_carriers.json" \
  go test ./internal/plugins/frontends/openairesponses -run '^TestPin(PreenvelopeRecord|MissingCarriers)$' -count=1
```

Run the copy commands from this package directory. The store fixture is the
actual FileStore output, not JSON assembled by a current test. IDs are random;
the matching .meta.json identifies the ID/writer. The pinned initial file SHA-256
is 2470f09f55a8c63684e53cfd80e9814cedbace59926e539342b29e8f53bb07cf.
The missing-carriers file SHA-256 is
80328d89cc9e3d568456f979072bf8f81785b981ca1fd1e6226d7875b60f7f35.

The missing-carriers writer asserts that two different original calls produce
identical ID-cleared ordered items for grouping, raw string versus explicit text,
and escaped versus literal custom input. It also writes each common trajectory
through the real FileStore and embeds those bytes and their ID in the witness.
Those are information-loss witnesses, not authorization to synthesize carriers
on reopening.

`current_grouped_record.json` instead names writer 48f20f73 and contains message
envelopes. It is intentionally retained as a distinct current-carrier fixture.
Neither fixture is a live-vendor conformance claim.
