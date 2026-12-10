# Explicitly unsupported pre-2a document arguments

The actual FileStore writer at
`439aeca0f1dea70572a8c763c17acd939b36f9c1` wrote document_record.json
with object-valued arguments. The current exact-text string contract deliberately
does not read that shape (owner-approved argument clean break).

Reproduce by archiving that revision into external scratch, copying
document_record_writer.go.txt to
internal/infra/continuation/document_pin_test.go in the archive and running:

```sh
DOCUMENT_PIN="$scratch/document_record.json" go test ./internal/infra/continuation -run '^TestPinDocumentRecord$' -count=1
```

SHA-256 of the committed fixture:
0d6462fda9ae203d9ed112fd5967d1f399875f637b390b3f6cc195584ced9df3.
The compatibility test requires explicit ErrStorageFailure and unchanged file
bytes on both initial open and reload. No string/document guessing is added.
