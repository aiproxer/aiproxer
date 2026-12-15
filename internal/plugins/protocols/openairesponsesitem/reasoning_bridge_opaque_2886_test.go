package openairesponsesitem_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: the bridge either preserves a reasoning part's payload or fails
// closed. An openresponses-dialect part carrying an opaque vendor payload
// whose keys happen to be envelope-shaped must not be silently converted while
// dropping that payload: admission would then claim lossless replay while the
// backend loses data (#2886 no-hidden-degradation).
// Source: BridgeOpenResponsesReasoningPart is the shared eligibility
// definition for admission (openaicaps) and execution (openairesponses).
// Mutant: peek only fields["id"] and rebuild the envelope from canonical
// carriers -> opaque payload silently dropped under a lossless claim -> FAIL.
func TestBridgeOpenResponsesReasoningPart_OpaquePayloadNotSilentlyDropped2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Text:           "plan",
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
		Opaque:         jsoncodec.RawMessage(`{"encrypted_content":"vendor-blob"}`),
	}
	got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err == nil {
		t.Fatalf("opaque-bearing openresponses part must be unbridgeable, got %+v", got)
	}
	if got != nil {
		t.Fatalf("failed bridge must not return a part, got %+v", got)
	}
}

// Claim: a foreign, non-envelope opaque payload also fails closed rather than
// producing a converted part that silently dropped it.
// Source: same shared eligibility definition.
// Mutant: ignore opaque parsing errors -> foreign payload becomes lossless
// replay with the payload gone -> FAIL.
func TestBridgeOpenResponsesReasoningPart_ForeignOpaqueFailsClosed2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:      "rs_1",
		Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
		Text:    "plan",
		Opaque:  jsoncodec.RawMessage(`{"type":"redacted_thinking","data":"abc123"}`),
	}
	if got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed"); err == nil {
		t.Fatalf("foreign opaque reasoning payload must fail closed, got %+v", got)
	}
}

// Claim: a nil reasoning part is a caller bug and must surface as an error, not
// a panic, from the shared eligibility definition used by admission.
// Source: exported function contract.
func TestBridgeOpenResponsesReasoningPart_NilPartDoesNotPanic2886(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil part must not panic: %v", r)
		}
	}()
	if got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(nil, "", "completed"); err == nil || got != nil {
		t.Fatalf("nil part must fail closed, got part=%+v err=%v", got, err)
	}
}

// Claim: an embedded part with no identity anywhere is unbridgeable (never
// fabricate an id), while a part carrying its identity on the part bridges
// under that identity.
// Source: #2886 embedded-parts follow-up.
func TestBridgeOpenResponsesReasoningPart_EmbeddedIdentityContract2886(t *testing.T) {
	t.Parallel()
	base := func(id string) *aipapi.ReasoningPart {
		return &aipapi.ReasoningPart{
			ID:             id,
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
		}
	}
	if got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(base(""), "", "completed"); err == nil {
		t.Fatalf("ID-less embedded part must be unbridgeable, got %+v", got)
	}
	got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(base("rs_2"), "", "completed")
	if err != nil {
		t.Fatalf("embedded part with identity must bridge: %v", err)
	}
	if strings.TrimSpace(got.ID) != "rs_2" {
		t.Fatalf("bridged embedded part id = %q, want rs_2", got.ID)
	}
}

// Claim: the call-level bridge leaves a call without openresponses-dialect
// reasoning untouched and does not mutate its input when it does convert.
// Source: shared admission/execution bridge contract.
func TestBridgeOpenResponsesReasoningCall_DoesNotMutateInput2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					ID:             "rs_1",
					Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}}
	original := call.Items[0].Content[0].Reasoning
	bridged, err := openairesponsesitem.BridgeOpenResponsesReasoningCall(call)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if call.Items[0].Content[0].Reasoning != original {
		t.Fatal("input call must not be mutated")
	}
	if aipapi.NormalizeReasoningDialect(call.Items[0].Content[0].Reasoning.Dialect) != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatal("input part dialect must be unchanged")
	}
	got := bridged.Items[0].Content[0].Reasoning
	if got == nil || aipapi.NormalizeReasoningDialect(got.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("bridged part dialect = %+v, want responses item dialect", got)
	}

	plain := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}},
	}}}
	unchanged, err := openairesponsesitem.BridgeOpenResponsesReasoningCall(plain)
	if err != nil {
		t.Fatalf("plain bridge: %v", err)
	}
	if &unchanged.Items[0] != &plain.Items[0] {
		t.Fatal("call without openresponses history must be returned unchanged")
	}
}

// Claim: when the surrounding item ID and the part ID disagree, the bridge
// fails closed instead of silently adopting one identity and dropping the
// other under a lossless admission claim (#2886 cross-dialect bridge).
// Source: the bridge is the shared admission/execution eligibility
// definition; conflicting IDs are explicit degradation, never a silent pick.
// Mutant: prefer the id hint without comparing rp.ID -> the envelope
// carries the hint ID while the part's own ID vanishes -> FAIL.
func TestBridgeOpenResponsesReasoningPart_IDConflictFailsClosed2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_part",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
	}
	got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "rs_item", "completed")
	if err == nil || got != nil {
		t.Fatalf("conflicting part/item IDs must fail closed, got part=%+v err=%v", got, err)
	}
}

// Claim: the part's own Status carrier is authoritative for the bridged
// envelope; the surrounding-item status hint is only a fallback for parts
// that carry no status. An incomplete part must never be rewritten to the
// containing item's completed status (no fabricated history, #2886).
// Source: ReasoningPart.Status is the canonical carrier populated by every
// producer (Finding 5); embedded parts rely on it because their containing
// message item carries a different item's lifecycle status.
// Mutant: resolve status from the hint alone -> incomplete becomes
// completed (or vanishes when no hint is passed) -> FAIL.
func TestBridgeOpenResponsesReasoningPart_PartStatusAuthoritative2886(t *testing.T) {
	t.Parallel()
	mk := func(status aipapi.ItemStatus) *aipapi.ReasoningPart {
		return &aipapi.ReasoningPart{
			ID:             "rs_1",
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Status:         status,
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
		}
	}
	for name, tc := range map[string]struct {
		partStatus aipapi.ItemStatus
		hint       string
		want       aipapi.ItemStatus
	}{
		"part status without hint": {partStatus: aipapi.ItemStatusIncomplete, hint: "", want: aipapi.ItemStatusIncomplete},
		"part status beats hint":   {partStatus: aipapi.ItemStatusIncomplete, hint: "completed", want: aipapi.ItemStatusIncomplete},
		"hint is fallback":         {partStatus: "", hint: "incomplete", want: aipapi.ItemStatusIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(mk(tc.partStatus), "", tc.hint)
			if err != nil {
				t.Fatalf("bridge: %v", err)
			}
			if got.Status != tc.want {
				t.Fatalf("bridged part status = %q, want %q", got.Status, tc.want)
			}
			if !strings.Contains(string(got.Opaque), `"status":"`+string(tc.want)+`"`) {
				t.Fatalf("bridged envelope must carry status %q, got %s", tc.want, got.Opaque)
			}
		})
	}
}

// Claim: an embedded incomplete part inside a completed message item keeps
// its incomplete status through the call-level bridge used by admission
// and execution (#2886).
// Source: BridgeOpenResponsesReasoningCall passes the containing message
// item's status as the hint for embedded parts; the part carrier must win.
// Mutant: hint-only status resolution -> envelope status completed -> FAIL.
func TestBridgeOpenResponsesReasoningCall_EmbeddedPartStatusPreserved2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				ID:             "rs_1",
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Status:         aipapi.ItemStatusIncomplete,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"cut off"}]`),
				SummaryPresent: true,
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	}}}
	bridged, err := openairesponsesitem.BridgeOpenResponsesReasoningCall(call)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	got := bridged.Items[0].Content[0].Reasoning
	if got == nil || got.Status != aipapi.ItemStatusIncomplete {
		t.Fatalf("embedded bridged status = %+v, want incomplete", got)
	}
	if !strings.Contains(string(got.Opaque), `"status":"incomplete"`) {
		t.Fatalf("embedded bridged envelope must carry incomplete status, got %s", got.Opaque)
	}
}

// Claim: encrypted_content bytes are payload on the same terms as
// summary/content bytes: a part carrying the bytes bridges them into the
// envelope instead of silently dropping them (#2886).
// Source: ReasoningPayloadBytes charges EncryptedContent bytes regardless
// of the presence flag, and the bridge already treats summary/content
// bytes as present when the flag is unset; encrypted must not differ.
// Mutant: gate encrypted_content on EncryptedContentPresent alone ->
// bytes silently dropped under a lossless claim -> FAIL. An explicit
// JSON null with the flag set must keep bridging as null.
func TestBridgeOpenResponsesReasoningPart_EncryptedBytesWithoutPresent2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:               "rs_1",
		Dialect:          aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:          jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:   true,
		EncryptedContent: jsoncodec.RawMessage(`"enc-opaque"`),
	}
	got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if !got.EncryptedContentPresent || !strings.Contains(string(got.Opaque), `"encrypted_content":"enc-opaque"`) {
		t.Fatalf("encrypted bytes must bridge, got present=%v opaque=%s", got.EncryptedContentPresent, got.Opaque)
	}

	nullPart := &aipapi.ReasoningPart{
		ID:                      "rs_1",
		Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`null`),
		EncryptedContentPresent: true,
	}
	got, err = openairesponsesitem.BridgeOpenResponsesReasoningPart(nullPart, "", "completed")
	if err != nil {
		t.Fatalf("bridge explicit null: %v", err)
	}
	if !strings.Contains(string(got.Opaque), `"encrypted_content":null`) {
		t.Fatalf("explicit null encrypted_content must bridge as null, got %s", got.Opaque)
	}
}

// Claim: a part whose identity exceeds the ReasoningPart.ID bound
// (MaxRefStringBytes) cannot bridge: the bridged part would materialize
// that oversize ID as its carrier and fail canonical validation
// downstream (#2886 oversize-id remediation). The invalid-UTF-8 case
// passes the raw ID bound (3000 bytes) but expands past it across the
// JSON round-trip (each invalid byte becomes a 3-byte U+FFFD), so only
// the post-canonization bound on the extracted carrier rejects it.
// Source: BridgeOpenResponsesReasoningPart is the shared eligibility
// definition; ineligible identities fail closed there, explicitly.
// Mutant: omit the ID bound after canonization -> bridged part
// carries the oversize ID -> FAIL (invalid-UTF-8 case).
func TestBridgeOpenResponsesReasoningPart_OversizeIDFailsClosed2886(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{
		"ascii oversize":         strings.Repeat("r", aipapi.MaxRefStringBytes+1),
		"invalid utf8 expansion": strings.Repeat("\xff", 3000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			part := &aipapi.ReasoningPart{
				ID:             id,
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			}
			got, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
			if err == nil || got != nil {
				t.Fatalf("oversize part ID must fail closed, got part=%+v err=%v", got, err)
			}
		})
	}
}
