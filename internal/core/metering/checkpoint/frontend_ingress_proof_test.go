package checkpoint_test

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// failingBlobSource has truthful-looking metadata but always fails on read.
type failingBlobSource struct{ size int64 }

func (s failingBlobSource) Len() int64       { return s.size }
func (s failingBlobSource) SHA256() [32]byte { return [32]byte{1} }
func (s failingBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(failingReader{}), nil
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("synthetic read failure") }

func frontendInput(call aipapi.Call) checkpoint.FrontendIngressInput {
	return checkpoint.FrontendIngressInput{
		Call:         call,
		CheckpointID: "cp-fe-proof",
		StreamID:     "stream-fe-proof",
		Now:          time.Unix(10, 0).UTC(),
	}
}

func inlineCall(text string) aipapi.Call {
	return aipapi.Call{
		ID: "req-inline",
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}},
	}
}

// The frontend snapshot has no content-comparison consumer. Its public
// identity and quantities are the contract; a pure inline call has no
// content-read failure path, so the private proof is dead work.
func TestCaptureFrontendIngress_InlineSkipsUnconsumedProof(t *testing.T) {
	t.Parallel()
	max := 120
	call := inlineCall("distributed inline history")
	call.Options.MaxOutputTokens = &max
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(call))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("inline frontend proof must not be computed: %+v", snap.Billable)
	}
	if snap.Public.Boundary != metering.BoundaryFrontendIngress {
		t.Fatalf("boundary=%q", snap.Public.Boundary)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("request quantity=%d present=%t", got, ok)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentOutputToken); !ok || got != int64(max) {
		t.Fatalf("output quantity=%d present=%t", got, ok)
	}
}

// A zero frontend proof stays fail-closed: comparing it against any current
// call reports widening rather than silently accepting a mutation.
func TestCaptureFrontendIngress_ZeroProofCannotPassMutation(t *testing.T) {
	t.Parallel()
	call := inlineCall("original")
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(call))
	if err != nil {
		t.Fatal(err)
	}
	call.Items[0].Content[0].Text = "mutated"
	if err := snap.Billable.AssertNotWidened(call); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("zero proof accepted a mutation: %v", err)
	}
}

// Read failure detection is preserved: a content blob has no upstream read
// proof, so the frontend capture still validates it.
func TestCaptureFrontendIngress_BlobReadFailureStillRejected(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(failingBlobSource{size: 64})
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{ID: "req-bad-blob", Items: []aipapi.Item{{
		Kind:    aipapi.ItemKindMessage,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
	}}}
	if _, err := checkpoint.CaptureFrontendIngress(frontendInput(call)); err == nil {
		t.Fatal("unreadable frontend blob accepted")
	}
}

func TestCaptureFrontendIngress_VerifiedBlobValidatesWithoutProof(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(staticBlobSource{text: strings.Repeat("spill\n", 1000)})
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{ID: "req-blob", Items: []aipapi.Item{{
		Kind:    aipapi.ItemKindMessage,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
	}}}
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(call))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("frontend proof must not be computed: %+v", snap.Billable)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("request quantity=%d present=%t", got, ok)
	}
}

type staticBlobSource struct{ text string }

func (s staticBlobSource) Len() int64       { return int64(len(s.text)) }
func (s staticBlobSource) SHA256() [32]byte { return [32]byte{} }
func (s staticBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.text)), nil
}

// A mixed request keeps its 100 KiB inline history and adds a valid
// spill blob. Only the blob's read validation remains: the snapshot has no
// comparison proof, and the same unreadable blob still fails closed.
func TestCaptureFrontendIngress_MixedInlineAndSpillValidatesOnlyBlob(t *testing.T) {
	t.Parallel()
	valid, err := aipapi.NewContentBlob(staticBlobSource{text: strings.Repeat("valid spill\n", 93)})
	if err != nil {
		t.Fatal(err)
	}
	mixed := inlineCall(strings.Repeat("inline history\n", 100<<10/len("inline history\n")+1))
	mixed.Items[0].Content = append(mixed.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: valid})
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(mixed))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("mixed snapshot retained an unused comparator: %+v", snap.Billable)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("request quantity=%d present=%t", got, ok)
	}

	bad, err := aipapi.NewContentBlob(failingBlobSource{size: 64})
	if err != nil {
		t.Fatal(err)
	}
	broken := inlineCall(strings.Repeat("inline history\n", 100<<10/len("inline history\n")+1))
	broken.Items[0].Content = append(broken.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: bad})
	if _, err := checkpoint.CaptureFrontendIngress(frontendInput(broken)); err == nil {
		t.Fatal("mixed unreadable spill was accepted")
	}
}

// Ordered inline content passed public Call.Validate before capture, so the
// frontend snapshot does not need to re-validate it with a second hash pass.
func TestCaptureFrontendIngress_OrderedInlineSkipsUnconsumedProof(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "req-ordered",
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered history"}},
		}},
	}
	snap, err := checkpoint.CaptureFrontendIngress(frontendInput(call))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("validated ordered inline frontend proof must not be computed: %+v", snap.Billable)
	}
}
