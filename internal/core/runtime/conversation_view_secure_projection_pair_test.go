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
	msgItem := func(id, text string) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
	}
	call := &aipapi.Call{
		Session: aipapi.SessionRef{ClientSessionID: "secure-projection-pair"},
		Route:   libReRouteIntent(),
		Items:   []aipapi.Item{msgItem("m-anchor", "anchor"), msgItem("m-excluded", "excluded"), msgItem("m-survivor", "survivor")},
	}
	identityOf := func(it aipapi.Item) conversationprojection.MessageIdentity {
		t.Helper()
		id, err := conversationprojection.ItemIdentityOf(it)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	anchor := conversationprojection.MessageAnchor{Identity: identityOf(call.Items[0]), Occurrence: 1}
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
		NeverBackend:  []conversationprojection.Tag{{Identity: identityOf(call.Items[1]), Reason: "test"}},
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
	if probe.calls != 1 || !probe.sawProjected {
		t.Fatal("request transform must observe the early projected items")
	}
	if projected == nil || ibt.conversationFilteredBaseline == nil || ibt.ingressCall == nil {
		t.Fatal("secure preparation did not return both projections and ingress")
	}
	filtered, ingress := ibt.conversationFilteredBaseline, ibt.ingressCall
	for _, c := range []*aipapi.Call{projected, filtered, ingress} {
		if c.Items == nil || c.Instructions != nil {
			t.Fatal("item fixture lost authority or gained an instruction envelope")
		}
	}
	assertItems := func(label string, c *aipapi.Call, texts ...string) {
		t.Helper()
		if len(c.Items) != len(texts) {
			t.Fatalf("%s item count = %d, want %d", label, len(c.Items), len(texts))
		}
		for i, it := range c.Items {
			role := aipapi.RoleUser
			if texts[i] == "steering" {
				role = aipapi.RoleSystem
			}
			if it.Kind != aipapi.ItemKindMessage || it.Role != role || len(it.Content) != 1 || it.Content[0].Kind != aipapi.ContentPartText || it.Content[0].Text != texts[i] {
				t.Fatalf("%s item order or content changed at index %d", label, i)
			}
		}
	}
	assertItems("projected", projected, "anchor", "steering", "projected mutation")
	assertItems("filtered", filtered, "anchor", "survivor")
	assertItems("ingress", ingress, "anchor", "excluded", "survivor")
	assertItems("caller", call, "anchor", "excluded", "survivor")

	ev := ibt.conversationEvidence
	if ev == nil || ev.FilteredCount != 1 || ev.InjectedCount != 1 || ev.Fallbacks != nil || len(ev.Provenance) != 1 {
		t.Fatal("wrong exclusion, injection, fallback, or provenance counts")
	}
	want := conversationprojection.OverlayProvenance{
		OverlayID:               overlay.OverlayID,
		Revision:                overlay.Revision,
		SlotOrdinal:             overlay.SlotOrdinal,
		ResolvedKind:            after,
		ResolvedAnchor:          &anchor,
		InjectedIdentity:        identityOf(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "steering"}}}),
		InjectedAuthority:       "item",
		InjectedItemIndex:       1,
		InjectedTrajectoryIndex: 1,
	}
	if !reflect.DeepEqual(ev.Provenance[0], want) || !ev.Provenance[0].MatchesItem(projected.Items[1]) {
		t.Fatal("wrong exact anchor or injected item position")
	}

	filtered.Items[0].Content[0].Text = "filtered mutation"
	assertItems("projected after baseline mutation", projected, "anchor", "steering", "projected mutation")
	assertItems("ingress after baseline mutation", ingress, "anchor", "excluded", "survivor")
	assertItems("caller after baseline mutation", call, "anchor", "excluded", "survivor")
}

// Use the existing request-transform seam before the later route-stage clone can hide aliasing.
type projectionPairRequestProbe struct {
	calls        int
	sawProjected bool
}

func (*projectionPairRequestProbe) ID() string                        { return "secure-projection-pair-test" }
func (*projectionPairRequestProbe) Order() int                        { return 0 }
func (*projectionPairRequestProbe) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (p *projectionPairRequestProbe) Handle(_ context.Context, c *aipapi.Call, _ request.RequestMeta, _ request.Services) error {
	p.calls++
	p.sawProjected = len(c.Items) == 3 && len(c.Items[2].Content) == 1 && c.Items[2].Content[0].Text == "survivor"
	if !p.sawProjected {
		return errors.New("expected the retained tail before request transforms")
	}
	c.Items[2].Content[0].Text = "projected mutation"
	return nil
}
