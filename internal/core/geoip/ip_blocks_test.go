package geoip

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

func TestIPBlocks_Normalize(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"192.0.2.1", "192.0.2.1/32"}, {"192.0.2.12/24", "192.0.2.0/24"}, {"2001:db8::1", "2001:db8::1/128"}, {"2001:db8::1/64", "2001:db8::/64"}, {"::ffff:192.0.2.1/120", "192.0.2.0/24"}, {"::ffff:192.0.2.1", "192.0.2.1/32"}, {"::ffff:192.0.2.1/95", ""}, {"fe80::1%eth0", ""}, {"192.0.2.1:443", ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			p, e := ParseIPBlock(tc.raw)
			if tc.want == "" {
				if e == nil {
					t.Fatal("accepted invalid key")
				}
				return
			}
			if e != nil || p.String() != tc.want {
				t.Fatalf("got %v %v want %s", p, e, tc.want)
			}
		})
	}
}

func TestIPBlocks_ExpiryReplacementOverlapCapacity(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { return now })
	p := netip.MustParsePrefix("2001:db8::/64")
	exact := netip.MustParsePrefix("2001:db8::1/128")
	if _, e := s.Put(p, time.Hour, ""); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Put(exact, 0, ""); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Put(p, 2*time.Hour, ""); e != nil {
		t.Fatal(e)
	}
	now = now.Add(time.Hour)
	if !s.Denied(netip.MustParseAddr("2001:db8::2")) {
		t.Fatal("upsert did not replace expiry")
	}
	now = now.Add(time.Hour)
	if s.Denied(netip.MustParseAddr("2001:db8::2")) || !s.Denied(exact.Addr()) || len(s.List()) != 1 {
		t.Fatal("expiry erased independent block or remained active")
	}
	if removed, _ := s.Delete(exact); !removed || s.Denied(netip.Addr{}) {
		t.Fatal("empty set rejected unresolved source")
	}
	for i := range MaxIPBlocks {
		p := netip.MustParsePrefix(fmt.Sprintf("2001:db8::%x/128", i))
		if _, e := s.Put(p, time.Second, ""); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := s.Put(netip.MustParsePrefix("192.0.2.1/32"), 0, ""); e != ErrIPBlockCapacity {
		t.Fatalf("capacity err=%v", e)
	}
	now = now.Add(time.Second)
	if _, e := s.Put(netip.MustParsePrefix("192.0.2.1/32"), 0, ""); e != nil {
		t.Fatal(e)
	}
	if len(s.List()) != 1 {
		t.Fatal("expired entries not excluded")
	}
}

func TestIPBlocks_ListSnapshotDoesNotAliasStore(t *testing.T) {
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	s := NewIPBlocks(func() time.Time { return now })
	p := netip.MustParsePrefix("2001:db8::/64")
	if _, err := s.Put(p, time.Hour, "provided"); err != nil {
		t.Fatal(err)
	}
	rows := s.List()
	if len(rows) != 1 || rows[0].ExpiresAt == nil {
		t.Fatalf("list: %+v", rows)
	}
	*rows[0].ExpiresAt = now
	if !s.Denied(netip.MustParseAddr("2001:db8::2")) {
		t.Fatal("list snapshot aliases stored expiry")
	}
	var absent *IPBlocks
	if absent.Denied(netip.MustParseAddr("2001:db8::2")) {
		t.Fatal("nil rule set denied")
	}
}
