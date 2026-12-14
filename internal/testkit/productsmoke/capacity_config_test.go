//go:build productsmoke

package productsmoke

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

func TestCapacityPrefixConfigRenderedIdentity(t *testing.T) {
	render := sutRender{addr: "127.0.0.1:41001", loggingLevel: "error", maxRequestBodyBytes: 8192}
	baseline := render.render()
	if strings.Contains(baseline, "prefix_reuse") {
		t.Fatal("old baseline received unsupported prefix_reuse section")
	}
	base, err := capacity.CapacityConfigIdentity([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}
	if base.PrefixReuse != nil {
		t.Fatalf("baseline target evidence = %+v", base.PrefixReuse)
	}
	cfg, err := capacity.ParseCapacityPrefixReuse(`{"memory_budget_bytes":1048576,"max_entries":16,"idle_ttl":"1m"}`)
	if err != nil {
		t.Fatal(err)
	}
	render.prefixReuse = cfg
	candidate := render.render()
	if !strings.Contains(candidate, "  prefix_reuse:\n    memory_budget_bytes: 1048576\n    max_entries: 16\n    idle_ttl: \"1m\"\n") {
		t.Fatalf("requested typed target not rendered: %s", candidate)
	}
	actual, err := capacity.CapacityConfigIdentity([]byte(candidate))
	if err != nil {
		t.Fatal(err)
	}
	if actual.PrefixReuse == nil || actual.PrefixReuse.MemoryBudgetBytes != 1048576 || actual.PrefixReuse.MaxEntries != 16 || actual.PrefixReuse.IdleTTL != "1m" || actual.SHA256 == base.SHA256 || actual.NonTargetSHA256 != base.NonTargetSHA256 {
		t.Fatalf("incorrect actual config identity: base=%+v candidate=%+v", base, actual)
	}
	for _, mutate := range []func(*sutRender){
		func(r *sutRender) { r.loggingLevel = "debug" },
		func(r *sutRender) { r.addr = "192.0.2.1:41001" },
		func(r *sutRender) { r.maxRequestBodyBytes = 8193 },
	} {
		changed := render
		mutate(&changed)
		identity, err := capacity.CapacityConfigIdentity([]byte(changed.render()))
		if err != nil {
			t.Fatal(err)
		}
		if identity.NonTargetSHA256 == base.NonTargetSHA256 {
			t.Fatal("non-target setting was ignored")
		}
	}
	// Dynamic ports are the only existing address exception, on both identities.
	render.addr = "127.0.0.1:52001"
	ports, err := capacity.CapacityConfigIdentity([]byte(render.render()))
	if err != nil {
		t.Fatal(err)
	}
	if ports.SHA256 != actual.SHA256 || ports.NonTargetSHA256 != actual.NonTargetSHA256 {
		t.Fatal("ephemeral loopback port changed config identity")
	}
}

func TestCapacityPrefixConfigRetainedDeltaIdentity(t *testing.T) {
	cfg, err := capacity.ParseCapacityPrefixReuse(`{"memory_budget_bytes":1048576,"max_entries":16,"idle_ttl":"1m","retained_budget_bytes":2097152}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RetainedBudgetBytes == nil || *cfg.RetainedBudgetBytes != 2097152 {
		t.Fatalf("retained budget = %v, want 2097152", cfg.RetainedBudgetBytes)
	}
	for raw := range map[string]bool{
		`{"memory_budget_bytes":1048576,"max_entries":16,"idle_ttl":"1m","retained_budget_bytes":-1}`:  true,
		`{"memory_budget_bytes":1048576,"max_entries":16,"idle_ttl":"1m","retained_budget_bytes":1.5}`: true,
	} {
		if _, err := capacity.ParseCapacityPrefixReuse(raw); err == nil {
			t.Fatalf("invalid retained declaration accepted: %s", raw)
		}
	}

	render := sutRender{addr: "127.0.0.1:41001", loggingLevel: "error", maxRequestBodyBytes: 8192}
	zero := int64(0)
	base := *cfg
	base.RetainedBudgetBytes = &zero
	render.prefixReuse = &base
	baseID, err := capacity.CapacityConfigIdentity([]byte(render.render()))
	if err != nil {
		t.Fatal(err)
	}
	if baseID.RetainedBudgetBytes == nil || *baseID.RetainedBudgetBytes != 0 {
		t.Fatalf("baseline retained evidence = %v, want explicit 0", baseID.RetainedBudgetBytes)
	}
	render.prefixReuse = cfg
	if !strings.Contains(render.render(), "retained_budget_bytes: 2097152") {
		t.Fatalf("retained budget not rendered: %s", render.render())
	}
	candID, err := capacity.CapacityConfigIdentity([]byte(render.render()))
	if err != nil {
		t.Fatal(err)
	}
	if candID.RetainedBudgetBytes == nil || *candID.RetainedBudgetBytes != 2097152 {
		t.Fatalf("candidate retained evidence = %v", candID.RetainedBudgetBytes)
	}
	// Only the retained field may differ between the two identities.
	if baseID.NonRetainedSHA256 == "" || baseID.NonRetainedSHA256 != candID.NonRetainedSHA256 {
		t.Fatalf("non-retained identity differs: base=%q cand=%q", baseID.NonRetainedSHA256, candID.NonRetainedSHA256)
	}
	if baseID.SHA256 == candID.SHA256 {
		t.Fatal("full identities must differ when retained budget differs")
	}
	// Changing a non-retained field must change the non-retained identity.
	changed := *cfg
	changed.MemoryBudgetBytes++
	render.prefixReuse = &changed
	changedID, err := capacity.CapacityConfigIdentity([]byte(render.render()))
	if err != nil {
		t.Fatal(err)
	}
	if changedID.NonRetainedSHA256 == candID.NonRetainedSHA256 {
		t.Fatal("non-retained identity ignored a memory_budget_bytes change")
	}
}

func TestCapacityConfigRejectsMalformedRenderedTarget(t *testing.T) {
	const target = "server:\n  prefix_reuse:\n    memory_budget_bytes: 1048576\n    max_entries: 16\n    idle_ttl: 1m\n"
	for _, raw := range []string{
		"server: [",
		target + "---\nserver: {}\n",
		strings.Replace(target, "    max_entries: 16", "    max_entries: 16\n    max_entries: 17", 1),
		strings.Replace(target, "    max_entries: 16", "    max_entries: 16\n    unknown: true", 1),
		strings.Replace(target, "max_entries: 16", "max_entries: 16.0", 1),
		strings.Replace(target, "idle_ttl: 1m", "idle_ttl: 0s", 1),
	} {
		if _, err := capacity.CapacityConfigIdentity([]byte(raw)); err == nil {
			t.Fatalf("malformed rendered YAML accepted: %s", raw)
		}
	}
}
