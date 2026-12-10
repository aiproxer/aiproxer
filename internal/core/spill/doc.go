// Package spill provides request-scoped temporary storage for canonical content.
// A process ledger bounds total resident spill bytes; a request session owns its
// slab arena until the owner and all active readers have closed it. Slabs are
// pointer-free and reused across requests after being cleared, while content
// digests stay over the published plaintext.
package spill
