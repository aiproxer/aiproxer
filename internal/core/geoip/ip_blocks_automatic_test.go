package geoip

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

func installAutomaticIPBlocks(t *testing.T, s *IPBlocks, rows ...IPBlock) {
	t.Helper()
	prepared, err := PrepareAutomaticIPBlocks(rows)
	if err != nil {
		t.Fatal(err)
	}
	s.InstallAutomatic(prepared)
}

func TestIPBlocks_AutomaticManualIndependence(t *testing.T) {
	for _, manualFirst := range []bool{true, false} {
		t.Run(fmt.Sprint(manualFirst), func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			s := NewIPBlocks(func() time.Time { return now })
			p := netip.MustParsePrefix("192.0.2.0/24")
			end := now.Add(2 * time.Hour)
			put := func() {
				t.Helper()
				if _, err := s.Put(p, time.Hour, "manual reason"); err != nil {
					t.Fatal(err)
				}
			}
			if manualFirst {
				put()
			}
			installAutomaticIPBlocks(t, s, ipBlockDTO(p, end))
			if !manualFirst {
				put()
			}
			rows := s.List()
			if len(rows) != 1 || rows[0].ExpiresAt == nil || !rows[0].ExpiresAt.Equal(now.Add(time.Hour)) {
				t.Fatalf("manual list changed by automation: %+v", rows)
			}
			if removed, reason := s.Delete(p); !removed || !reason {
				t.Fatalf("manual deletion lost ownership/reason: %v %v", removed, reason)
			}
			if !s.Denied(p.Addr()) || len(s.List()) != 0 {
				t.Fatal("manual deletion erased automatic restriction or exposed it in manual list")
			}
			if removed, reason := s.Delete(p); removed || reason {
				t.Fatal("automatic rule appeared manually owned")
			}
			put()
			now = now.Add(time.Hour)
			if !s.Denied(p.Addr()) || len(s.List()) != 0 {
				t.Fatal("manual expiry erased automatic restriction")
			}
			now = end
			if s.Denied(p.Addr()) {
				t.Fatal("automatic restriction survived exact deadline")
			}
			if _, err := s.Put(p, 0, "indefinite"); err != nil {
				t.Fatal(err)
			}
			installAutomaticIPBlocks(t, s, ipBlockDTO(p, now.Add(time.Hour)))
			now = now.Add(time.Hour)
			if !s.Denied(p.Addr()) {
				t.Fatal("automatic expiry erased indefinite manual restriction")
			}
			s.InstallAutomatic(PreparedIPBlocks{})
			if !s.Denied(p.Addr()) {
				t.Fatal("automatic removal erased manual restriction")
			}
		})
	}
}

func TestIPBlocks_AutomaticSnapshotComposition(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { return now })
	p := netip.MustParsePrefix("2001:db8::/64")
	q := netip.MustParsePrefix("192.0.2.0/24")
	end := now.Add(2 * time.Hour)
	prepared, err := PrepareAutomaticIPBlocks([]IPBlock{ipBlockDTO(p, end), ipBlockDTO(q, end)})
	if err != nil {
		t.Fatal(err)
	}
	manual, err := NewIPBlockRule(p, 3*time.Hour, "durable", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApplySnapshot(10, []IPBlockRule{manual}); err != nil {
		t.Fatal(err)
	}
	s.InstallAutomatic(prepared)
	installAutomaticIPBlocks(t, s, ipBlockDTO(q, end))
	if !s.Denied(p.Addr()) || !s.Denied(q.Addr()) {
		t.Fatal("aggregate replacement erased current manual or remaining automatic rule")
	}
	if err := s.ApplySnapshot(11, nil); err != nil {
		t.Fatal(err)
	}
	if s.Denied(p.Addr()) || !s.Denied(q.Addr()) {
		t.Fatal("newer manual snapshot did not replace only manual state")
	}
	if err := s.ApplySnapshot(10, []IPBlockRule{manual}); err != nil {
		t.Fatal(err)
	}
	if s.Denied(p.Addr()) || len(s.List()) != 0 {
		t.Fatal("automatic installation changed manual revision fence")
	}
	if err := s.ApplySnapshot(12, []IPBlockRule{manual}); err != nil {
		t.Fatal(err)
	}
	now = end
	if !s.Denied(p.Addr()) || s.Denied(q.Addr()) {
		t.Fatal("manual/automatic absolute deadlines lost during snapshot refresh")
	}
	s.InstallAutomatic(prepared)
	if s.Denied(q.Addr()) {
		t.Fatal("replay renewed expired absolute deadline")
	}
	now = now.Add(time.Hour)
	if s.Denied(netip.Addr{}) {
		t.Fatal("expired projection refused unknown source")
	}
}

func TestIPBlocks_AutomaticPreparation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { return now })
	p := netip.MustParsePrefix("192.0.2.0/24")
	end := now.Add(2 * time.Hour)
	input := []IPBlock{ipBlockDTO(p, end), ipBlockDTO(p, now.Add(time.Hour))}
	prepared, err := PrepareAutomaticIPBlocks(input)
	if err != nil {
		t.Fatal(err)
	}
	*input[0].ExpiresAt = now
	input[1] = IPBlock{}
	s.InstallAutomatic(prepared)
	now = now.Add(time.Hour)
	if !s.Denied(netip.MustParseAddr("::ffff:192.0.2.7")) || !s.Denied(netip.Addr{}) {
		t.Fatal("preparation retained input alias, shortened duplicate deadline or lost mapped/unknown refusal")
	}
	for _, invalid := range []IPBlock{
		{},
		ipBlockDTO(netip.MustParsePrefix("192.0.2.1/24"), end),
		ipBlockDTO(netip.MustParsePrefix("::ffff:192.0.2.0/120"), end),
		{Prefix: p},
		{Prefix: p, ExpiresAt: new(time.Time)},
	} {
		if _, err := PrepareAutomaticIPBlocks([]IPBlock{ipBlockDTO(p, end), invalid}); err != ErrInvalidIPBlock {
			t.Fatalf("invalid aggregate accepted: %+v, err=%v", invalid, err)
		}
		if !s.Denied(p.Addr()) {
			t.Fatal("failed preparation altered accepted lane")
		}
	}
	now = end
	if s.Denied(netip.Addr{}) {
		t.Fatal("copied absolute deadline was renewed")
	}
	host := netip.MustParsePrefix("192.0.2.7/32")
	installAutomaticIPBlocks(t, s, ipBlockDTO(p, now.Add(time.Hour)), ipBlockDTO(host, now.Add(2*time.Hour)))
	installAutomaticIPBlocks(t, s, ipBlockDTO(host, now.Add(2*time.Hour)))
	if !s.Denied(host.Addr()) || s.Denied(netip.MustParseAddr("192.0.2.8")) {
		t.Fatal("replacement lost remaining overlapping prefix or retained removed subnet")
	}
}

func TestIPBlocks_AutomaticCapacity(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { return now })
	manual := make([]IPBlockRule, MaxIPBlocks)
	for i := range manual {
		manual[i].Prefix = netip.MustParsePrefix(fmt.Sprintf("2001:db8::%x/128", i))
	}
	if err := s.ApplySnapshot(1, manual); err != nil {
		t.Fatal(err)
	}
	rows := make([]IPBlock, MaxAutomaticIPBlocks)
	for i := range rows {
		rows[i] = ipBlockDTO(netip.MustParsePrefix(fmt.Sprintf("2001:db8:1::%x/128", i)), now.Add(time.Hour))
	}
	installAutomaticIPBlocks(t, s, append(rows, rows[0])...)
	if !s.Denied(rows[len(rows)-1].Prefix.Addr()) || !s.Denied(manual[len(manual)-1].Prefix.Addr()) || len(s.List()) != MaxIPBlocks {
		t.Fatal("independent full capacities were not retained")
	}
	if _, err := s.Put(manual[0].Prefix, 0, "updated"); err != nil {
		t.Fatal(err)
	}
	extra := netip.MustParsePrefix("198.51.100.1/32")
	if _, err := s.Put(extra, 0, ""); err != ErrIPBlockCapacity {
		t.Fatalf("manual capacity changed: %v", err)
	}
	if _, err := PrepareAutomaticIPBlocks(append(rows, ipBlockDTO(extra, now.Add(time.Hour)))); err != ErrIPBlockCapacity {
		t.Fatalf("automatic overflow accepted: %v", err)
	}
	if !s.Denied(rows[0].Prefix.Addr()) || s.Denied(extra.Addr()) {
		t.Fatal("failed preparation partially replaced accepted lane")
	}
}

func TestIPBlocks_AutomaticEmptyAddsNoClockWork(t *testing.T) {
	calls := 0
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { calls++; return now })
	installAutomaticIPBlocks(t, s)
	if s.Denied(netip.Addr{}) || calls != 0 {
		t.Fatalf("empty automation denied or sampled clock: %d", calls)
	}
	p, err := ParseIPBlock("::ffff:192.0.2.19/120")
	if err != nil {
		t.Fatal(err)
	}
	installAutomaticIPBlocks(t, s, ipBlockDTO(p, now.Add(time.Hour)))
	if !s.Denied(netip.MustParseAddr("192.0.2.7")) || calls != 1 {
		t.Fatalf("normalized automatic projection did not use one clock: %d", calls)
	}
	s.InstallAutomatic(PreparedIPBlocks{})
	if s.Denied(netip.Addr{}) || calls != 1 {
		t.Fatal("cleared automation retained clock work/refusal")
	}
	if _, err := s.Put(p, 0, ""); err != nil {
		t.Fatal(err)
	}
	calls = 0
	installAutomaticIPBlocks(t, s)
	if !s.Denied(p.Addr()) || calls != 1 {
		t.Fatalf("empty automation changed manual-only clock path: %d", calls)
	}
}
