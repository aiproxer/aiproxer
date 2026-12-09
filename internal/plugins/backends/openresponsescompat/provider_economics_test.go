package openresponsescompat

import (
	"math"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/accounting"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestDecodeUsageFieldsCapacityHintDoesNotOverflow(t *testing.T) {
	tests := []struct {
		name  string
		base  int
		extra int
		want  int
	}{
		{name: "normal", base: 3, extra: 8, want: 11},
		{name: "zero base", base: 0, extra: 8, want: 8},
		{name: "exact boundary", base: math.MaxInt - 8, extra: 8, want: math.MaxInt},
		{name: "just past boundary stays safe", base: math.MaxInt - 7, extra: 8, want: math.MaxInt - 7},
		{name: "maximum base stays safe", base: math.MaxInt, extra: 8, want: math.MaxInt},
		{name: "no extra", base: 5, extra: 0, want: 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mapCapacityHint(tc.base, tc.extra)
			if got != tc.want {
				t.Fatalf("mapCapacityHint(%d, %d) = %d, want %d", tc.base, tc.extra, got, tc.want)
			}
			if got < 0 {
				t.Fatalf("mapCapacityHint(%d, %d) overflowed to %d", tc.base, tc.extra, got)
			}
		})
	}
}

func TestParseResource_NativeMediaOnlyUsageIsEmitted(t *testing.T) {
	t.Parallel()
	const raw = `{
  "id": "resp_media_only",
  "object": "response",
  "created_at": 1719900000,
  "status": "completed",
  "model": "media-model",
  "output": [],
  "usage": {
    "input_image_tokens": 23,
    "output_audio_seconds": 1.5,
    "input_video_frames": 12,
    "output_document_pages": 2
  }
}`

	events, _, err := parseResource("compatible", []byte(raw), defaultResponseTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	var usage *aipapi.Event
	for i := range events {
		if events[i].Kind == aipapi.EventUsageDelta {
			usage = &events[i]
			break
		}
	}
	if usage == nil {
		t.Fatalf("native-only usage was dropped: %+v", events)
	}
	if usage.RawUsageJSON == "" {
		t.Fatal("native-only usage lost raw provider payload")
	}
}

func TestStreamMapper_NativeMediaOnlyUsageIsEmitted(t *testing.T) {
	t.Parallel()
	m := newStreamMapper("compatible", defaultResponseTestLimits())
	if _, err := m.mapRecord(created(`{"type":"response.created","sequence_number":0}`)); err != nil {
		t.Fatal(err)
	}
	events, err := m.mapRecord(rec("response.completed", `{"type":"response.completed","sequence_number":1,"response":{"id":"resp_media_only","status":"completed","model":"media-model","output":[],"usage":{"output_audio_seconds":1.5}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var usage *aipapi.Event
	for i := range events {
		if events[i].Kind == aipapi.EventUsageDelta {
			usage = &events[i]
			break
		}
	}
	if usage == nil {
		t.Fatalf("native-only streaming usage was dropped: %+v", events)
	}
	if usage.Accounting.ProviderRequestID != "resp_media_only" || usage.RawUsageJSON == "" {
		t.Fatalf("streaming native usage context = %+v", usage)
	}
}

// usageEventOf returns the single usage event of a mapped turn. The Responses
// family reports usage once per turn, so a row that sees none or several is
// itself a defect.
func usageEventOf(t *testing.T, events []aipapi.Event) aipapi.Event {
	t.Helper()
	var found []aipapi.Event
	for _, event := range events {
		if event.Kind == aipapi.EventUsageDelta {
			found = append(found, event)
		}
	}
	if len(found) != 1 {
		t.Fatalf("usage events = %d, want 1: %+v", len(found), events)
	}
	return found[0]
}

// TestParseResource_ProviderReportedCostBecomesOperatorMoney is the cost
// regression for the Responses family: a served response that reports
// `usage.cost` must surface the provider's authoritative charge, exactly like
// the Chat family. Losing it leaves the operator unable to reconcile what the
// provider billed us for a turn we served.
func TestParseResource_ProviderReportedCostBecomesOperatorMoney(t *testing.T) {
	t.Parallel()
	const raw = `{
  "id": "resp_cost",
  "object": "response",
  "created_at": 1719900000,
  "status": "completed",
  "model": "cost-model",
  "output": [],
  "usage": {
    "input_tokens": 1000000,
    "output_tokens": 1000000,
    "total_tokens": 2000000,
    "cost": 0.000000125
  }
}`

	events, _, err := parseResource("compatible", []byte(raw), defaultResponseTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	usage := usageEventOf(t, events)
	if !usage.CostPresent || usage.CostNanoUnits != 125 || usage.Currency != "USD" || usage.CostSource != accounting.CostSourceProviderReported {
		t.Fatalf("provider cost = present=%v nano=%d currency=%q source=%q, want present 125 USD %q",
			usage.CostPresent, usage.CostNanoUnits, usage.Currency, usage.CostSource, accounting.CostSourceProviderReported)
	}

	draft := providerEvidenceDraft(usage, "openresponses.compat.v2", "compatible:cost")
	if len(draft.Charges) != 1 {
		t.Fatalf("provider charges = %d, want 1: %+v", len(draft.Charges), draft.Charges)
	}
	charge := draft.Charges[0]
	if charge.Kind != sdkmetering.ChargeKindAggregate || charge.Currency != "USD" {
		t.Fatalf("provider charge = %+v, want one aggregate USD charge", charge)
	}
	if charge.Amount == nil || charge.Amount.CanonicalString() != "125/9" {
		t.Fatalf("provider charge amount = %v, want the reported 125 nano", charge.Amount)
	}
	evidence := map[string]string{}
	for _, field := range draft.Evidence {
		evidence[field.Path] = field.Lexeme
	}
	if evidence["$.cost.amount"] != "0.000000125" || evidence["$.cost.currency"] != "USD" {
		t.Fatalf("provider cost evidence = %+v, want the provider's own amount lexeme", evidence)
	}
}

// TestStreamMapper_ProviderReportedCostBecomesOperatorMoney is the streaming
// half of the same regression: the terminal response event carries the same
// usage object, so the mapped event must carry the same authoritative money.
func TestStreamMapper_ProviderReportedCostBecomesOperatorMoney(t *testing.T) {
	t.Parallel()
	events, _ := mustMap(t,
		created(`{"type":"response.created","sequence_number":0}`),
		rec("response.completed", `{"type":"response.completed","sequence_number":1,"response":{"id":"resp_cost_stream","status":"completed","model":"cost-model","output":[],"usage":{"input_tokens":1000000,"output_tokens":1000000,"total_tokens":2000000,"cost":0.000000125}}}`),
	)
	usage := usageEventOf(t, events)
	if !usage.CostPresent || usage.CostNanoUnits != 125 || usage.Currency != "USD" || usage.CostSource != accounting.CostSourceProviderReported {
		t.Fatalf("streamed provider cost = present=%v nano=%d currency=%q source=%q, want present 125 USD %q",
			usage.CostPresent, usage.CostNanoUnits, usage.Currency, usage.CostSource, accounting.CostSourceProviderReported)
	}
}

// TestParseResource_AbsentProviderCostInventedNothing keeps the mapping honest
// in the other direction: a provider that reports only tokens must not be
// given a cost, and must not produce a synthetic zero charge.
func TestParseResource_AbsentProviderCostInventedNothing(t *testing.T) {
	t.Parallel()
	const raw = `{
  "id": "resp_no_cost",
  "object": "response",
  "created_at": 1719900000,
  "status": "completed",
  "model": "cost-model",
  "output": [],
  "usage": {"input_tokens": 4, "output_tokens": 2, "total_tokens": 6}
}`

	events, _, err := parseResource("compatible", []byte(raw), defaultResponseTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	usage := usageEventOf(t, events)
	if usage.CostPresent || usage.CostNanoUnits != 0 || usage.Currency != "" || usage.CostSource != "" {
		t.Fatalf("absent provider cost became money: %+v", usage)
	}
	if draft := providerEvidenceDraft(usage, "openresponses.compat.v2", "compatible:no-cost"); len(draft.Charges) != 0 {
		t.Fatalf("absent provider cost invented a charge: %+v", draft.Charges)
	}
}

// TestParseResource_ProviderCostOnlyUsageIsEmitted keeps the emission gate
// honest: a provider that reports money without any token quantity still
// billed us for the served turn, so the cost must reach the canonical stream.
func TestParseResource_ProviderCostOnlyUsageIsEmitted(t *testing.T) {
	t.Parallel()
	const raw = `{
  "id": "resp_cost_only",
  "object": "response",
  "created_at": 1719900000,
  "status": "completed",
  "model": "cost-model",
  "output": [],
  "usage": {"cost": 0.000000125}
}`

	events, _, err := parseResource("compatible", []byte(raw), defaultResponseTestLimits())
	if err != nil {
		t.Fatal(err)
	}
	usage := usageEventOf(t, events)
	if !usage.CostPresent || usage.CostNanoUnits != 125 {
		t.Fatalf("cost-only usage = present=%v nano=%d, want the reported 125 nano", usage.CostPresent, usage.CostNanoUnits)
	}
}

func TestProviderEvidence_CompatibleNativeMediaPreservesDirectionAndNativeUnits(t *testing.T) {
	t.Parallel()
	const raw = `{
  "input_image_tokens": 23,
  "output_image_count": 2,
  "input_audio_seconds": 1.5,
  "output_audio_tokens": 7,
  "input_video_frames": 12,
  "output_video_seconds": 2.5,
  "input_document_pages": 3,
  "output_file_pages": 4,
  "input_bytes": 4096,
  "output_document_tokens": 9
}`
	event := aipapi.Event{
		Kind:         aipapi.EventUsageDelta,
		RawUsageJSON: raw,
		Accounting: aipapi.UsageAccountingMetadata{
			Source:    aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative,
		},
	}
	draft := providerEvidenceDraft(event, "openresponses.compat.v2", "compatible:media")
	want := map[string]string{
		"input/image_token/token":     "23/0",
		"output/image/image":          "2/0",
		"input/audio/second":          "15/1",
		"output/audio_token/token":    "7/0",
		"input/video/frame":           "12/0",
		"output/video/second":         "25/1",
		"input/document/page":         "3/0",
		"output/file/page":            "4/0",
		"input/file/byte":             "4096/0",
		"output/document_token/token": "9/0",
	}
	if len(draft.Measures) != len(want) {
		t.Fatalf("native measures = %d, want %d: %+v", len(draft.Measures), len(want), draft.Measures)
	}
	for _, measure := range draft.Measures {
		key := string(measure.Key.Direction) + "/" + measure.Key.Component + "/" + measure.Key.Unit
		value, ok := want[key]
		if !ok {
			t.Errorf("unexpected native measure key %q", key)
			continue
		}
		if measure.Value == nil || measure.Value.CanonicalString() != value {
			t.Errorf("native measure %q = %+v, want %s", key, measure.Value, value)
		}
		if measure.Key.SchemaID != "openresponses.usage.v2" || measure.MethodRef != "openresponses.usage.native.v2" {
			t.Errorf("native measure provenance = %+v", measure)
		}
	}
	for _, measure := range draft.Measures {
		if measure.Key.Component == sdkmetering.ComponentTextToken {
			t.Fatalf("native media was converted to text tokens: %+v", measure)
		}
	}
	if len(draft.Evidence) != len(want) {
		t.Fatalf("native evidence = %d, want %d", len(draft.Evidence), len(want))
	}
}

func TestProviderEvidence_CompatibleNativeEvidenceRetainsActualProviderPaths(t *testing.T) {
	t.Parallel()
	const raw = `{
  "prompt_audio_seconds": 1.5,
  "input_tokens_details": {"images": 2}
}`
	event := aipapi.Event{
		Kind:         aipapi.EventUsageDelta,
		RawUsageJSON: raw,
		Accounting: aipapi.UsageAccountingMetadata{
			Source:    aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative,
		},
	}
	draft := providerEvidenceDraft(event, "openresponses.compat.v2", "compatible:paths")
	want := map[string]string{
		"$.usage.prompt_audio_seconds":        "1.5",
		"$.usage.input_tokens_details.images": "2",
	}
	for _, field := range draft.Evidence {
		if value, ok := want[field.Path]; ok {
			if !field.Present || field.Lexeme != value {
				t.Errorf("evidence %q = %+v, want present lexeme %q", field.Path, field, value)
			}
			delete(want, field.Path)
		}
	}
	if len(want) != 0 {
		t.Fatalf("native provider paths missing: %v (evidence=%+v)", want, draft.Evidence)
	}
}

func TestProviderEvidence_CompatibleStreamBindsV2AndRetainsLateCorrection(t *testing.T) {
	t.Parallel()
	first := aipapi.Event{
		Kind:         aipapi.EventUsageDelta,
		InputTokens:  4,
		OutputTokens: 2,
		TotalTokens:  6,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, TotalTokens: true,
		},
		RawUsageJSON: `{"input_tokens":4,"output_tokens":2,"total_tokens":6,"input_image_count":1,"output_audio_seconds":1.5}`,
		Accounting: aipapi.UsageAccountingMetadata{
			Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			ProviderRequestID: "compat-resp-1", DedupeKey: "compat:compat-resp-1",
		},
	}
	rawStream := newProviderEventStream([]aipapi.Event{first}, "openresponses.compat.v2")
	stream, ok := rawStream.(*providerEventStream)
	if !ok {
		t.Fatalf("provider event stream is %T, want *providerEventStream", rawStream)
	}
	if got := stream.DrainEconomicObservations(); len(got) != 0 {
		t.Fatalf("unbound compatible evidence escaped: %d", len(got))
	}
	stream.BindEconomicEvidence(coremetering.ObservationIdentity{
		StoreID: "store", RequestID: "request", CallID: "call", BillingCallID: "billing",
		ALegID: "a-leg", BLegID: "b-leg", AttemptID: "attempt",
	})
	observations := stream.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("initial compatible observations = %d, want 1", len(observations))
	}
	initial := observations[0]
	if initial.Version != sdkmetering.ObservationVersionV2 || initial.Authority != sdkmetering.AuthorityObservedClaim || initial.Acquisition != sdkmetering.AcquisitionProviderResponse {
		t.Fatalf("provider authority/provenance = version=%d authority=%q acquisition=%q", initial.Version, initial.Authority, initial.Acquisition)
	}
	if initial.Subject.Kind != sdkmetering.SubjectBLeg || initial.Subject.BLegID != "b-leg" || initial.Subject.ProviderRequestID != "compat-resp-1" {
		t.Fatalf("provider observation lineage = %+v", initial.Subject)
	}
	if initial.Semantics != sdkmetering.SemanticsCumulative {
		t.Fatalf("initial semantics = %q, want cumulative", initial.Semantics)
	}
	if _, err := sdkmetering.ProjectObservationToFact(initial); err == nil {
		t.Fatal("fractional native media measure must not be coerced through the V1 bridge")
	}

	correction := first
	correction.InputTokens = 5
	correction.TotalTokens = 7
	correction.RawUsageJSON = `{"input_tokens":5,"output_tokens":2,"total_tokens":7,"input_image_count":1,"output_audio_seconds":2.5}`
	stream.Add(providerEvidenceDraft(correction, "openresponses.compat.v2", "compat:compat-resp-1"))
	corrected := stream.DrainEconomicObservations()
	if len(corrected) != 1 {
		t.Fatalf("late compatible correction observations = %d, want 1", len(corrected))
	}
	if corrected[0].Revision != 2 || corrected[0].Semantics != sdkmetering.SemanticsReplacement {
		t.Fatalf("late correction revision/semantics = %d/%q", corrected[0].Revision, corrected[0].Semantics)
	}
	if len(corrected[0].Supersedes) != 1 || corrected[0].Supersedes[0].ObservationID != initial.ID {
		t.Fatalf("late correction supersession = %+v, want %q", corrected[0].Supersedes, initial.ID)
	}
}

func TestProviderEvidence_CompatibleAssistantMediaDoesNotInventProviderEconomics(t *testing.T) {
	t.Parallel()
	rawStream := newProviderEventStream([]aipapi.Event{
		{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://cdn.example/image.png"},
		{Kind: aipapi.EventAssistantFileRef, AssistantRef: "file-output-1"},
		{
			Kind: aipapi.EventUsageDelta, InputTokens: 4, OutputTokens: 2, TotalTokens: 6,
			UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
			RawUsageJSON:  `{"input_tokens":4,"output_tokens":2,"total_tokens":6}`,
			Accounting: aipapi.UsageAccountingMetadata{
				Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
				DedupeKey: "compat:media-absent",
			},
		},
	}, "openresponses.compat.v2")
	stream, ok := rawStream.(*providerEventStream)
	if !ok {
		t.Fatalf("provider event stream is %T, want *providerEventStream", rawStream)
	}
	stream.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	observations := stream.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("assistant-media observation count = %d, want one usage observation", len(observations))
	}
	for _, measure := range observations[0].Measures {
		switch measure.Key.Component {
		case sdkmetering.ComponentImage, sdkmetering.ComponentImageToken,
			sdkmetering.ComponentAudio, sdkmetering.ComponentAudioToken,
			sdkmetering.ComponentVideo, sdkmetering.ComponentVideoToken,
			sdkmetering.ComponentDocument, sdkmetering.ComponentDocumentToken,
			sdkmetering.ComponentFile:
			t.Fatalf("assistant media reference invented provider measure: %+v", measure)
		}
	}
	if len(observations[0].Charges) != 0 {
		t.Fatalf("assistant media reference invented provider charge: %+v", observations[0].Charges)
	}
}

// TestProviderEventStreamDelegatesToEmbeddedBuffer is a termination
// regression: BindEconomicEvidence and DrainEconomicObservations must delegate
// to the embedded buffer, never recurse into themselves (a qualifying
// embedded selector must stay explicit where the outer method shadows it).
func TestProviderEventStreamDelegatesToEmbeddedBuffer(t *testing.T) {
	t.Parallel()
	stream := &providerEventStream{
		events:                 nil,
		ProviderEvidenceBuffer: coremetering.NewProviderEvidenceBuffer(),
	}
	stream.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BillingCallID: "call", BLegID: "b-1"})
	if got := stream.DrainEconomicObservations(); len(got) != 0 {
		t.Fatalf("empty buffer drained %d observations, want 0", len(got))
	}
}
