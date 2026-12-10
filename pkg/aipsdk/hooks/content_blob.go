package hooks

// ContentBlobConsumer is an optional capability for extension stages that can
// read a canonical call while large payload fields remain spill-backed.
//
// The safe default is inline content: a stage that does not implement this
// interface, or returns false, receives an owned materialized copy of every
// spilled fragment. Implementing it is a contract, not an optimization hint:
// return true only when every call path
//
//   - reads content through ContentBlob accessors (Len, Open, OpenText,
//     OpenOutput, OpenRefusal, OpenFileData) or uses helpers that do so,
//   - never reads or mutates the inline fields of a spill-backed fragment as if
//     they held its bytes,
//   - does not retain the call, its parts, or their pointers after the handler
//     returns (including background goroutines, caches, or observers), and
//   - does not forward the call to another consumer that lacks this capability.
//
// Runners still materialize when the consumer may outlive the request, so a
// marker cannot extend a spill source lifetime. Keeping the default false is
// the fail-safe choice for any uncertain consumer.
type ContentBlobConsumer interface {
	AcceptsContentBlobs() bool
}

// AcceptsContentBlobs reports whether stage opts into receiving a spill-backed
// call. An unmarked or nil stage returns false, preserving the safe inline
// default.
func AcceptsContentBlobs(stage any) bool {
	consumer, ok := stage.(ContentBlobConsumer)
	return ok && consumer != nil && consumer.AcceptsContentBlobs()
}
