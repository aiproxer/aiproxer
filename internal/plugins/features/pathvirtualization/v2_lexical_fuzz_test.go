package pathvirtualization_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
)

// FuzzV2LexicalNeverPanics locks the V2 text scanners' invariants on arbitrary
// bytes: both directions are deterministic, byte counters describe the actual
// strings, Reject never returns a partial expansion, and derivation is pure.
func FuzzV2LexicalNeverPanics(f *testing.F) {
	f.Add("open /home/dev/projects/aiproxer-example-project/src/main.go now", "/home/dev/projects/aiproxer-example-project")
	f.Add("cat /.aip1234567/src/main.go", "/home/dev/projects/aiproxer-example-project")
	f.Add("cat /.aip1/bad and /.__aip_v1__/w_short/bad", "")
	f.Add("", `C:\Users\dev\source\repos\aiproxer-example-project`)
	f.Add("plain prose", "relative/path")

	f.Fuzz(func(t *testing.T, text string, root string) {
		set, _, err := pathvirtualization.NewMappingSet(root)
		if err != nil {
			t.Fatalf("NewMappingSet(%q): %v", root, err)
		}

		virtual, vStats := pathvirtualization.VirtualizeText(text, set)
		virtualAgain, vStatsAgain := pathvirtualization.VirtualizeText(text, set)
		if virtual != virtualAgain || vStats != vStatsAgain {
			t.Fatalf("VirtualizeText not deterministic for %q: %q vs %q", text, virtual, virtualAgain)
		}
		if vStats.BytesBefore != len(text) || vStats.BytesAfter != len(virtual) {
			t.Fatalf("VirtualizeText stats %+v do not describe %q -> %q", vStats, text, virtual)
		}
		if virtual == text && (vStats.Rewritten != 0 || vStats.V1Normalized != 0) {
			t.Fatalf("VirtualizeText unchanged but stats %+v claim rewrites", vStats)
		}

		for _, policy := range []pathvirtualization.EmbeddedAliasPolicy{
			pathvirtualization.EmbeddedAliasReject,
			pathvirtualization.EmbeddedAliasPassThrough,
		} {
			expanded, outcome := pathvirtualization.ExpandText(text, set, policy)
			expandedAgain, outcomeAgain := pathvirtualization.ExpandText(text, set, policy)
			if expanded != expandedAgain || outcome != outcomeAgain {
				t.Fatalf("ExpandText(%v) not deterministic for %q", policy, text)
			}
			if outcome.Refused {
				if policy != pathvirtualization.EmbeddedAliasReject || expanded != "" {
					t.Fatalf("ExpandText(%v) refused with output %q", policy, expanded)
				}
			}
			if outcome.Expanded < 0 || outcome.Malformed < 0 || outcome.Mismatched < 0 {
				t.Fatalf("ExpandText outcome %+v has negative counters", outcome)
			}
		}

		if virtual != text && vStats.Rewritten == 0 && vStats.V1Normalized == 0 {
			t.Fatalf("VirtualizeText changed %q to %q with zero rewrite counters", text, virtual)
		}

		// Derivation is pure: the same root always derives the same mapping.
		m1, r1 := pathvirtualization.DeriveV2Mapping(root)
		m2, r2 := pathvirtualization.DeriveV2Mapping(root)
		if m1 != m2 || r1 != r2 {
			t.Fatalf("DeriveV2Mapping(%q) not deterministic: %+v/%q vs %+v/%q", root, m1, r1, m2, r2)
		}
		if m1.Active && (len(m1.V2Tag) != 7 || len(m1.V1Tag) != 20 || m1.VirtualRoot == "") {
			t.Fatalf("active DeriveV2Mapping(%q) malformed: %+v", root, m1)
		}

		// Round-trip property: reserved-free text expands back byte-for-byte
		// after virtualization against a set whose single POSIX root is
		// spelled without a trailing separator. The root spelling is part
		// of the property because bare-alias expansion returns the stored
		// authoritative spelling, trailing separator included.
		const roundTripRoot = "/home/dev/projects/aiproxer-example-project"
		roundTripSet, _, err := pathvirtualization.NewMappingSet(roundTripRoot)
		if err != nil {
			t.Fatalf("NewMappingSet(%q): %v", roundTripRoot, err)
		}
		if pathvirtualization.ScanReservedAliasAny([]byte(text)) == pathvirtualization.ReservedAliasAbsent {
			virtualized, rtStats := pathvirtualization.VirtualizeText(text, roundTripSet)
			back, outcome := pathvirtualization.ExpandText(virtualized, roundTripSet, pathvirtualization.EmbeddedAliasReject)
			if outcome.Refused || back != text {
				t.Fatalf("round trip Expand(Virtualize(%q)) = %q %+v", text, back, outcome)
			}
			if outcome.Expanded != rtStats.Rewritten || rtStats.V1Normalized != 0 {
				t.Fatalf("round trip %q stats %+v outcome %+v, want Expanded==Rewritten and no V1 normalization", text, rtStats, outcome)
			}
		}
	})
}

// FuzzV2ScanNeverPanics locks the raw reserved-alias scanner: presence is one
// of the three bounded answers and scanning is deterministic.
func FuzzV2ScanNeverPanics(f *testing.F) {
	f.Add([]byte(`{"path":"/.aip1234567/src/main.go"}`))
	f.Add([]byte(`"/\u002eaip1234567/x"`))
	f.Add([]byte("/.aip1/bad"))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, raw []byte) {
		first := pathvirtualization.ScanReservedAliasAny(raw)
		second := pathvirtualization.ScanReservedAliasAny(raw)
		if first != second {
			t.Fatalf("ScanReservedAliasAny not deterministic for %q", raw)
		}
		switch first {
		case pathvirtualization.ReservedAliasAbsent,
			pathvirtualization.ReservedAliasMalformedTag,
			pathvirtualization.ReservedAliasWellFormed:
		default:
			t.Fatalf("ScanReservedAliasAny(%q) = %v outside closed vocabulary", raw, first)
		}
		if first.String() == "unknown" {
			t.Fatalf("ScanReservedAliasAny(%q).String() = unknown", raw)
		}
	})
}
