package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
)

const (
	// BindingVersionV1 is the first version of the external billing binding.
	BindingVersionV1 uint32 = 1
)

var (
	// ErrInvalidBinding identifies a malformed binding envelope.
	ErrInvalidBinding = errors.New("billing: invalid binding")
	// ErrInvalidBindingID identifies a missing or malformed binding ID.
	ErrInvalidBindingID = errors.New("billing: invalid binding ID")
	// ErrUnsupportedBindingVersion identifies an unknown binding version.
	ErrUnsupportedBindingVersion = errors.New("billing: unsupported binding version")
	// ErrMissingCreditScreen identifies an absent credit-screen port.
	ErrMissingCreditScreen = errors.New("billing: credit screen port is required")
	// ErrMissingQuoter identifies an absent quote port.
	ErrMissingQuoter = errors.New("billing: quoter port is required")
	// ErrMissingAdmission identifies an absent exposure-admission port.
	ErrMissingAdmission = errors.New("billing: exposure admission port is required")
	// ErrMissingTerminal identifies an absent terminal handoff port.
	ErrMissingTerminal = errors.New("billing: terminal port is required")
	// ErrDuplicateMonetaryBinding rejects a second monetary binding. Ordinary
	// non-money authority registrations may coexist for distinct quotas, but
	// they must never create a second monetary authority.
	ErrDuplicateMonetaryBinding = errors.New("billing: duplicate monetary binding")
	// ErrMissingAccountResolver identifies a supplied identity resolver that
	// carries no account callback. Such a resolver is unusable: the host
	// never substitutes a principal-derived account for it.
	ErrMissingAccountResolver = errors.New("billing: identity resolver requires an account callback")
)

// IdentityResolver carries the optional request-identity resolvers a binding
// owner supplies. The resolvers are the owner's authority: the host invokes
// them at the request boundary and carries their returned values unchanged.
//
// A nil resolver means no identity was supplied and the host keeps its stock
// trusted-principal account mapping and fixed binding store identity. A
// supplied resolver without an account callback is unusable and is refused
// before publication.
//
// The account resolver receives the actual request, so one principal may be
// credited to different accounts depending on the request content and
// metadata. The host never reorders, reinterprets or substitutes the resolved
// value.
type IdentityResolver struct {
	// AccountID resolves the credited billing account for one request. An
	// empty result stays missing; the host never replaces it with a
	// principal-derived account.
	AccountID func(context.Context, aipapi.Call) string
	// StoreID resolves the trusted durable store identity for one request. It
	// stays separate from the binding's fixed store identity: an explicitly
	// supplied result is preserved unchanged, and only an absent resolver is
	// filled from the authoritative store.
	StoreID func(context.Context) string
}

// PreparedSendProfile is the optional typed economic-profile attachment one
// native backend instance needs before it may publish the prepared-send
// accounting contract. It is carried only by [Binding.PreparedSendProfile] and
// consumed only by BuildWithBilling; the ordinary Build path never sets it, so
// a legacy or non-monetary host stays exactly as it is.
//
// The value contains no price, account, balance, credential or request content.
// It declares the frozen material's identity together with the provider-shape
// facts the adapter must serialize; every monetary decision stays with the
// durable owner, which re-reads the admitted material and refuses a mismatched
// profile, instance, model, ceiling or catalog bound before spending. A
// syntactically valid material digest is therefore never sufficient on its own,
// and this package never infers capability from a backend family name, a
// model-name substring or a YAML switch.
type PreparedSendProfile struct {
	// BackendInstance is the exact configured backend row this profile covers.
	// An attachment that names another instance leaves the legacy constructor
	// untouched instead of broadening a capability.
	BackendInstance string `json:"backend_instance"`
	// Model is the exact native upstream model this profile covers: the wire id
	// the adapter sends to the provider, compared against the final serialized
	// request's model before any authorization or inference.
	//
	// It is deliberately NOT the canonical route selector. A configured alias is
	// a separate identity, and mapping an alias to its wire id is the
	// composition's job: this attachment never infers the wire id from the route
	// name, a model-name substring or a suffix rule. A composition that publishes
	// an attachment for an aliased route must therefore derive the wire id from
	// the same frozen material bound the owner admitted, and is responsible for
	// proving that mapping.
	Model string `json:"model"`
	// MaterialID is the frozen financial material identity the composition
	// admitted. The owner re-reads it from durable storage and refuses a
	// mismatch; this value is an identity, not a bearer credential.
	MaterialID string `json:"material_id"`
	// EconomicProfileID names the frozen economic profile of that material.
	EconomicProfileID string `json:"economic_profile_id"`
	// InputCeilingSource names the trusted input-bound source, disclosed so an
	// operator can see that a provider context ceiling is conservative rather
	// than an exact count.
	InputCeilingSource string `json:"input_ceiling_source"`
	// InputCeilingTokens is the trusted upper bound on the final input.
	InputCeilingTokens int64 `json:"input_ceiling_tokens"`
	// CatalogOutputTokens is the frozen catalog output ceiling. Zero means the
	// profile explicitly permits the client cap fallback below.
	CatalogOutputTokens int64 `json:"catalog_output_tokens"`
	// AllowClientOutputFallback permits a transmitted client cap when the
	// catalog output ceiling is absent.
	AllowClientOutputFallback bool `json:"allow_client_output_fallback"`
	// OutputIncludesReasoning declares that the transmitted cap counts
	// reasoning tokens, so the adapter must serialize the reasoning-inclusive
	// field and must not serialize the older one.
	OutputIncludesReasoning bool `json:"output_includes_reasoning"`
	// OutputCapEnforced declares that the adapter's transmitted cap field is
	// enforced by the provider.
	OutputCapEnforced bool `json:"output_cap_enforced"`
}

// Validate requires one complete, internally consistent attachment. It runs at
// the public construction boundary, before any host, backend or provider is
// built, so an incomplete attachment is refused rather than silently ignored.
//
// A nil value is the legacy/no-FS1 shape and is valid.
func (p *PreparedSendProfile) Validate() error {
	if p == nil {
		return nil
	}
	for name, value := range map[string]string{
		"prepared-send backend instance":     p.BackendInstance,
		"prepared-send model":                p.Model,
		"prepared-send economic profile":     p.EconomicProfileID,
		"prepared-send input ceiling source": p.InputCeilingSource,
	} {
		if err := validateRef(name, value, MaxIdentityBytes); err != nil {
			return err
		}
	}
	if err := validatePayloadHash("prepared-send material id", p.MaterialID); err != nil {
		return err
	}
	if p.InputCeilingTokens <= 0 {
		return fmt.Errorf("billing: prepared-send input ceiling must be positive")
	}
	if p.CatalogOutputTokens < 0 {
		return fmt.Errorf("billing: prepared-send catalog output ceiling must be non-negative")
	}
	if p.CatalogOutputTokens == 0 && !p.AllowClientOutputFallback {
		return fmt.Errorf("billing: a zero catalog output ceiling requires the explicit client fallback")
	}
	if !p.OutputCapEnforced {
		return fmt.Errorf("billing: the transmitted output cap must be enforced")
	}
	return nil
}

// Clone returns an independent copy so a caller cannot mutate a published
// attachment after it was validated.
func (p *PreparedSendProfile) Clone() *PreparedSendProfile {
	if p == nil {
		return nil
	}
	cloned := *p
	return &cloned
}

// Covers reports whether this attachment names exactly the given configured
// backend instance and native upstream model. Both arguments are exact
// identities the caller already resolved — never a route selector, alias,
// family name or model-name substring — and this method performs no inference
// of its own. A call with a canonical alias instead of the native wire id
// correctly reports false; proving the alias-to-wire mapping belongs to the
// composition that published the attachment.
func (p *PreparedSendProfile) Covers(backendInstance, nativeModel string) bool {
	return p != nil && strings.TrimSpace(backendInstance) == p.BackendInstance &&
		strings.TrimSpace(nativeModel) == p.Model
}

// Binding is the minimal typed external monetary host binding. It carries a
// stable identity and version, complete cheap-screen/quote-admit/terminal
// ports, the optional provider-billable maintenance attachment, and explicit
// owned-resource lifecycle registration. Public rater and
// statement/reconciliation ports stay separate in pkg/aipsdk/economics;
// workers consume them after terminal persistence, not through this binding.
type Binding struct {
	ID           string
	Version      uint32
	Scope        BindingScope
	CreditScreen CreditScreener
	Quoter       economics.Quoter
	Admission    ExposureAdmitter
	Terminal     TerminalSink
	// Maintenance is the optional provider-billable maintenance accounting
	// attachment. Nil keeps legacy version-1 behavior (no accounting) and is
	// never an error; one observer owns delivery of provider maintenance
	// usage. The field is additive: a version-1 binding without Maintenance
	// remains valid.
	Maintenance MaintenanceObserver
	Lifecycle   Lifecycle
	// AttemptControl is the optional FS1 attempt-control attachment. Nil keeps
	// version-1 legacy behavior. A non-nil attachment must carry all four
	// callbacks; publication never installs a partial capability. The field is
	// additive, so a version-1 binding without it remains valid.
	AttemptControl *AttemptControl
	// PreparedSendProfile is the optional typed economic-profile attachment for
	// one native backend instance. Nil keeps version-1 legacy behavior: no
	// backend publishes the prepared-send accounting contract and the legacy
	// path is unchanged. A non-nil attachment is validated here and then carried
	// only by BuildWithBilling; it can never activate a different instance, a
	// different model or a second accounting owner. The field is additive, so a
	// version-1 binding without it remains valid.
	PreparedSendProfile *PreparedSendProfile
	// IdentityResolver optionally supplies the owner's request-identity
	// resolvers. Nil keeps the stock trusted-principal account mapping and the
	// fixed binding store identity. A supplied resolver is preserved
	// unchanged by the host; the field is additive, so a version-1 binding
	// without it remains valid.
	IdentityResolver *IdentityResolver
}

// IsMonetary reports that the binding owns the monetary authority. It lets a
// future host composition reject a second monetary binding while ordinary
// non-money authority registrations coexist for distinct quotas.
func (b Binding) IsMonetary() bool { return true }

// Validate rejects incomplete bindings before publication: invalid ID or
// version, nil or typed-nil monetary ports, and invalid lifecycle
// declarations.
func (b Binding) Validate() error {
	if err := validateRef("binding id", b.ID, MaxBindingIDLength); err != nil {
		return fmt.Errorf("%w: %v: %w", ErrInvalidBinding, err, ErrInvalidBindingID)
	}
	if b.Version != BindingVersionV1 {
		return fmt.Errorf("%w: version %d: %w", ErrInvalidBinding, b.Version, ErrUnsupportedBindingVersion)
	}
	if err := b.Scope.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, err)
	}
	if isNilValue(b.CreditScreen) {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, ErrMissingCreditScreen)
	}
	if isNilValue(b.Quoter) {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, ErrMissingQuoter)
	}
	if isNilValue(b.Admission) {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, ErrMissingAdmission)
	}
	if isNilValue(b.Terminal) {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, ErrMissingTerminal)
	}
	// Maintenance is optional; a non-nil interface holding a typed-nil
	// observer is rejected so the host never installs a silently-dead seam.
	if b.Maintenance != nil && isNilValue(b.Maintenance) {
		return fmt.Errorf("%w: maintenance observer is typed-nil", ErrInvalidBinding)
	}
	// The attempt-control attachment is optional and additive. A non-nil
	// attachment must be complete; a partial struct is refused here, before
	// publication, so FS1 composition cannot start with a dead callback.
	if b.AttemptControl != nil {
		if err := b.AttemptControl.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidBinding, err)
		}
	}
	// The prepared-send economic profile is the one attachment that lets a
	// native factory publish the prepared-send accounting contract. It is
	// optional and additive, and an incomplete attachment is refused here
	// rather than silently treated as absent.
	if err := b.PreparedSendProfile.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, err)
	}
	// A supplied identity resolver is the owner's authority. A resolver
	// without an account callback is unusable and is refused here, before
	// the binding is published.
	if b.IdentityResolver != nil && b.IdentityResolver.AccountID == nil {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, ErrMissingAccountResolver)
	}
	if err := b.Lifecycle.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBinding, err)
	}
	return nil
}

// ValidateBindings validates each candidate binding and enforces the
// single-monetary-authority rule: at most one monetary binding may be
// published. An empty set is valid and keeps the host non-money.
func ValidateBindings(bindings []Binding) error {
	monetary := 0
	for i, binding := range bindings {
		if err := binding.Validate(); err != nil {
			return fmt.Errorf("billing: binding %d: %w", i, err)
		}
		if binding.IsMonetary() {
			monetary++
		}
	}
	if monetary > 1 {
		return fmt.Errorf("%w: %d monetary bindings", ErrDuplicateMonetaryBinding, monetary)
	}
	return nil
}
