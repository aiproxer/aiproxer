// Package policydecision defines the protocol-neutral policy decision vocabulary,
// record model, observer contracts, and bounded evidence normalization shared by
// core extension runners, diagnostics, and tests.
//
// # Safety rules
//
// Records and contexts carry only safe scope values and bounded strings. Raw prompts,
// raw backend payloads, transport headers, credentials, resume tokens, and unvetted
// claims must never be placed in a Record or Context. ClientMessage and ClientCategory
// are the only fields intended for frontend use.
//
// Directive ownership and source coverage are detached, turn-bound facts, not
// client metadata. Trusted ingress borrows the exact Execute call until single-use
// consumption; only role/placement structure is captured, never payload text.
// Scoped mutation receipts are accepted by the owning runner at commit, not by
// recognition of content, item IDs, or producer markers.
//
// # Dependency boundaries
//
// This package may depend only on the canonical model under pkg/aipapi, other
// public SDK packages under pkg/aipsdk, and the standard library. It must not import internal packages, frontend or backend plugin
// packages, provider SDKs, or transport wire/server packages.
package policydecision
