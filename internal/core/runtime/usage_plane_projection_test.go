package runtime

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/plane"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// poisonValue fills every settable field reachable from v with a
// seed-derived sentinel so a projection that leaks a field — or silently
// drops one — is distinguishable from both the source and the zero value.
// Depth is bounded because canonical items can nest.
func poisonValue(v reflect.Value, seed string, depth int) {
	if depth > 4 || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(seed)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(seedHash(seed) + depth))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(seedHash(seed) + depth))
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 2, 2)
		for i := 0; i < s.Len(); i++ {
			poisonValue(s.Index(i), seed, depth+1)
		}
		v.Set(s)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		poisonValue(p.Elem(), seed, depth+1)
		v.Set(p)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanSet() {
				poisonValue(f, seed+"-"+v.Type().Field(i).Name, depth+1)
			}
		}
	default:
		// Interfaces, maps, funcs, and chans stay zero: neither the
		// projections under test nor new merge code may synthesize them.
	}
}

func seedHash(seed string) int {
	h := 0
	for _, r := range seed {
		h = h*31 + int(r)
	}
	if h < 0 {
		h = -h
	}
	return h%100003 + 1
}

func poisonedEvent(seed string) aipapi.Event {
	ev := aipapi.Event{}
	poisonValue(reflect.ValueOf(&ev).Elem(), seed, 0)
	return ev
}

func fieldValue(v reflect.Value) any {
	return v.Interface()
}

// TestClientVisibleProviderProjectionFieldClassification pins, field by
// field, which UsageAccountingMetadata fields the client-visible projection
// preserves, rewrites, or strips. Reflecting over the struct type means a
// newly added field fails here until it is classified.
func TestClientVisibleProviderProjectionFieldClassification(t *testing.T) {
	t.Parallel()

	rewritten := map[string]bool{"Plane": true}
	preserved := map[string]bool{
		"Source": true, "Authority": true,
		"InputTokensExcludeCacheRead": true, "InputTokensExcludeCacheWrite": true,
	}
	stripped := map[string]bool{
		"Tokenizer": true, "ProviderAccountKey": true, "ProviderRequestID": true,
		"ProviderChargeID": true, "ServiceContext": true, "DedupeKey": true,
	}
	metaType := reflect.TypeFor[aipapi.UsageAccountingMetadata]()
	for i := 0; i < metaType.NumField(); i++ {
		name := metaType.Field(i).Name
		if !rewritten[name] && !preserved[name] && !stripped[name] {
			t.Fatalf("UsageAccountingMetadata field %q is not classified for the client-visible projection", name)
		}
	}

	scopeType := reflect.TypeFor[aipapi.ScopedUsageDelta]()
	wantScopeFields := map[string]bool{
		"InputTokens": true, "OutputTokens": true, "CacheReadTokens": true,
		"CacheWriteTokens": true, "ReasoningTokens": true, "TotalTokens": true,
		"UsagePresence": true, "Accounting": true,
	}
	if scopeType.NumField() != len(wantScopeFields) {
		t.Fatalf("ScopedUsageDelta has %d fields, want classified %d", scopeType.NumField(), len(wantScopeFields))
	}
	for i := 0; i < scopeType.NumField(); i++ {
		if name := scopeType.Field(i).Name; !wantScopeFields[name] {
			t.Fatalf("ScopedUsageDelta field %q is not classified for the client-visible projection", name)
		}
	}

	providerAccounting := aipapi.UsageAccountingMetadata{
		Plane:                        aipapi.UsagePlaneProviderBillable,
		Source:                       aipapi.UsageSourceProviderReported,
		Authority:                    aipapi.UsageAuthorityAuthoritative,
		ProviderAccountKey:           "leak-account",
		ProviderRequestID:            "leak-request",
		ProviderChargeID:             "leak-charge",
		ServiceContext:               "leak-service",
		DedupeKey:                    "leak-dedupe",
		Tokenizer:                    aipapi.TokenizerRef{Type: "leak-type", ID: "leak-id", Version: "leak-version", Source: "leak-source", ModelUsed: "leak-model"},
		InputTokensExcludeCacheRead:  true,
		InputTokensExcludeCacheWrite: true,
	}
	scope := aipapi.ScopedUsageDelta{
		InputTokens: 1000, OutputTokens: 40, CacheReadTokens: 700, CacheWriteTokens: 11,
		ReasoningTokens: 30, TotalTokens: 1051,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, CacheReadTokens: true,
			CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
		},
		Accounting: providerAccounting,
	}
	authority := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		CostNanoUnits: 99, Currency: "USD", CostSource: "leak-source", CostPresent: true,
		RawUsageJSON: `{"leak":true}`,
		UsageScopes:  []aipapi.ScopedUsageDelta{scope},
	}

	out := clientVisibleProviderUsageEvent(authority)
	if len(out.UsageScopes) != 1 {
		t.Fatalf("client-visible scopes = %d, want 1 (%+v)", len(out.UsageScopes), out.UsageScopes)
	}
	gotScope := out.UsageScopes[0]
	if gotScope.InputTokens != scope.InputTokens || gotScope.OutputTokens != scope.OutputTokens ||
		gotScope.CacheReadTokens != scope.CacheReadTokens || gotScope.CacheWriteTokens != scope.CacheWriteTokens ||
		gotScope.ReasoningTokens != scope.ReasoningTokens || gotScope.TotalTokens != scope.TotalTokens ||
		gotScope.UsagePresence != scope.UsagePresence {
		t.Fatalf("client-visible scope counters/presence = %+v, want %+v", gotScope, scope)
	}
	gotMeta := reflect.ValueOf(gotScope.Accounting)
	wantMeta := reflect.ValueOf(providerAccounting)
	for i := 0; i < metaType.NumField(); i++ {
		name := metaType.Field(i).Name
		got, want := fieldValue(gotMeta.Field(i)), fieldValue(wantMeta.Field(i))
		switch {
		case rewritten[name]:
			if gotScope.Accounting.Plane != aipapi.UsagePlaneClientVisible {
				t.Fatalf("client-visible Plane = %q, want %q", gotScope.Accounting.Plane, aipapi.UsagePlaneClientVisible)
			}
		case preserved[name]:
			if !reflect.DeepEqual(got, want) {
				t.Errorf("preserved accounting field %s = %v, want %v", name, got, want)
			}
		case stripped[name]:
			if !gotMeta.Field(i).IsZero() {
				t.Errorf("stripped accounting field %s = %v, want zero", name, got)
			}
		}
	}
	if out.Kind != aipapi.EventUsageDelta || out.CostNanoUnits != 0 || out.Currency != "" ||
		out.CostSource != "" || out.CostPresent || out.RawUsageJSON != "" {
		t.Fatalf("client-visible envelope leaked cost/raw usage: %+v", out)
	}
	if out.Accounting != gotScope.Accounting {
		t.Fatalf("client-visible top-level accounting = %+v, want scope accounting %+v", out.Accounting, gotScope.Accounting)
	}
}

// TestCustomerPlaneUsageEventStripsEventEnvelope pins that the customer-plane
// projection rebuilds a fresh event: no envelope field from the source event
// (cost, raw usage, delta, tool identity, warnings, errors, finish metadata,
// assistant refs, pointers, or opaque bytes) may survive.
func TestCustomerPlaneUsageEventStripsEventEnvelope(t *testing.T) {
	t.Parallel()

	localScope := aipapi.ScopedUsageDelta{
		InputTokens: 2, OutputTokens: 8, CacheReadTokens: 3, CacheWriteTokens: 4,
		ReasoningTokens: 5, TotalTokens: 22,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneClientVisible,
			Source:    aipapi.UsageSourceLocalEstimator,
			Authority: aipapi.UsageAuthorityEstimated,
			Tokenizer: aipapi.TokenizerRef{Type: "local", ID: "tok-local"},
		},
	}
	ev := poisonedEvent("leak")
	ev.Kind = aipapi.EventUsageDelta
	ev.UsageScopes = []aipapi.ScopedUsageDelta{localScope}

	out := plane.CustomerPlaneUsageEvent(ev)
	allowed := map[string]bool{
		"Kind": true, "InputTokens": true, "OutputTokens": true, "CacheReadTokens": true,
		"CacheWriteTokens": true, "ReasoningTokens": true, "TotalTokens": true,
		"UsagePresence": true, "Accounting": true, "UsageScopes": true,
	}
	outValue := reflect.ValueOf(out)
	eventType := reflect.TypeFor[aipapi.Event]()
	for i := 0; i < eventType.NumField(); i++ {
		name := eventType.Field(i).Name
		if allowed[name] {
			continue
		}
		if f := outValue.Field(i); !f.IsZero() {
			t.Errorf("customer-plane event leaked envelope field %s = %v", name, fieldValue(f))
		}
	}
	if out.Kind != aipapi.EventUsageDelta || out.InputTokens != 2 || out.OutputTokens != 8 ||
		out.CacheReadTokens != 3 || out.CacheWriteTokens != 4 || out.ReasoningTokens != 5 ||
		out.TotalTokens != 22 || out.UsagePresence != localScope.UsagePresence ||
		out.Accounting != localScope.Accounting || len(out.UsageScopes) != 1 ||
		out.UsageScopes[0] != localScope {
		t.Fatalf("customer-plane projection = %+v, want scope-derived locals only", out)
	}

	providerOnly := poisonedEvent("leak-provider")
	providerOnly.Kind = aipapi.EventUsageDelta
	providerScope := localScope
	providerScope.Accounting.Plane = aipapi.UsagePlaneProviderBillable
	providerOnly.UsageScopes = []aipapi.ScopedUsageDelta{providerScope}
	if got := plane.CustomerPlaneUsageEvent(providerOnly); !reflect.ValueOf(got).IsZero() {
		t.Fatalf("customer-plane projection of provider-only usage = %+v, want zero event", got)
	}
}

// TestMergeProviderUsageSnapshotFieldClassification pins which fields a
// later cumulative provider snapshot overwrites on the previous snapshot and
// which it retains. Reflecting over Event and UsageAccountingMetadata means
// a newly added field fails here until its merge behavior is classified —
// including the cache-inclusion flags, which snapshots retain from the
// previous revision.
func TestMergeProviderUsageSnapshotFieldClassification(t *testing.T) {
	t.Parallel()

	nextWins := map[string]bool{
		"InputTokens": true, "OutputTokens": true, "CacheReadTokens": true,
		"CacheWriteTokens": true, "ReasoningTokens": true, "TotalTokens": true,
		"UsagePresence": true, "CostNanoUnits": true, "Currency": true,
		"CostSource": true, "CostPresent": true, "RawUsageJSON": true,
	}
	accountingNextWins := map[string]bool{
		"ProviderAccountKey": true, "ProviderRequestID": true, "ProviderChargeID": true,
		"ServiceContext": true, "Tokenizer": true,
	}
	accountingPrevRetained := map[string]bool{
		"Plane": true, "Source": true, "Authority": true, "DedupeKey": true,
		"InputTokensExcludeCacheRead": true, "InputTokensExcludeCacheWrite": true,
	}
	metaType := reflect.TypeFor[aipapi.UsageAccountingMetadata]()
	for i := 0; i < metaType.NumField(); i++ {
		name := metaType.Field(i).Name
		if !accountingNextWins[name] && !accountingPrevRetained[name] {
			t.Fatalf("UsageAccountingMetadata field %q is not classified for snapshot merge", name)
		}
	}

	prev := poisonedEvent("prev")
	next := poisonedEvent("next")
	merged := mergeProviderUsageSnapshot(prev, next)

	prevValue, nextValue, mergedValue := reflect.ValueOf(prev), reflect.ValueOf(next), reflect.ValueOf(merged)
	eventType := reflect.TypeFor[aipapi.Event]()
	for i := 0; i < eventType.NumField(); i++ {
		name := eventType.Field(i).Name
		got := fieldValue(mergedValue.Field(i))
		if name == "Accounting" {
			gotMeta := mergedValue.Field(i)
			wantMeta := prevValue.Field(i)
			for j := 0; j < metaType.NumField(); j++ {
				subName := metaType.Field(j).Name
				wantSource := wantMeta.Field(j)
				if accountingNextWins[subName] {
					wantSource = nextValue.Field(i).Field(j)
				}
				if !reflect.DeepEqual(fieldValue(gotMeta.Field(j)), fieldValue(wantSource)) {
					t.Errorf("merged snapshot accounting.%s = %v, want %v", subName, fieldValue(gotMeta.Field(j)), fieldValue(wantSource))
				}
			}
			continue
		}
		wantSource := prevValue.Field(i)
		if nextWins[name] {
			wantSource = nextValue.Field(i)
		}
		if !reflect.DeepEqual(got, fieldValue(wantSource)) {
			t.Errorf("merged snapshot field %s = %v, want %v", name, got, fieldValue(wantSource))
		}
	}

	// A snapshot carrying no present fields retains the previous revision
	// wholesale.
	if retained := mergeProviderUsageSnapshot(prev, aipapi.Event{}); !reflect.DeepEqual(retained, prev) {
		t.Fatalf("merge with empty snapshot = %+v, want previous retained %+v", retained, prev)
	}
}

func compositionProviderAuthority() aipapi.Event {
	accounting := aipapi.UsageAccountingMetadata{
		Plane:                       aipapi.UsagePlaneProviderBillable,
		Source:                      aipapi.UsageSourceProviderReported,
		Authority:                   aipapi.UsageAuthorityAuthoritative,
		InputTokensExcludeCacheRead: true,
	}
	presence := aipapi.UsagePresence{
		InputTokens: true, OutputTokens: true, CacheReadTokens: true,
		CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
	}
	scope := aipapi.ScopedUsageDelta{
		InputTokens: 1000, OutputTokens: 40, CacheReadTokens: 700, CacheWriteTokens: 11,
		ReasoningTokens: 30, TotalTokens: 1051,
		UsagePresence: presence, Accounting: accounting,
	}
	return aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: scope.InputTokens, OutputTokens: scope.OutputTokens,
		CacheReadTokens: scope.CacheReadTokens, CacheWriteTokens: scope.CacheWriteTokens,
		ReasoningTokens: scope.ReasoningTokens, TotalTokens: scope.TotalTokens,
		UsagePresence: presence, Accounting: accounting,
		UsageScopes: []aipapi.ScopedUsageDelta{scope},
	}
}

func poisonedProviderAuthority() aipapi.Event {
	ev := poisonedEvent("composition-authority")
	accounting := aipapi.UsageAccountingMetadata{
		Plane:                       aipapi.UsagePlaneProviderBillable,
		Source:                      aipapi.UsageSourceProviderReported,
		Authority:                   aipapi.UsageAuthorityAuthoritative,
		InputTokensExcludeCacheRead: true,
	}
	ev.Kind = aipapi.EventUsageDelta
	ev.Accounting = accounting
	for i := range ev.UsageScopes {
		ev.UsageScopes[i].Accounting = accounting
	}
	return ev
}

// TestCustomerPlaneUsageEventRejectsClientVisibleProviderProjection pins the
// relabeling class: clientVisibleProviderUsageEvent rewrites the plane to
// client-visible while preserving provider-reported/authoritative accounting,
// so the customer plane must reject the scope on source (provider-reported at
// any authority), not plane.
func TestCustomerPlaneUsageEventRejectsClientVisibleProviderProjection(t *testing.T) {
	t.Parallel()

	authority := poisonedProviderAuthority()
	clientVisible := clientVisibleProviderUsageEvent(authority)
	if len(clientVisible.UsageScopes) != len(authority.UsageScopes) || len(clientVisible.UsageScopes) == 0 {
		t.Fatalf("precondition: client-visible scopes = %d, want %d", len(clientVisible.UsageScopes), len(authority.UsageScopes))
	}
	for _, scope := range clientVisible.UsageScopes {
		if scope.Accounting.Plane != aipapi.UsagePlaneClientVisible ||
			scope.Accounting.Source != aipapi.UsageSourceProviderReported ||
			scope.Accounting.Authority != aipapi.UsageAuthorityAuthoritative {
			t.Fatalf("precondition: relabeled scope accounting = %+v, want client-visible/provider-reported/authoritative", scope.Accounting)
		}
	}
	if got := plane.CustomerPlaneUsageEvent(clientVisible); !reflect.ValueOf(got).IsZero() {
		t.Fatalf("customer plane of client-visible provider projection = %+v, want zero Event", got)
	}
}

// TestClientVisibleProviderProjectionAccumulateUsageCountedOnce pins that a
// provider delta and its client-visible projection contribute the provider
// counters exactly once, in either order. The customer-plane composition
// is the zero Event, pinned by
// TestCustomerPlaneUsageEventRejectsClientVisibleProviderProjection.
func TestClientVisibleProviderProjectionAccumulateUsageCountedOnce(t *testing.T) {
	t.Parallel()

	orders := []struct {
		name          string
		providerFirst bool
	}{
		{"provider first", true},
		{"projected first", false},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			provider := compositionProviderAuthority()
			projected := clientVisibleProviderUsageEvent(compositionProviderAuthority())
			var col aipapi.Collected
			if order.providerFirst {
				col.AccumulateUsage(provider)
				col.AccumulateUsage(projected)
			} else {
				col.AccumulateUsage(projected)
				col.AccumulateUsage(provider)
			}
			if col.InputTokens != 1000 || col.OutputTokens != 40 || col.CacheReadTokens != 700 ||
				col.CacheWriteTokens != 11 || col.ReasoningTokens != 30 || col.TotalTokens != 1051 {
				t.Fatalf("accumulated usage = %+v, want provider counters exactly once", col)
			}
			if got := col.UncachedInputTokens(); got != 1000 {
				t.Fatalf("uncached input = %d, want 1000 (cache exclusion counted once)", got)
			}
		})
	}
}
