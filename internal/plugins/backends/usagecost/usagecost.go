// Package usagecost owns the provider-reported monetary `cost` member that
// OpenAI-family usage objects may carry. The mapping lives here, free of
// provider SDK imports, so the SDK-backed family parser and the generic
// OpenResponses-compatible adapter read one lexeme with one set of rules.
//
// A reported cost is provider-authored money: it is never inferred from
// tokens, defaulted for a provider that stayed silent, or repaired from a
// malformed lexeme.
package usagecost

import (
	"math"
	"math/big"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/accounting"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	// defaultCurrency is the currency OpenAI-family providers price usage in.
	// The family wire shape carries no currency member, so a reported cost is
	// attributed to this one currency or stays unreported.
	defaultCurrency = "USD"
	nanoScale       = int64(1_000_000_000)
	costKey         = "cost"
)

// Raw returns the provider's own `cost` lexeme from a usage JSON object. An
// absent, null, or malformed member yields the empty lexeme: the caller then
// records no provider money rather than a synthesized one.
func Raw(usageJSON string) string {
	usageJSON = strings.TrimSpace(usageJSON)
	if usageJSON == "" {
		return ""
	}
	var probe map[string]jsoncodec.RawMessage
	if err := jsoncodec.Unmarshal([]byte(usageJSON), &probe); err != nil {
		return ""
	}
	value, ok := probe[costKey]
	if !ok {
		return ""
	}
	lexeme := strings.TrimSpace(string(value))
	if lexeme == "null" {
		return ""
	}
	return lexeme
}

// NanoUnits converts a provider-reported amount in major currency units into
// ledger nano units, rounding half away from zero at the ninth decimal place.
// Negative, non-finite, and overflowed values are rejected, not clamped.
func NanoUnits(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	rat, ok := new(big.Rat).SetString(raw)
	if !ok {
		var f float64
		if err := jsoncodec.Unmarshal([]byte(raw), &f); err != nil {
			return 0, false
		}
		if f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		scaled := f * float64(nanoScale)
		if math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) {
			return 0, false
		}
		return int64(scaled + 0.5), true
	}
	if rat.Sign() < 0 {
		return 0, false
	}
	if rat.Sign() == 0 {
		return 0, true
	}
	rat.Mul(rat, big.NewRat(nanoScale, 1))
	q, r := new(big.Int), new(big.Int)
	q.QuoRem(rat.Num(), rat.Denom(), r)
	if new(big.Int).Mul(r, big.NewInt(2)).Cmp(rat.Denom()) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// Apply records a provider-reported cost on the canonical usage event. The
// event keeps cost presence separate from cost value, so an explicit provider
// zero stays authoritative while an absent or malformed member stays absent.
func Apply(ev *aipapi.Event, raw string) {
	if ev == nil {
		return
	}
	nano, ok := NanoUnits(raw)
	if !ok || nano < 0 {
		return
	}
	ev.CostNanoUnits = nano
	ev.Currency = defaultCurrency
	ev.CostSource = accounting.CostSourceProviderReported
	ev.CostPresent = true
}

// Amount returns the reported charge amount for a usage event that already
// carries provider money, preferring the provider's own lexeme and falling
// back to the nano-unit value. The raw lexeme is returned only when the
// provider actually surfaced it, so a derived amount never masquerades as the
// provider's own evidence.
func Amount(ev aipapi.Event) (*sdkmetering.Decimal, string) {
	raw := strings.TrimSpace(Raw(ev.RawUsageJSON))
	if raw != "" {
		amount, err := sdkmetering.ParseDecimal(raw)
		if err != nil || strings.HasPrefix(amount.Coefficient, "-") {
			return nil, ""
		}
		return &amount, raw
	}
	amount := sdkmetering.DecimalFromNanoUnits(ev.CostNanoUnits)
	return &amount, ""
}

// AppendCharge adds the provider's reported aggregate charge and its bounded
// evidence to a V2 provider-evidence draft. A draft for an event without
// authoritative provider money is left untouched.
func AppendCharge(draft *coremetering.ProviderEvidenceDraft, ev aipapi.Event) {
	if draft == nil {
		return
	}
	if !ev.CostPresent || ev.Accounting.Source != aipapi.UsageSourceProviderReported || ev.CostNanoUnits < 0 || strings.TrimSpace(ev.Currency) == "" {
		return
	}
	amount, raw := Amount(ev)
	if amount == nil {
		return
	}
	draft.Charges = append(draft.Charges, sdkmetering.ReportedCharge{
		ChargeItemID: "cost:" + draft.SourceEventKey,
		Amount:       amount,
		Currency:     strings.TrimSpace(ev.Currency),
		Kind:         sdkmetering.ChargeKindAggregate,
	})
	if raw != "" {
		draft.Evidence = append(
			draft.Evidence,
			sdkmetering.SafeEvidenceField{Path: "$.cost.amount", Lexeme: raw, Present: true, Acquisition: sdkmetering.AcquisitionProviderResponse},
			sdkmetering.SafeEvidenceField{Path: "$.cost.currency", Lexeme: strings.TrimSpace(ev.Currency), Present: true, Acquisition: sdkmetering.AcquisitionProviderResponse},
		)
	}
}
