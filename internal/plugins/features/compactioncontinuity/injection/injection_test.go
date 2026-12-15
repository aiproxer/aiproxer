package injection

import (
	"bytes"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/capsule"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestInjectSameRevisionDifferentBoundariesAreIndependent(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	base := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}}}
	first, err := Inject(Input{Call: base, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn-1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Inject(Input{Call: base, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn-2", Marker: first.Marker})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Applied || second.Marker.BoundaryKey != "txn-2" || len(second.Call.Items) != 2 {
		t.Fatalf("distinct boundary was suppressed: %+v", second)
	}
}

func TestInjectRejectsWrongBranchAndDigestWithoutMutation(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}}}
	before := aipapi.CloneCall(call)

	wrongBranch := e
	wrongBranch.BranchBinding, _ = capsule.NewBranchBinding("other", "a", "")
	if err := wrongBranch.Seal(); err != nil {
		t.Fatal(err)
	}
	got, err := Inject(Input{Call: call, Capsule: wrongBranch, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn"})
	if err == nil || !reflect.DeepEqual(got.Call, call) || got.Applied || got.Marker != (Marker{}) {
		t.Fatalf("wrong branch did not roll back: got=%+v err=%v", got, err)
	}
	if !reflect.DeepEqual(call, before) {
		t.Fatal("wrong branch mutated input call")
	}

	wrongDigest := e
	wrongDigest.ContentDigest = strings.Repeat("0", 71)
	got, err = Inject(Input{Call: call, Capsule: wrongDigest, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn"})
	if err == nil || !reflect.DeepEqual(got.Call, call) || got.Applied || got.Marker != (Marker{}) {
		t.Fatalf("wrong digest did not roll back: got=%+v err=%v", got, err)
	}
}

func TestInjectPreservesOpaqueAndEncryptedItemsByteForByte(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	opaque := []byte(`{"provider":"opaque","bytes":[1,2,3]}`)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindCompaction, Compaction: &aipapi.CompactionItem{
			EncryptedContent: "ciphertext==", Opaque: opaque,
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}},
	}}
	before := append([]byte(nil), call.Items[0].Compaction.Opaque...)
	out, err := Inject(Input{Call: call, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Call.Items[0].Compaction.Opaque, before) || out.Call.Items[0].Compaction.EncryptedContent != "ciphertext==" {
		t.Fatalf("opaque/encrypted item changed: %#v", out.Call.Items[0].Compaction)
	}
	if !bytes.Equal(call.Items[0].Compaction.Opaque, before) {
		t.Fatal("input opaque item was mutated")
	}
}

func TestInjectBudgetFailureReturnsExactCallAndNoMarker(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}}}
	got, err := Inject(Input{Call: call, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "txn", Limits: ProjectionLimits{MaxBytes: 1, MaxTokens: 1}})
	if err == nil || !errors.Is(err, ErrProjectionBudget) || !reflect.DeepEqual(got.Call, call) || got.Applied || got.Marker != (Marker{}) {
		t.Fatalf("budget failure did not roll back: got=%+v err=%v", got, err)
	}
}

func TestInjectPreservesNonNilEmptyAuthoritySlices(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	itemCall := aipapi.Call{Items: []aipapi.Item{}, PreviousResponseID: "resp-previous"}
	instructionCall := aipapi.Call{Items: []aipapi.Item{}, PreviousResponseID: "parent", Instructions: []aipapi.Message{}}

	itemOut, err := Inject(Input{Call: itemCall, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "item"})
	if err != nil {
		t.Fatal(err)
	}
	if itemOut.Call.Items == nil || itemOut.Call.Instructions != nil {
		t.Fatalf("item authority nilness changed: %#v", itemOut.Call)
	}
	instructionOut, err := Inject(Input{Call: instructionCall, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "instructions"})
	if err != nil {
		t.Fatal(err)
	}
	if len(instructionOut.Call.Items) != 1 || instructionOut.Call.Instructions == nil {
		t.Fatalf("instruction slice presence changed: %#v", instructionOut.Call)
	}
}

func TestSerializeBlockIsDeterministicAndDoesNotExposeBindingMetadata(t *testing.T) {
	t.Parallel()
	e := testCapsule(t)
	a, err := SerializeBlock(e, e.BranchBinding, ProjectionLimits{MaxBytes: 16_384, MaxTokens: 4_096})
	if err != nil {
		t.Fatal(err)
	}
	b, err := SerializeBlock(e, e.BranchBinding, ProjectionLimits{MaxBytes: 16_384, MaxTokens: 4_096})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) || !bytes.HasPrefix(a, []byte(BlockStart)) || !bytes.HasSuffix(a, []byte(BlockEnd)) {
		t.Fatalf("serialization is not stable/delimited: %q %q", a, b)
	}
	if bytes.Contains(a, []byte(e.BranchBinding)) || bytes.Contains(a, []byte(e.ContentDigest)) {
		t.Fatalf("internal binding metadata leaked: %q", a)
	}
}

func TestTokenEquivalentUsesConservativeOneByteConvention(t *testing.T) {
	t.Parallel()
	const input = "éx"
	if got, want := TokenEquivalent([]byte(input)), len([]byte(input)); got != want {
		t.Fatalf("TokenEquivalent(%q) = %d, want conservative byte count %d", input, got, want)
	}
}

func TestProjectionCapacityRejectsOverflow(t *testing.T) {
	t.Parallel()
	maxPayload := math.MaxInt - projectionOverhead
	got, err := projectionCapacity(maxPayload)
	if err != nil || got != math.MaxInt {
		t.Fatalf("projectionCapacity(max safe) = %d, %v; want %d, nil", got, err, math.MaxInt)
	}
	if _, err := projectionCapacity(maxPayload + 1); !errors.Is(err, ErrProjectionBudget) {
		t.Fatalf("projectionCapacity(overflow) error = %v, want ErrProjectionBudget", err)
	}
}

func testCapsule(t *testing.T) capsule.Envelope {
	t.Helper()
	binding, err := capsule.NewBranchBinding("session", "a-leg", "")
	if err != nil {
		t.Fatal(err)
	}
	e, err := capsule.New(binding)
	if err != nil {
		t.Fatal(err)
	}
	e.Revision = 7
	e.Plan.Steps = []capsule.PlanStep{{ID: "step-1", Text: "finish the accepted plan", Status: capsule.StepInProgress, SourceRef: "user"}}
	e.Decisions = []capsule.Decision{{ID: "decision-1", ConflictKey: "mode", Statement: "Use the bounded path", Status: capsule.DecisionActive, Authority: capsule.AuthorityUserExplicit, Rationale: "safety", SourceRef: "user"}}
	e.Constraints = []capsule.Fact{{ID: "constraint-1", Statement: "Do not expose secrets", Status: capsule.FactActive, Authority: capsule.AuthorityUserExplicit}}
	if err := e.Seal(); err != nil {
		t.Fatal(err)
	}
	return e
}
