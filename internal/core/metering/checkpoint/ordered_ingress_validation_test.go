package checkpoint_test

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func orderedSpillCall(blob *aipapi.ContentBlob) aipapi.Call {
	return aipapi.Call{
		ID: "req-ordered-spill",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "sample_tool"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
				CallID: "call_1", Name: "sample_tool", CustomOutputBlob: blob,
			}},
		},
	}
}

// Ordered blob validation has no frontend comparison consumer. The snapshot
// keeps public quantities, validates shape/read, and retains no private proof.
func TestCaptureFrontendIngress_OrderedBlobValidatesWithoutProof(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(staticBlobSource{text: `["structured output"]`})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(orderedSpillCall(blob)))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("ordered frontend proof must not be computed: %+v", snap.Billable)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, "request"); !ok || got != 1 {
		t.Fatalf("request quantity=%d present=%t", got, ok)
	}
}

func TestCaptureFrontendIngress_OrderedMalformedBlobStillRejected(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(staticBlobSource{text: `"unterminated`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoint.CaptureFrontendIngress(frontendInput(orderedSpillCall(blob))); err == nil {
		t.Fatal("malformed ordered blob accepted at frontend capture")
	}
}

func TestCaptureFrontendIngress_OrderedBlobReadFailureStillRejected(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(failingBlobSource{size: 64})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoint.CaptureFrontendIngress(frontendInput(orderedSpillCall(blob))); err == nil {
		t.Fatal("unreadable ordered blob accepted at frontend capture")
	}
}

// The backend boundary may receive ordered content changed by request hooks,
// so an unexposed attempt still validates shape and reads. It keeps no proof.
func TestCaptureBackendIngress_UnexposedOrderedValidatesWithoutProof(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(staticBlobSource{text: `["structured output"]`})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
		Call:             orderedSpillCall(blob),
		AttemptID:        "attempt-1",
		BLegID:           "bleg-1",
		CheckpointID:     "cp-be-ordered",
		StreamID:         "stream-be-ordered",
		SkipContentProof: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed ordered proof must not be computed: %+v", snap.Billable)
	}
}

func TestCaptureBackendIngress_UnexposedOrderedShapeAndReadStillRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		blob *aipapi.ContentBlob
		raw  json.RawMessage
	}{
		{name: "malformed inline", raw: json.RawMessage(`{"unterminated"`)},
		{name: "unreadable blob", blob: mustBlob(t, failingBlobSource{size: 64})},
		{name: "malformed blob", blob: mustBlob(t, staticBlobSource{text: `"unterminated`})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := orderedSpillCall(tc.blob)
			if tc.raw != nil {
				call.Items[1].ToolResult.CustomOutputBlob = nil
				call.Items[1].ToolResult.CustomOutput = tc.raw
			}
			_, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
				Call:             call,
				AttemptID:        "attempt-invalid",
				BLegID:           "bleg-invalid",
				CheckpointID:     "cp-be-invalid",
				StreamID:         "stream-be-invalid",
				SkipContentProof: true,
			})
			if err == nil {
				t.Fatal("invalid ordered content accepted at backend ingress")
			}
		})
	}
}

func mustBlob(t *testing.T, source aipapi.BlobSource) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

// A verified spill source proves its digest without a second read; the ordered
// validation path must still accept it while computing no private proof.
func TestCaptureFrontendIngress_VerifiedOrderedSpillValidatesWithoutProof(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("ordered history ", 1000)
	blob, err := aipapi.NewContentBlob(verifiedBlobSource{text: text})
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{ID: "req-verified-ordered-spill", Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
	}}}
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(call))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("verified ordered spill retained a proof: %+v", snap.Billable)
	}
}

type verifiedBlobSource struct{ text string }

func (s verifiedBlobSource) Len() int64                   { return int64(len(s.text)) }
func (s verifiedBlobSource) SHA256() [32]byte             { return sha256.Sum256([]byte(s.text)) }
func (s verifiedBlobSource) Open() (io.ReadCloser, error) { return s, nil }
func (s verifiedBlobSource) Read(p []byte) (int, error)   { return 0, io.EOF }
func (s verifiedBlobSource) Close() error                 { return nil }
func (s verifiedBlobSource) VerifiedDigestProof() (any, error) {
	return blobread.VerifiedDigestProof(s, s.Len(), s.SHA256()), nil
}
func (s verifiedBlobSource) IsBackingReader(reader io.ReadCloser) bool { return reader == s }
