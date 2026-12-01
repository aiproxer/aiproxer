// Package spill provides request-scoped temporary storage for canonical content.
// A process ledger bounds total spill bytes; a request session owns its file
// until the owner and all active readers have closed it.
package spill
