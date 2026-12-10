package policyautomation

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"
)

func normalizeDefinition(in SourceDefinition) (SourceDefinition, bool) {
	if in.Mode != "geoip_hosts" {
		return in, len(in.Countries) == 0 && in.PromotionTTL == 0
	}
	if len(in.Countries) == 0 || in.PromotionTTL <= 0 || in.PromotionTTL > in.MaxStale {
		return in, false
	}
	in.Countries = slices.Clone(in.Countries)
	for i, raw := range in.Countries {
		code, known := normalizeCountry(raw)
		if !known {
			return in, false
		}
		in.Countries[i] = code
	}
	slices.Sort(in.Countries)
	in.Countries = slices.Compact(in.Countries)
	return in, len(in.Countries) <= 32
}

func normalizeCountry(raw string) (string, bool) {
	const codes = " AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW "
	code := strings.ToUpper(strings.TrimSpace(raw))
	return code, len(code) == 2 && strings.Contains(codes, " "+code+" ")
}

func sameDefinition(a, b SourceDefinition) bool {
	return a.URL == b.URL && a.Mode == b.Mode && a.RefreshInterval == b.RefreshInterval && a.MaxStale == b.MaxStale && a.PromotionTTL == b.PromotionTTL && slices.Equal(a.Countries, b.Countries)
}

func (s *Service) countryReady() (ready bool) {
	if guarded(func() { ready = s.country != nil && s.country.Ready() }) {
		return false
	}
	return ready
}

func (s *Service) lookupCountry(addr netip.Addr) (country string, found bool, err error) {
	if !s.countryReady() {
		return "", false, ErrCountryLookup
	}
	if guarded(func() { country, found, err = s.country.LookupCountry(addr) }) {
		return "", false, ErrCountryLookup
	}
	country, known := normalizeCountry(country)
	return country, found && known, err
}

// evaluateCountry runs only in the existing feed worker, without the service lock.
// The snapshot and its maps are immutable until the pointer-checked publication.
func (s *Service) evaluateCountry(ctx context.Context, next *source) error {
	prior := next.promotions
	next.promotions = make(map[netip.Prefix]time.Time)
	next.state.Prefixes = nil
	var outcome error
	for _, prefix := range next.candidates {
		if ctx.Err() != nil {
			return ErrFetch
		}
		country, found, err := s.lookupCountry(prefix.Addr())
		now := s.now()
		if !now.Before(next.state.FreshUntil) {
			break
		}
		deadline := prior[prefix]
		if err != nil || !found || country == "" {
			outcome = ErrCountryLookup
		} else if slices.Contains(next.state.Definition.Countries, country) {
			deadline = now.Add(next.state.Definition.PromotionTTL).UTC()
		} else {
			continue
		}
		if next.state.FreshUntil.Before(deadline) {
			deadline = next.state.FreshUntil
		}
		if now.Before(deadline) {
			next.promotions[prefix] = deadline
			next.state.Prefixes = append(next.state.Prefixes, prefix)
		}
	}
	return outcome
}

func (src *source) deadline(prefix netip.Prefix) time.Time {
	if src.state.Definition.Mode == "geoip_hosts" {
		return src.promotions[prefix]
	}
	return src.state.FreshUntil
}
