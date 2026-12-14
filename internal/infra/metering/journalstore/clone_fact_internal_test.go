package journalstore

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func cloneTestFact() metering.Fact {
	return metering.Fact{
		FactID:          "fact-1",
		StreamID:        "stream-1",
		Sequence:        3,
		IdentityVersion: 2,
		SourceRevision:  7,
		SourceEventKind: "kind-1",
		SourceID:        "src-1",
		Kind:            metering.FactKindDelta,
		Perspective:     metering.PerspectiveCustomer,
		Boundary:        metering.BoundaryFrontendIngress,
		Lifecycle:       metering.LifecycleLogicalRequest,
		Correlation:     metering.Correlation{RequestID: "req-1", ALegID: "a-leg-1", BLegID: "b-leg-1", AttemptID: "attempt-1", TraceID: "trace-1", SessionID: "session-1"},
		FrontendID:      "front-1",
		BackendID:       "back-1",
		Model:           "model-1",
		AttemptOutcome:  metering.AttemptOutcomeWinner,
		Surfaced:        metering.SurfacedYes,
		Quantities:      []metering.Quantity{{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 10, Present: true, Schema: "schema-1"}},
		Money:           &metering.MoneyObservation{NanoUnits: 42, Currency: "USD", Present: true, Source: metering.SourceProviderReported},
		Source:          metering.SourceObserved,
		Authority:       metering.AuthorityAuthoritative,
		Presence:        metering.PresencePresent,
		Supersedes:      []string{"fact-0"},
		PolicyVersion:   metering.VersionRef{ID: "rule-1", Version: "v1", EffectiveAt: 111, FetchedAt: 222},
		RecordedAt:      time.Unix(1_700_000_000, 123).UTC(),
		Scope: scope.PrincipalScopeView{
			SubjectKind:    scope.SubjectHuman,
			PrincipalID:    scope.Known("p1"),
			DisplayName:    scope.Known("display-1"),
			AuthMethod:     scope.Known("auth-1"),
			CredentialID:   scope.Known("cred-1"),
			Roles:          []string{"reader"},
			SafeClaims:     map[string]string{"tier": "gold"},
			TenantID:       scope.Known("tenant-1"),
			OrganizationID: scope.Known("org-1"),
			WorkspaceID:    scope.Known("ws-1"),
			ProjectID:      scope.Known("proj-1"),
			DepartmentID:   scope.Known("dept-1"),
			CostCenterID:   scope.Known("cc-1"),
			PolicyLabels:   map[string]string{"region": "eu"},
			Origin:         scope.OriginClient,
			ParentTraceID:  scope.Known("parent-trace-1"),
		},
	}
}

func TestCloneFactEqualAndIndependent(t *testing.T) {
	t.Parallel()
	original := cloneTestFact()
	cloned := cloneFact(original)
	if !metering.SameFactReplay(original, cloned) {
		t.Fatalf("clone does not replay-equal original:\noriginal: %+v\nclone:    %+v", original, cloned)
	}
	if cloned.FactID != original.FactID || cloned.StreamID != original.StreamID ||
		cloned.Sequence != original.Sequence || cloned.Correlation != original.Correlation ||
		cloned.PolicyVersion != original.PolicyVersion || !cloned.RecordedAt.Equal(original.RecordedAt) ||
		cloned.Scope.PrincipalID != original.Scope.PrincipalID {
		t.Fatalf("clone scalar fields differ:\noriginal: %+v\nclone:    %+v", original, cloned)
	}
	if cloned.Money == nil || *cloned.Money != *original.Money {
		t.Fatalf("clone money = %+v, want %+v", cloned.Money, original.Money)
	}

	cloned.Quantities[0].Value = 999
	cloned.Supersedes[0] = "mutated"
	cloned.Scope.Roles[0] = "mutated"
	cloned.Scope.SafeClaims["tier"] = "mutated"
	cloned.Scope.SafeClaims["extra"] = "mutated"
	cloned.Scope.PolicyLabels["region"] = "mutated"
	cloned.Money.NanoUnits = 999
	cloned.Scope.PrincipalID.Value = "mutated"

	if original.Quantities[0].Value != 10 {
		t.Fatalf("original quantity mutated through clone: %+v", original.Quantities[0])
	}
	if original.Supersedes[0] != "fact-0" {
		t.Fatalf("original supersedes mutated through clone: %v", original.Supersedes)
	}
	if original.Scope.Roles[0] != "reader" || original.Scope.SafeClaims["tier"] != "gold" ||
		len(original.Scope.SafeClaims) != 1 || original.Scope.PolicyLabels["region"] != "eu" {
		t.Fatalf("original scope mutated through clone: %+v", original.Scope)
	}
	if original.Money.NanoUnits != 42 || original.Scope.PrincipalID.Value != "p1" {
		t.Fatalf("original money/principal mutated through clone: %+v %q", original.Money, original.Scope.PrincipalID.Value)
	}
}

func TestCloneFactNormalizesLikeJSONRoundTrip(t *testing.T) {
	t.Parallel()
	f := cloneTestFact()
	f.Quantities = []metering.Quantity{}
	f.Supersedes = []string{}
	f.Scope.Roles = []string{}
	f.Scope.SafeClaims = map[string]string{}
	f.Scope.PolicyLabels = map[string]string{"bad-\xff": "eu"}
	f.FactID = "fact-\xff\xff"

	cloned := cloneFact(f)
	if cloned.Quantities != nil || cloned.Supersedes != nil {
		t.Fatalf("empty collections must normalize to nil like JSON omitempty: %+v", cloned)
	}
	if cloned.FactID != "fact-\uFFFD\uFFFD" {
		t.Fatalf("FactID = %q, want U+FFFD per invalid byte", cloned.FactID)
	}
	// Scope kept the former verbatim Scope.Clone() semantics: empty but
	// non-nil collections and invalid-UTF8 map keys are preserved.
	if cloned.Scope.Roles == nil || cloned.Scope.SafeClaims == nil {
		t.Fatalf("scope empty collections must be preserved like Scope.Clone: %+v", cloned.Scope)
	}
	if _, ok := cloned.Scope.PolicyLabels["bad-\xff"]; !ok {
		t.Fatalf("scope map key must be preserved like Scope.Clone: %q", cloned.Scope.PolicyLabels)
	}
}

// TestCloneTestFactPopulatesEveryField pins that the parity fixture
// populates every leaf field of metering.Fact (including nested Scope,
// Correlation, Quantity, Money, and PolicyVersion values): a zero field
// is a field neither the equality tests nor the JSON round-trip oracle
// can catch cloneFact mishandling, and a field added to Fact later
// fails here until the fixture and cloneFact both cover it.
func TestCloneTestFactPopulatesEveryField(t *testing.T) {
	t.Parallel()
	assertFactLeafPopulated(t, "Fact", reflect.ValueOf(cloneTestFact()))
}

func assertFactLeafPopulated(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	if v.Type() == reflect.TypeFor[time.Time]() {
		if v.IsZero() {
			t.Fatalf("%s: zero time in clone fixture", path)
		}
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if !field.CanInterface() {
				continue
			}
			assertFactLeafPopulated(t, path+"."+v.Type().Field(i).Name, field)
		}
	case reflect.Slice, reflect.Map:
		if v.IsNil() || v.Len() == 0 {
			t.Fatalf("%s: empty reference field in clone fixture", path)
		}
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Struct {
			assertFactLeafPopulated(t, path+"[0]", v.Index(0))
		}
	case reflect.Pointer:
		if v.IsNil() {
			t.Fatalf("%s: nil pointer field in clone fixture", path)
		}
		assertFactLeafPopulated(t, path, v.Elem())
	default:
		if v.IsZero() {
			t.Fatalf("%s: zero leaf field in clone fixture", path)
		}
	}
}

// TestCloneFactIndependentForEveryReferenceField pins that cloneFact
// deep-copies every reference field reachable from Fact: the walker
// fails on any slice, map, or pointer the clone shares with the
// original, so a reference field added to Fact (or a nested struct)
// later cannot silently alias through the out := f shallow copy.
func TestCloneFactIndependentForEveryReferenceField(t *testing.T) {
	t.Parallel()
	original := cloneTestFact()
	clone := cloneFact(original)
	assertFactReferenceIndependent(t, "Fact", reflect.ValueOf(original), reflect.ValueOf(clone))
}

func assertFactReferenceIndependent(t *testing.T, path string, orig, clone reflect.Value) {
	t.Helper()
	if orig.Type() == reflect.TypeFor[time.Time]() {
		return
	}
	switch orig.Kind() {
	case reflect.Struct:
		for i := 0; i < orig.NumField(); i++ {
			of, cf := orig.Field(i), clone.Field(i)
			if !of.CanInterface() {
				continue
			}
			assertFactReferenceIndependent(t, path+"."+orig.Type().Field(i).Name, of, cf)
		}
	case reflect.Slice:
		if orig.Len() > 0 && orig.Pointer() == clone.Pointer() {
			t.Fatalf("%s: clone shares slice backing with original", path)
		}
		if orig.Len() > 0 && clone.Len() > 0 && orig.Type().Elem().Kind() == reflect.Struct {
			assertFactReferenceIndependent(t, path+"[0]", orig.Index(0), clone.Index(0))
		}
	case reflect.Map:
		if !orig.IsNil() && orig.Pointer() == clone.Pointer() {
			t.Fatalf("%s: clone shares map with original", path)
		}
	case reflect.Pointer:
		if orig.IsNil() {
			return
		}
		if orig.Pointer() == clone.Pointer() {
			t.Fatalf("%s: clone shares pointee with original", path)
		}
		assertFactReferenceIndependent(t, path, orig.Elem(), clone.Elem())
	}
}

// TestCloneFactMatchesJSONRoundTrip pins that the hand-written clone is
// wire-equal to the former JSON marshal/unmarshal clone for a fact with
// every field populated. The former clone overwrote Scope with a verbatim
// Scope.Clone() after the round-trip, so the oracle does the same.
func TestCloneFactMatchesJSONRoundTrip(t *testing.T) {
	t.Parallel()
	f := cloneTestFact()
	raw, err := jsoncodec.Marshal(f)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	var want metering.Fact
	if err := jsoncodec.Unmarshal(raw, &want); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	want.Scope = f.Scope.Clone()
	gotRaw, err := jsoncodec.Marshal(cloneFact(f))
	if err != nil {
		t.Fatalf("marshal clone: %v", err)
	}
	wantRaw, err := jsoncodec.Marshal(want)
	if err != nil {
		t.Fatalf("marshal round-trip: %v", err)
	}
	if !bytes.Equal(gotRaw, wantRaw) {
		t.Fatalf("cloneFact wire form differs from JSON round-trip:\n got: %s\nwant: %s", gotRaw, wantRaw)
	}
}
