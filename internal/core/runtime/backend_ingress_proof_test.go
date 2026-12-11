package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type proofFailingSource struct{ size int64 }

func (s proofFailingSource) Len() int64       { return s.size }
func (s proofFailingSource) SHA256() [32]byte { return [32]byte{2} }
func (s proofFailingSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(proofFailingReader{}), nil
}

type proofFailingReader struct{}

func (proofFailingReader) Read([]byte) (int, error) { return 0, errors.New("synthetic read failure") }

type proofAttemptResult struct {
	holder *checkpoint.RequestHolder
	snap   *checkpoint.Snapshot
	err    error
}

// runProofAttempt drives the real attempt open path with a metering holder and
// returns the single stored backend-ingress snapshot.
func runProofAttempt(t *testing.T, call aipapi.Call, exposed bool) proofAttemptResult {
	t.Helper()
	ex, _, _, leg := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	be := ex.Backends["backend-1"]
	be.Caps = aipapi.NewBackendCaps(
		aipapi.CapabilityStreaming,
		aipapi.CapabilityTools,
		aipapi.CapabilityCustomTools,
		aipapi.CapabilityCustomToolProjection,
		aipapi.CapabilityOrderedItems,
	)
	ex.Backends["backend-1"] = be
	req := orderedAuthorityOpenRequest(t, leg, &attemptBudget{max: 1})
	holder := &checkpoint.RequestHolder{}
	req.reqFacts.metering = holder
	base := req.reqFacts.baseline
	base.Messages = call.Messages
	base.Instructions = call.Instructions
	base.Items = call.Items
	base.Tools = call.Tools
	base.Options = call.Options
	req.reqFacts.baseline = base
	if call.Items != nil {
		req.reqFacts.baseline.Messages = nil
	}
	if exposed {
		ex.Preflight = accountingpreflight.NewChecker(
			authorityAdmissionCountFunc(func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
				return accountingapp.CountResult{InputTokens: 10}, nil
			}),
			accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory},
		)
	}
	out, err := ex.evaluateAndOpenCandidate(context.Background(), req, candidatePlan{cand: authorityCandidate()})
	if err == nil && out.ready == nil {
		err = errors.New("attempt did not open")
	}
	if out.ready != nil {
		out.ready.Dispose(context.Background(), nil)
	}
	res := proofAttemptResult{holder: holder, err: err}
	for _, snap := range holder.BackendIngress {
		res.snap = snap
	}
	return res
}

func inlineAttemptCall(text string) aipapi.Call {
	max := 100
	return aipapi.Call{
		ID:      "req-attempt-inline",
		Options: aipapi.GenerationOptions{MaxOutputTokens: &max},
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}},
	}
}

// An owned, unexposed attempt has no consumer for the content fingerprint, so
// the final backend-ingress snapshot keeps only the public quantities.
func TestBackendIngressProof_UnexposedInlineSkipsFreeze(t *testing.T) {
	res := runProofAttempt(t, inlineAttemptCall("inline history"), false)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.snap == nil {
		t.Fatal("backend-ingress snapshot missing")
	}
	if res.snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed inline proof must not be computed: %+v", res.snap.Billable)
	}
	if _, ok := checkpoint.QuantityComponentValue(res.snap.Public.Quantities, "request"); !ok {
		t.Fatal("public quantities lost when the proof was skipped")
	}
}

// An exposure-capable attempt still freezes before any mutation-capable
// callback, and the post-callback check rejects a widened call.
func TestBackendIngressProof_ExposedInlineKeepsFreezeAndRejectsMutation(t *testing.T) {
	res := runProofAttempt(t, inlineAttemptCall("inline history"), true)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.snap == nil || res.snap.Billable.Version == 0 {
		t.Fatalf("exposed attempt lost its content proof: %+v", res.snap)
	}
	mutated := inlineAttemptCall("inline history")
	mutated.Items[0].Content[0].Text = "mutated after freeze"
	if err := res.snap.Billable.AssertNotWidened(mutated); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("exposed proof accepted a mutation: %v", err)
	}
}

// Skipping the comparison fingerprint must not remove content-read validation.
func TestBackendIngressProof_UnexposedBlobReadFailureStillRejected(t *testing.T) {
	blob, err := aipapi.NewContentBlob(proofFailingSource{size: 128})
	if err != nil {
		t.Fatal(err)
	}
	call := inlineAttemptCall("")
	call.Items[0].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}
	res := runProofAttempt(t, call, false)
	if res.err == nil {
		t.Fatal("unexposed unreadable blob was accepted")
	}
}

func orderedAttemptCall(raw []byte) aipapi.Call {
	return aipapi.Call{
		ID: "req-attempt-ordered",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "sample_tool"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
				CallID: "call_1", Name: "sample_tool", CustomOutput: raw,
			}},
		},
	}
}

// The backend boundary may receive ordered content changed by request hooks,
// so an unexposed ordered attempt still validates its shape. That validation
// keeps no comparison proof because no later phase can expose the call.
func TestBackendIngressProof_UnexposedOrderedValidatesWithoutFreeze(t *testing.T) {
	call := orderedAttemptCall([]byte(`["structured output"]`))
	res := runProofAttempt(t, call, false)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.snap == nil {
		t.Fatal("backend-ingress snapshot missing")
	}
	if res.snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed ordered attempt retained an unused proof: %+v", res.snap.Billable)
	}
	if _, ok := checkpoint.QuantityComponentValue(res.snap.Public.Quantities, "request"); !ok {
		t.Fatal("public quantities lost when the proof was skipped")
	}
}

// The skipped proof must not remove ordered shape validation at the backend
// boundary, where hooks can invalidate content after public Call.Validate.
func TestBackendIngressProof_UnexposedOrderedInvalidShapeStillRejected(t *testing.T) {
	res := runProofAttempt(t, orderedAttemptCall([]byte(`{"unterminated"`)), false)
	if res.err == nil {
		t.Fatal("unexposed invalid ordered content was accepted")
	}
}

func TestBackendIngressProof_UnexposedOrderedBlobValidatesWithoutFreeze(t *testing.T) {
	blob, err := aipapi.NewContentBlob(proofStaticSource{text: `["structured output"]`})
	if err != nil {
		t.Fatal(err)
	}
	call := orderedAttemptCall(nil)
	call.Items[1].ToolResult.CustomOutputBlob = blob
	res := runProofAttempt(t, call, false)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.snap == nil || res.snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed ordered spill retained an unused proof: %+v", res.snap)
	}
}

func TestBackendIngressProof_UnexposedOrderedBlobReadFailureStillRejected(t *testing.T) {
	blob, err := aipapi.NewContentBlob(proofFailingSource{size: 64})
	if err != nil {
		t.Fatal(err)
	}
	call := orderedAttemptCall(nil)
	call.Items[1].ToolResult.CustomOutputBlob = blob
	res := runProofAttempt(t, call, false)
	if res.err == nil {
		t.Fatal("unexposed unreadable ordered blob was accepted")
	}
}

func TestCaptureBackendIngress_InvalidOrderedRawRejected(t *testing.T) {
	call := orderedAttemptCall([]byte(`{"unterminated"`))
	_, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
		Call:             call,
		AttemptID:        "attempt-1",
		BLegID:           "bleg-1",
		CheckpointID:     "cp-be-ordered",
		StreamID:         "stream-be-ordered",
		SkipContentProof: true,
	})
	if err == nil {
		t.Fatal("invalid ordered raw content accepted at backend ingress")
	}
}

type proofStaticSource struct{ text string }

func (s proofStaticSource) Len() int64       { return int64(len(s.text)) }
func (s proofStaticSource) SHA256() [32]byte { return [32]byte{} }
func (s proofStaticSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.text)), nil
}

// An unexposed legacy attempt with inline history plus a valid spill keeps only
// its public snapshot; the blob's read validation is the remaining work.
func TestBackendIngressProof_UnexposedMixedBlobValidatesWithoutFreeze(t *testing.T) {
	blob, err := aipapi.NewContentBlob(proofStaticSource{text: "valid spill content"})
	if err != nil {
		t.Fatal(err)
	}
	call := inlineAttemptCall(strings.Repeat("inline history\n", 100<<10/len("inline history\n")+1))
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob})
	res := runProofAttempt(t, call, false)
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.snap == nil {
		t.Fatal("backend-ingress snapshot missing")
	}
	if res.snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed mixed proof must not be computed: %+v", res.snap.Billable)
	}
	if _, ok := checkpoint.QuantityComponentValue(res.snap.Public.Quantities, "request"); !ok {
		t.Fatal("public quantities lost when the proof was skipped")
	}
}
