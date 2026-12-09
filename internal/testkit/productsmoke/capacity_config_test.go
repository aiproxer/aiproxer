//go:build productsmoke

package productsmoke

import (
	"strings"
	"testing"
)

func TestCapacityPrefixConfigRenderedIdentity(t *testing.T) {
	render := sutRender{addr: "127.0.0.1:41001", loggingLevel: "error", maxRequestBodyBytes: 8192}
	baseline := render.render()
	if strings.Contains(baseline, "prefix_reuse") {
		t.Fatal("old baseline received unsupported prefix_reuse section")
	}
	base, err := CapacityConfigIdentity([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}
	if base.PrefixReuse != nil {
		t.Fatalf("baseline target evidence = %+v", base.PrefixReuse)
	}
	cfg, err := ParseCapacityPrefixReuse(`{"memory_budget_bytes":1048576,"max_entries":16,"idle_ttl":"1m"}`)
	if err != nil {
		t.Fatal(err)
	}
	render.prefixReuse = cfg
	candidate := render.render()
	if !strings.Contains(candidate, "  prefix_reuse:\n    memory_budget_bytes: 1048576\n    max_entries: 16\n    idle_ttl: \"1m\"\n") {
		t.Fatalf("requested typed target not rendered: %s", candidate)
	}
	actual, err := CapacityConfigIdentity([]byte(candidate))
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
		identity, err := CapacityConfigIdentity([]byte(changed.render()))
		if err != nil {
			t.Fatal(err)
		}
		if identity.NonTargetSHA256 == base.NonTargetSHA256 {
			t.Fatal("non-target setting was ignored")
		}
	}
	// Dynamic ports are the only existing address exception, on both identities.
	render.addr = "127.0.0.1:52001"
	ports, err := CapacityConfigIdentity([]byte(render.render()))
	if err != nil {
		t.Fatal(err)
	}
	if ports.SHA256 != actual.SHA256 || ports.NonTargetSHA256 != actual.NonTargetSHA256 {
		t.Fatal("ephemeral loopback port changed config identity")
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
		if _, err := CapacityConfigIdentity([]byte(raw)); err == nil {
			t.Fatalf("malformed rendered YAML accepted: %s", raw)
		}
	}
}
