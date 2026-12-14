// Fact and source-event identity: versioned keys, delimiter safety, and legacy aliasing.

package metering_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// Phase 3.1 RED public identity/correction seams (requirements 5.5–5.7, 6.1–6.4,
// 13.1; design Deterministic Identity / Corrections, D2, D6, D7, D17).
//
// Deferred production seams to tasks 3.2–3.4 (no fake compile sentinels):
// SourceEventRef encoding API, schema V2 columns, store-scoped source_event_key
// uniqueness, and supersession graph persistence.

func TestFact_IdentityVersionAndRevisionFields(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeFor[metering.Fact]()
	for _, name := range []string{"IdentityVersion", "SourceRevision", "SourceEventKind", "SourceID"} {
		if _, ok := rt.FieldByName(name); !ok {
			t.Fatalf("Fact.%s missing (design Deterministic Identity / V-06; task 3.2)", name)
		}
	}
}

func TestFact_SourceEventKeyIncludesIdentityVersionRevision(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeFor[metering.Fact]()
	_, hasVersion := rt.FieldByName("IdentityVersion")
	_, hasRevision := rt.FieldByName("SourceRevision")
	if !hasVersion || !hasRevision {
		t.Fatal("Fact lacks IdentityVersion/SourceRevision required for source_event_key (design Deterministic Identity; task 3.2)")
	}
	if _, ok := rt.MethodByName("SourceEventKey"); !ok {
		// IdempotencyKey today is StreamID+FactID only; V2 requires versioned source key.
		if _, ok := rt.MethodByName("CanonicalSourceEventKey"); !ok {
			t.Fatal("Fact.SourceEventKey/CanonicalSourceEventKey missing (design Deterministic Identity; task 3.2)")
		}
	}
}

func TestOrdinaryFact_RejectsNegativeQuantity(t *testing.T) {
	t.Parallel()
	f := customerIngressFact("req-neg", "fe-neg", 1)
	f.Kind = metering.FactKindDelta
	f.Quantities = []metering.Quantity{{
		Component: metering.ComponentInputToken,
		Unit:      metering.UnitToken,
		Value:     -1,
		Present:   true,
	}}
	if err := f.Validate(); err == nil {
		t.Fatal("ordinary non-correction fact must reject negative quantity (req 6.4; task 3.2)")
	}
}

func TestOrdinaryFact_RejectsNegativeMoney(t *testing.T) {
	t.Parallel()
	f := operatorEgressFact("att-neg", "be-neg", 1)
	f.Kind = metering.FactKindCumulative
	f.Money = &metering.MoneyObservation{NanoUnits: -5, Currency: "USD", Present: true, Source: metering.SourceProviderReported}
	if err := f.Validate(); err == nil {
		t.Fatal("ordinary non-correction fact must reject negative money (req 6.4; task 3.2)")
	}
}

func TestCorrectionFact_AllowsSignedNegativeDelta(t *testing.T) {
	t.Parallel()
	f := operatorEgressFact("att-corr", "be-corr", 2)
	f.Kind = metering.FactKindCorrection
	f.Supersedes = []string{"be-base"}
	f.Quantities = []metering.Quantity{{
		Component: metering.ComponentOutputToken,
		Unit:      metering.UnitToken,
		Value:     -3,
		Present:   true,
	}}
	if err := f.Validate(); err != nil {
		t.Fatalf("signed correction delta must validate: %v (req 6.4; design Corrections)", err)
	}
}

func TestPerspectiveBoundaryLifecycle_CustomerUsesFrontend(t *testing.T) {
	t.Parallel()
	bad := customerIngressFact("req-d2", "fe-d2", 1)
	bad.Boundary = metering.BoundaryBackendEgress
	if err := bad.Validate(); err == nil {
		t.Fatal("customer perspective must reject backend boundary (req 5.5; design D2; task 3.2)")
	}
	badLife := customerIngressFact("req-d2b", "fe-d2b", 1)
	badLife.Lifecycle = metering.LifecycleBackendAttempt
	if err := badLife.Validate(); err == nil {
		t.Fatal("customer frontend fact must reject backend-attempt lifecycle (req 5.5; task 3.2)")
	}
}

func TestPerspectiveBoundaryLifecycle_OperatorUsesBackend(t *testing.T) {
	t.Parallel()
	bad := operatorIngressFact("att-d2", "be-d2", 1)
	bad.Boundary = metering.BoundaryFrontendIngress
	if err := bad.Validate(); err == nil {
		t.Fatal("operator perspective must reject frontend boundary (req 5.5; design D2; task 3.2)")
	}
}

func customerIngressFact(requestID, factID string, seq int64) metering.Fact {
	return metering.Fact{
		FactID:      factID,
		StreamID:    "customer-request:" + requestID,
		Sequence:    seq,
		Kind:        metering.FactKindCumulative,
		Perspective: metering.PerspectiveCustomer,
		Boundary:    metering.BoundaryFrontendIngress,
		Lifecycle:   metering.LifecycleLogicalRequest,
		Correlation: metering.Correlation{RequestID: requestID, TraceID: "trace-" + requestID},
		FrontendID:  "openai-responses",
		Source:      metering.SourceObserved,
		Authority:   metering.AuthorityAuthoritative,
		Presence:    metering.PresencePresent,
		Quantities: []metering.Quantity{{
			Component: metering.ComponentInputToken,
			Unit:      metering.UnitToken,
			Value:     10,
			Present:   true,
		}},
	}
}

func operatorIngressFact(attemptID, factID string, seq int64) metering.Fact {
	return metering.Fact{
		FactID:      factID,
		StreamID:    "operator-attempt:" + attemptID,
		Sequence:    seq,
		Kind:        metering.FactKindCumulative,
		Perspective: metering.PerspectiveOperator,
		Boundary:    metering.BoundaryBackendIngress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{
			RequestID: "req-" + attemptID,
			AttemptID: attemptID,
			BLegID:    "b-" + attemptID,
		},
		BackendID: "openai",
		Model:     "gpt-test",
		Source:    metering.SourceDerived,
		Authority: metering.AuthorityAuthoritative,
		Presence:  metering.PresencePresent,
		Quantities: []metering.Quantity{{
			Component: metering.ComponentInputToken,
			Unit:      metering.UnitToken,
			Value:     12,
			Present:   true,
		}},
	}
}

func operatorEgressFact(attemptID, factID string, seq int64) metering.Fact {
	f := operatorIngressFact(attemptID, factID, seq)
	f.Boundary = metering.BoundaryBackendEgress
	f.Source = metering.SourceProviderReported
	f.Quantities = []metering.Quantity{{
		Component: metering.ComponentOutputToken,
		Unit:      metering.UnitToken,
		Value:     4,
		Present:   true,
	}}
	return f
}

// Phase 3.1 property/fuzz seeds for ordinary non-negative quantities
// (requirement 13.8). No generated corpus committed.

func Fuzz_FactValidate_OrdinaryNonNegative(f *testing.F) {
	f.Add(int64(0))
	f.Add(int64(1))
	f.Add(int64(-1))
	f.Add(int64(-42))
	f.Fuzz(func(t *testing.T, value int64) {
		fact := customerIngressFact("fuzz-req", "fuzz-fe", 1)
		fact.Kind = metering.FactKindDelta
		fact.Quantities = []metering.Quantity{{
			Component: metering.ComponentInputToken,
			Unit:      metering.UnitToken,
			Value:     value,
			Present:   true,
		}}
		err := fact.Validate()
		if value < 0 && err == nil {
			t.Fatalf("negative ordinary quantity %d must fail validation (req 6.4)", value)
		}
	})
}

// Phase 3.2 public identity/validation contracts (requirements 5.5–5.7, 6.1–6.4;
// design Deterministic Identity, D2, D5, D6, D14).

func TestSourceEventRef_LengthPrefixedKeyRejectsDelimiterAmbiguity(t *testing.T) {
	t.Parallel()
	base := customerIngressFact("req-sep", "fe-sep", 1)
	base.IdentityVersion = metering.IdentityVersionV1
	base.SourceEventKind = "ingress"
	base.SourceID = "src-a"

	a := base
	a.StreamID = "customer-request:a"
	a.SourceID = "b\x00c"

	b := base
	b.StreamID = "customer-request:a\x00b"
	b.SourceID = "c"

	if a.SourceEventKey() == b.SourceEventKey() {
		t.Fatalf("NUL-shifted lifecycle/source fields must not collide under canonical encoding: %q", a.SourceEventKey())
	}
}

func TestSourceEventKey_IncludesAllIdentityComponents(t *testing.T) {
	t.Parallel()
	base := customerIngressFact("req-comp", "fe-comp", 7)
	base.IdentityVersion = metering.IdentityVersionV1
	base.SourceRevision = 2
	base.SourceEventKind = "fe-ingress"
	base.SourceID = "src-comp"
	base.RecordedAt = time.Unix(100, 0).UTC()
	wantKey := base.SourceEventKey()
	if wantKey == "" {
		t.Fatal("SourceEventKey empty")
	}

	cases := []struct {
		name string
		mut  func(*metering.Fact)
	}{
		{"identity_version", func(f *metering.Fact) { f.IdentityVersion = 2 }},
		{"lifecycle_id_stream", func(f *metering.Fact) { f.StreamID = "customer-request:other" }},
		{"boundary", func(f *metering.Fact) { f.Boundary = metering.BoundaryFrontendEgress }},
		{"source_event_kind", func(f *metering.Fact) { f.SourceEventKind = "other-kind" }},
		{"source_id", func(f *metering.Fact) { f.SourceID = "other-src" }},
		{"source_revision", func(f *metering.Fact) { f.SourceRevision = 9 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := base
			tc.mut(&f)
			if f.SourceEventKey() == wantKey {
				t.Fatalf("%s must change SourceEventKey", tc.name)
			}
		})
	}

	samePayload := base
	samePayload.Sequence = 99
	samePayload.FactID = "other-fact-id"
	samePayload.RecordedAt = time.Unix(999, 0).UTC()
	samePayload.Quantities = []metering.Quantity{{
		Component: metering.ComponentInputToken,
		Unit:      metering.UnitToken,
		Value:     99,
		Present:   true,
	}}
	if samePayload.SourceEventKey() != wantKey {
		t.Fatalf("Sequence/FactID/RecordedAt/quantities must not affect SourceEventKey when SourceID set: %q vs %q",
			samePayload.SourceEventKey(), wantKey)
	}
}

func TestSourceEventKey_StableAcrossRetryClone(t *testing.T) {
	t.Parallel()
	a := customerIngressFact("req-stable", "fe-stable", 1)
	a.IdentityVersion = 0 // historical producer: V1 default
	a.SourceEventKind = ""
	a.SourceID = ""
	a.RecordedAt = time.Unix(1, 0).UTC()
	b := a
	b.RecordedAt = time.Unix(2, 0).UTC()
	if a.SourceEventKey() != b.SourceEventKey() {
		t.Fatalf("retry/restart must keep SourceEventKey stable: %q vs %q", a.SourceEventKey(), b.SourceEventKey())
	}
	if a.EffectiveIdentityVersion() != metering.IdentityVersionV1 {
		t.Fatalf("IdentityVersion 0 must default to V1, got %d", a.EffectiveIdentityVersion())
	}
	explicit := a
	explicit.IdentityVersion = metering.IdentityVersionV1
	if explicit.SourceEventKey() != a.SourceEventKey() {
		t.Fatalf("explicit V1 must match zero-default V1 key: %q vs %q", explicit.SourceEventKey(), a.SourceEventKey())
	}
}

func TestSourceEventRef_MatchesFactKey(t *testing.T) {
	t.Parallel()
	f := operatorEgressFact("att-ref", "be-ref", 3)
	f.IdentityVersion = metering.IdentityVersionV1
	f.SourceRevision = 4
	f.SourceEventKind = "be-egress"
	f.SourceID = "provider-evt-1"
	ref := f.SourceEventRef()
	if ref.LifecycleID != f.StreamID {
		t.Fatalf("LifecycleID=%q want StreamID %q", ref.LifecycleID, f.StreamID)
	}
	if ref.CanonicalKey() != f.SourceEventKey() {
		t.Fatalf("SourceEventRef.CanonicalKey=%q SourceEventKey=%q", ref.CanonicalKey(), f.SourceEventKey())
	}
}

func TestMoneyPresentRequiresCurrency(t *testing.T) {
	t.Parallel()
	f := operatorEgressFact("att-cur", "be-cur", 1)
	f.Money = &metering.MoneyObservation{NanoUnits: 10, Present: true, Source: metering.SourceProviderReported}
	err := f.Validate()
	if err == nil {
		t.Fatal("Present money without currency must fail (D5)")
	}
	if !errors.Is(err, metering.ErrInvalidFact) {
		t.Fatalf("want ErrInvalidFact, got %v", err)
	}
}

func TestAbsentQuantityForbidsNonZeroValue(t *testing.T) {
	t.Parallel()
	f := customerIngressFact("req-abs", "fe-abs", 1)
	f.Quantities = []metering.Quantity{{
		Component: metering.ComponentInputToken,
		Unit:      metering.UnitToken,
		Value:     -1,
		Present:   false,
	}}
	if err := f.Validate(); err == nil {
		t.Fatal("absent quantity must reject non-zero value (req 6.4 presence semantics)")
	}
}

func TestAbsentMoneyForbidsNonZeroNano(t *testing.T) {
	t.Parallel()
	f := operatorEgressFact("att-abs", "be-abs", 1)
	f.Money = &metering.MoneyObservation{NanoUnits: 5, Currency: "USD", Present: false}
	if err := f.Validate(); err == nil {
		t.Fatal("absent money must reject non-zero nano units")
	}
}

func TestIdentityFieldLengthBound(t *testing.T) {
	t.Parallel()
	f := customerIngressFact("req-len", "fe-len", 1)
	f.SourceID = strings.Repeat("x", metering.MaxSourceEventFieldLen+1)
	if err := f.Validate(); err == nil {
		t.Fatal("oversized SourceID must fail bounded identity validation")
	}
}

func TestRevisedIdentityDistinctFromBase(t *testing.T) {
	t.Parallel()
	base := customerIngressFact("req-rev", "fe-rev", 1)
	base.IdentityVersion = metering.IdentityVersionV1
	base.SourceID = "src"
	base.SourceEventKind = "k"
	rev := base
	rev.SourceRevision = 1
	if base.SourceEventKey() == rev.SourceEventKey() {
		t.Fatal("SourceRevision must distinguish revised identities (D6)")
	}
}

func TestOperatorAuxiliaryLifecycleAllowed(t *testing.T) {
	t.Parallel()
	f := operatorIngressFact("att-aux", "be-aux", 1)
	f.Lifecycle = metering.LifecycleAuxiliaryRequest
	f.StreamID = "auxiliary-request:aux-1"
	if err := f.Validate(); err != nil {
		t.Fatalf("operator+auxiliary_request must validate: %v", err)
	}
}

func TestSameFactReplay_TreatsZeroIdentityVersionAsV1(t *testing.T) {
	t.Parallel()
	a := customerIngressFact("req-v0", "fe-v0", 1)
	a.IdentityVersion = 0
	b := a
	b.IdentityVersion = metering.IdentityVersionV1
	if !metering.SameFactReplay(a, b) {
		t.Fatal("IdentityVersion 0 and V1 must SameFactReplay for historical producers")
	}
}

// Phase 3.2 fuzz seeds for identity encoding and presence validation.
// No generated corpora are committed.

func Fuzz_SourceEventKey_DelimiterSafety(f *testing.F) {
	f.Add("a", "b")
	f.Add("a\x00b", "c")
	f.Add("a", "b\x00c")
	f.Add("customer-request:x", "src")
	f.Fuzz(func(t *testing.T, lifecycle, sourceID string) {
		if len(lifecycle) > metering.MaxSourceEventFieldLen || len(sourceID) > metering.MaxSourceEventFieldLen {
			t.Skip()
		}
		left := customerIngressFact("req", "fe", 1)
		left.IdentityVersion = metering.IdentityVersionV1
		left.SourceEventKind = "k"
		left.StreamID = lifecycle
		left.SourceID = sourceID

		right := left
		right.StreamID = lifecycle + "\x00shift"
		right.SourceID = "tail"
		// Distinct structured fields must not produce identical keys under
		// adversarial delimiter content (when both validate length bounds).
		if left.StreamID != right.StreamID || left.SourceID != right.SourceID {
			if left.SourceEventKey() == right.SourceEventKey() && left.SourceEventKey() != "" {
				// Only fail when encodings collide despite different component tuples.
				refL := left.SourceEventRef()
				refR := right.SourceEventRef()
				if refL != refR {
					t.Fatalf("collision: lifecycle=%q source=%q key=%q", lifecycle, sourceID, left.SourceEventKey())
				}
			}
		}
	})
}

func Fuzz_MoneyPresentCurrency(f *testing.F) {
	f.Add(true, "", int64(1))
	f.Add(true, "USD", int64(1))
	f.Add(false, "USD", int64(0))
	f.Add(false, "", int64(5))
	f.Fuzz(func(t *testing.T, present bool, currency string, nano int64) {
		fact := operatorEgressFact("att-fuzz", "be-fuzz", 1)
		fact.Money = &metering.MoneyObservation{
			NanoUnits: nano,
			Currency:  currency,
			Present:   present,
			Source:    metering.SourceProviderReported,
		}
		err := fact.Validate()
		if present && nano >= 0 && currency == "" && err == nil {
			t.Fatal("present money without currency must fail")
		}
		if !present && nano != 0 && err == nil {
			t.Fatal("absent money with non-zero nano must fail")
		}
	})
}

func TestLegacySourceEventKeyLiteralZeroVersion(t *testing.T) {
	t.Parallel()
	f := customerIngressFact("req-leg", "fe-leg", 1)
	f.IdentityVersion = 0
	f.SourceEventKind = ""
	f.SourceID = ""
	legacy0 := f.LegacySourceEventKeyPhase31()
	wantPrefix := "0\x00"
	if len(legacy0) < 2 || legacy0[:2] != wantPrefix {
		t.Fatalf("phase31 legacy key must start with literal IdentityVersion 0, got %q", legacy0)
	}
	if legacy0 == f.SourceEventKey() {
		t.Fatal("legacy NUL key must differ from canonical length-prefixed key")
	}
	v1 := f
	v1.IdentityVersion = metering.IdentityVersionV1
	legacy1 := v1.LegacySourceEventKeyPhase31()
	keys := f.SourceEventLookupKeys()
	want := []string{f.SourceEventKey(), legacy0, legacy1, f.IdempotencyKey()}
	if len(keys) != len(want) {
		t.Fatalf("lookup keys want %#v, got %#v", want, keys)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("lookup key order wrong at %d: want %#v got %#v", i, want, keys)
		}
	}
}

func TestSourceEventLookupKeys_EffectiveV1IncludesBothLiteralNUL(t *testing.T) {
	t.Parallel()
	base := customerIngressFact("req-keys", "fe-keys", 1)
	base.SourceEventKind = "k"
	base.SourceID = "src"

	for _, raw := range []int{0, metering.IdentityVersionV1} {
		f := base
		f.IdentityVersion = raw
		keys := f.SourceEventLookupKeys()
		v0 := f
		v0.IdentityVersion = 0
		v1 := f
		v1.IdentityVersion = metering.IdentityVersionV1
		legacy0 := v0.LegacySourceEventKeyPhase31()
		legacy1 := v1.LegacySourceEventKeyPhase31()
		if !containsKey(keys, legacy0) || !containsKey(keys, legacy1) {
			t.Fatalf("raw IdentityVersion=%d must include literal-0 and literal-1 NUL keys: %#v", raw, keys)
		}
		if keys[0] != f.SourceEventKey() {
			t.Fatalf("canonical must be first for raw=%d", raw)
		}
		if keys[len(keys)-1] != f.IdempotencyKey() {
			t.Fatalf("IdempotencyKey must be last for raw=%d", raw)
		}
	}
}

func TestSourceEventLookupKeys_V2NoV0V1Alias(t *testing.T) {
	t.Parallel()
	f := customerIngressFact("req-v2", "fe-v2", 1)
	f.IdentityVersion = 2
	f.SourceEventKind = "k"
	f.SourceID = "src"
	keys := f.SourceEventLookupKeys()
	legacyOwn := f.LegacySourceEventKeyPhase31()
	v0 := f
	v0.IdentityVersion = 0
	v1 := f
	v1.IdentityVersion = metering.IdentityVersionV1
	legacy0 := v0.LegacySourceEventKeyPhase31()
	legacy1 := v1.LegacySourceEventKeyPhase31()
	want := []string{f.SourceEventKey(), legacyOwn, f.IdempotencyKey()}
	if len(keys) != len(want) {
		t.Fatalf("V2 keys want %#v got %#v", want, keys)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("V2 key order wrong: %#v", keys)
		}
	}
	if containsKey(keys, legacy0) || containsKey(keys, legacy1) {
		t.Fatalf("V2 must not include V0/V1 NUL aliases: %#v", keys)
	}
}

func containsKey(keys []string, want string) bool {
	return slices.Contains(keys, want)
}

func TestSameFactReplay_EffectiveKindAndSourceID(t *testing.T) {
	t.Parallel()
	a := customerIngressFact("req-eff", "fe-eff", 1)
	a.IdentityVersion = 0
	a.SourceEventKind = ""
	a.SourceID = ""
	b := a
	b.IdentityVersion = metering.IdentityVersionV1
	b.SourceEventKind = string(a.Kind)
	b.SourceID = a.FactID
	if !metering.SameFactReplay(a, b) {
		t.Fatal("empty SourceEventKind/SourceID and IdentityVersion 0 must SameFactReplay with explicit Kind/FactID/V1")
	}
}

func TestSourceRevision_NoFalseAliasWithLengthPrefix(t *testing.T) {
	t.Parallel()
	base := customerIngressFact("req-sr", "fe-sr", 1)
	base.IdentityVersion = metering.IdentityVersionV1
	base.SourceID = "src"
	base.SourceEventKind = "k"
	base.SourceRevision = 1
	other := base
	other.SourceRevision = 10
	if base.SourceEventKey() == other.SourceEventKey() {
		t.Fatal("SourceRevision 1 vs 10 must not alias under length-prefixed encoding")
	}
	zero := base
	zero.SourceRevision = 0
	omitted := base
	omitted.SourceRevision = 0
	if zero.SourceEventKey() != omitted.SourceEventKey() {
		t.Fatal("SourceRevision zero must be stable")
	}
	if zero.SourceEventKey() == base.SourceEventKey() {
		t.Fatal("SourceRevision 0 vs 1 must stay distinct")
	}
}
