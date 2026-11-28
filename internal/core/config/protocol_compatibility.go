package config

import (
	"fmt"
	"strings"
)

// ProtocolCompatibility governs attempt-local loss when adapting request fields.
type ProtocolCompatibility string

const (
	ProtocolDegrade ProtocolCompatibility = "degrade"
	ProtocolReject  ProtocolCompatibility = "reject"
)

func (p ProtocolCompatibility) normalized() ProtocolCompatibility {
	return ProtocolCompatibility(strings.ToLower(strings.TrimSpace(string(p))))
}

// RejectsLoss reports whether to refuse a candidate that cannot preserve the
// request. The zero value permits observable degradation.
func (p ProtocolCompatibility) RejectsLoss() bool {
	p = p.normalized()
	return p != "" && p != ProtocolDegrade
}

// EffectiveProtocolCompatibility returns the validated policy with its default.
func (c RoutingConfig) EffectiveProtocolCompatibility() ProtocolCompatibility {
	if c.ProtocolCompatibility.RejectsLoss() {
		return ProtocolReject
	}
	return ProtocolDegrade
}

func validateProtocolCompatibility(p ProtocolCompatibility) error {
	switch p.normalized() {
	case "", ProtocolDegrade, ProtocolReject:
		return nil
	default:
		return fmt.Errorf("invalid routing.protocol_compatibility %q: must be %q or %q", p, ProtocolDegrade, ProtocolReject)
	}
}
