package contract

import "github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"

// frontendEgressInput is the compile-only mounted-egress collector contract.
// It stays separate from the request-plane inputs so the admin-seam growth
// budget remains bounded.
type frontendEgressInput struct {
	// ReportEgress collects mounted instance facts only while composing an
	// unpublished generation. Nil means no validator requested this work.
	ReportEgress func(instanceID string, egress toolcall.OutputPreserver)
}
