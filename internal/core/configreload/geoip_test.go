package configreload

import (
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"gopkg.in/yaml.v3"
)

func TestClassifyGeoIPPolicyFieldsReloadable(t *testing.T) {
	t.Parallel()

	active := &config.Config{}
	candidate := &config.Config{}
	candidate.Access.GeoIP.Enabled = true
	candidate.Access.GeoIP.Order = "deny_allow"
	candidate.Access.GeoIP.Deny.Countries = []string{"RU"}
	candidate.Access.GeoIP.ClientIP.Source = "direct"

	changes, err := Classify(active, candidate)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	want := map[string]bool{
		"access.geoip.enabled":          false,
		"access.geoip.order":            false,
		"access.geoip.deny.countries":   false,
		"access.geoip.client_ip.source": false,
	}
	for _, change := range changes {
		if change.Disposition != ChangeReloadable {
			t.Fatalf("change %q disposition = %q, want reloadable", change.Path, change.Disposition)
		}
		if _, ok := want[change.Path]; ok {
			want[change.Path] = true
		}
	}
	for path, seen := range want {
		if !seen {
			t.Errorf("missing reloadable change %q (changes=%+v)", path, changes)
		}
	}
}

func TestClassifyHostAdmissionPinsClientIPTrust(t *testing.T) {
	var raw yaml.Node
	if err := yaml.Unmarshal([]byte("enabled: true\nmax_connections: 8"), &raw); err != nil {
		t.Fatal(err)
	}
	active := &config.Config{HostAdmission: *raw.Content[0]}
	active.Access.GeoIP.ClientIP.Source = "forwarded"
	active.Access.GeoIP.ClientIP.TrustedProxies = []string{"10.0.0.0/8"}
	candidate := *active
	candidate.Access.GeoIP.ClientIP.Source = "x_forwarded_for"
	candidate.Access.GeoIP.ClientIP.TrustedProxies = []string{"192.0.2.0/24"}
	_, err := Classify(active, &candidate)
	restart, ok := err.(*RestartRequiredError)
	if !ok || !slices.Contains(restart.RestartRequiredFields, "access.geoip.client_ip.source") || !slices.Contains(restart.RestartRequiredFields, "access.geoip.client_ip.trusted_proxies") {
		t.Fatalf("trust change=%v", err)
	}
	candidate = *active
	candidate.Access.GeoIP.Deny.Countries = []string{"RU"}
	changes, err := Classify(active, &candidate)
	if err != nil || len(changes) != 1 || changes[0].Path != "access.geoip.deny.countries" {
		t.Fatalf("unrelated GeoIP policy changes=%v err=%v", changes, err)
	}
}

func TestClassifyLivePolicy(t *testing.T) {
	load := func(raw string) *config.Config {
		t.Helper()
		eff, err := config.LoadEffective(t.Context(), []byte(raw), config.LoadEffectiveOptions{Capabilities: config.CapabilitySet{"live-limits": true}})
		if err != nil {
			t.Fatal(err)
		}
		return eff.Config
	}
	a := load("enterprise_limits: {policy: {}}")
	b := load("enterprise_limits: {policy: {edge: {max_connections: 2}}}")
	changes, err := Classify(a, b)
	if err != nil || len(changes) != 1 || changes[0].Path != "enterprise_limits" || changes[0].Disposition != ChangeReloadable {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
	b.Access.GeoIP.ClientIP.Source = "forwarded"
	if _, err := Classify(a, b); err == nil {
		t.Fatal("armed trust change accepted")
	}
	if _, err := Classify(a, load("{}")); err == nil {
		t.Fatal("disarmed policy accepted")
	}
}

func TestClassifyGeoIPDatabaseFieldsRestartRequired(t *testing.T) {
	t.Parallel()

	active := &config.Config{}
	candidate := &config.Config{}
	candidate.Access.GeoIP.Database.Source = "managed"
	candidate.Access.GeoIP.Database.Directory = "/var/lib/aip/geoip"
	candidate.Access.GeoIP.Database.Update.Interval = "24h"

	_, err := Classify(active, candidate)
	if err == nil {
		t.Fatal("Classify succeeded, want restart-required error")
	}
	restart, ok := err.(*RestartRequiredError)
	if !ok {
		t.Fatalf("error type = %T, want *RestartRequiredError", err)
	}
	for _, path := range []string{
		"access.geoip.database.source",
		"access.geoip.database.directory",
		"access.geoip.database.update.interval",
	} {
		if !slices.Contains(restart.RestartRequiredFields, path) {
			t.Errorf("restart fields %v missing %q", restart.RestartRequiredFields, path)
		}
	}
}
