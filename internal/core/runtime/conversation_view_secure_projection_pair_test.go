package runtime

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

func TestConversationViewSecureProjectionPair(t *testing.T) {
	const after = conversationprojection.PlacementAfterMessage
	msg := func(text string) aipapi.Message {
		return aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}}
	}
	call := &aipapi.Call{
		Session:  aipapi.SessionRef{ClientSessionID: "secure-projection-pair"},
		Route:    libReRouteIntent(),
		Messages: []aipapi.Message{msg("anchor"), msg("excluded"), msg("survivor")},
	}
	identityOf := func(m aipapi.Message) conversationprojection.MessageIdentity {
		t.Helper()
		id, err := conversationprojection.MessageIdentityOf(m)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	anchor := conversationprojection.MessageAnchor{Identity: identityOf(call.Messages[0]), Occurrence: 1}
	overlay := conversationprojection.Overlay{
		OverlayID:           "pair-anchor",
		Revision:            2,
		SlotOrdinal:         1,
		Active:              true,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering"},
		Placement:           conversationprojection.Placement{Kind: after, Anchor: &anchor},
		AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
	}
	snap := conversationprojection.Snapshot{
		StateRevision: 7,
		NeverBackend:  []conversationprojection.Tag{{Identity: identityOf(call.Messages[1]), Reason: "test"}},
		Steering:      []conversationprojection.Overlay{overlay},
	}
	reader := &countingReader{base: &staticReader{snap: snap}}
	probe := &projectionPairRequestProbe{}
	ex, _ := newSecureExecutorForCV(t, reader, extensions.SnapshotOptions{
		FeaturePlanes: freezeBundle(testFeatureBundle{RequestTransforms: []request.Transform{probe}}),
	})
	ctx := withTestPrincipal(t.Context(), "projection-pair-owner")
	ibt, projected, _, err := ex.prepareIdentity(ctx, ex.Bus, call, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reader.Count() != 1 || !ibt.secureTurnOK || !ibt.convSnapshotSet || !reflect.DeepEqual(ibt.conversationSnapshot, snap) {
		t.Fatal("secure preparation must consume one authoritative snapshot")
	}
	if probe.calls != 1 || !probe.emptyInstructions {
		t.Fatal("early projected Instructions must be present and empty")
	}
	if projected == nil || ibt.conversationFilteredBaseline == nil || ibt.ingressCall == nil {
		t.Fatal("secure preparation did not return both projections and ingress")
	}
	filtered, ingress := ibt.conversationFilteredBaseline, ibt.ingressCall
	if projected.Instructions != nil || filtered.Instructions == nil || len(filtered.Instructions) != 0 || ingress.Instructions != nil {
		t.Fatal("lost early baseline presence or changed returned/ingress normalization")
	}
	for _, c := range []*aipapi.Call{projected, filtered, ingress} {
		if c.Items != nil {
			t.Fatal("legacy fixture acquired item authority")
		}
	}
	assertMessages := func(label string, c *aipapi.Call, texts ...string) {
		t.Helper()
		if len(c.Messages) != len(texts) {
			t.Fatalf("%s message count = %d, want %d", label, len(c.Messages), len(texts))
		}
		for i, m := range c.Messages {
			role := aipapi.RoleUser
			if texts[i] == "steering" {
				role = aipapi.RoleSystem
			}
			if m.Role != role || len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartText || m.Parts[0].Text != texts[i] {
				t.Fatalf("%s message order or content changed at index %d", label, i)
			}
		}
	}
	assertMessages("projected", projected, "anchor", "steering", "projected mutation")
	assertMessages("filtered", filtered, "anchor", "survivor")
	assertMessages("ingress", ingress, "anchor", "excluded", "survivor")
	assertMessages("caller", call, "anchor", "excluded", "survivor")

	ev := ibt.conversationEvidence
	if ev == nil || ev.FilteredCount != 1 || ev.InjectedCount != 1 || ev.Fallbacks != nil || len(ev.Provenance) != 1 {
		t.Fatal("wrong exclusion, injection, fallback, or provenance counts")
	}
	instruction, index := false, 1
	want := conversationprojection.OverlayProvenance{
		OverlayID:                   overlay.OverlayID,
		Revision:                    overlay.Revision,
		SlotOrdinal:                 overlay.SlotOrdinal,
		ResolvedKind:                after,
		ResolvedAnchor:              &anchor,
		InjectedIdentity:            identityOf(aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("steering")}}),
		InjectedAuthority:           "legacy",
		InjectedLegacyIsInstruction: &instruction,
		InjectedLegacyIndex:         &index,
		InjectedTrajectoryIndex:     1,
	}
	if !reflect.DeepEqual(ev.Provenance[0], want) || !ev.Provenance[0].MatchesMessage(projected.Messages[1]) {
		t.Fatal("wrong exact anchor or injected legacy position")
	}

	filtered.Messages[0].Parts[0].Text = "filtered mutation"
	assertMessages("projected after baseline mutation", projected, "anchor", "steering", "projected mutation")
	assertMessages("ingress after baseline mutation", ingress, "anchor", "excluded", "survivor")
	assertMessages("caller after baseline mutation", call, "anchor", "excluded", "survivor")
}

// Use the existing request-transform seam before the later route-stage clone can hide aliasing.
type projectionPairRequestProbe struct {
	calls             int
	emptyInstructions bool
}

func (*projectionPairRequestProbe) ID() string                        { return "secure-projection-pair-test" }
func (*projectionPairRequestProbe) Order() int                        { return 0 }
func (*projectionPairRequestProbe) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (p *projectionPairRequestProbe) Handle(_ context.Context, c *aipapi.Call, _ request.RequestMeta, _ request.Services) error {
	p.calls++
	p.emptyInstructions = c.Instructions != nil && len(c.Instructions) == 0
	if len(c.Messages) != 3 || len(c.Messages[2].Parts) != 1 || c.Messages[2].Parts[0].Text != "survivor" {
		return errors.New("expected the retained tail before request transforms")
	}
	c.Messages[2].Parts[0].Text = "projected mutation"
	return nil
}
