package policyautomation

import (
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type SourceDefinition struct {
	URL             string
	Mode            string
	RefreshInterval time.Duration
	MaxStale        time.Duration
	Countries       []string
	PromotionTTL    time.Duration
}

// CountryLookup is borrowed from the configured process owner, never closed here.
type CountryLookup interface {
	Ready() bool
	LookupCountry(netip.Addr) (string, bool, error)
}

type IPContribution struct {
	Prefix    netip.Prefix
	ExpiresAt time.Time
}

type IdentityTarget struct {
	Kind      string
	ID        string
	Qualifier scope.Qualifier
}

type SessionTarget struct {
	ID        string
	Qualifier scope.Qualifier
}

type WindowDefinition struct {
	Start      time.Time
	End        time.Time
	Identities []IdentityTarget
	Sessions   []SessionTarget
	Backends   []string
}

type IdentityContribution struct {
	IdentityTarget
	ExpiresAt time.Time
}

type SessionContribution struct {
	SessionTarget
	ExpiresAt time.Time
}

type BackendContribution struct {
	ID        string
	ExpiresAt time.Time
}

type Contributions struct {
	IPBlocks   []IPContribution
	Identities []IdentityContribution
	Sessions   []SessionContribution
	Backends   []BackendContribution
}

// WindowState reports evaluated contribution intent, not backend presence.
// Presence is available only from the accepted-generation backend owner view.
type WindowState struct {
	ID         string
	Definition WindowDefinition
	Actor      string
	Status     string
	Outcome    string
	// Applied records the last successfully published membership, not backend presence.
	Applied bool
}

type Inputs struct {
	Now     func() time.Time
	Country CountryLookup
	// ParseIPBlock consumes the existing address authority's canonical parser.
	ParseIPBlock func(string) (netip.Prefix, error)
	// Publish prepares the entire aggregate before any non-failing owner install.
	// An error guarantees that no owner was changed. It must not reenter Service.
	Publish func(Contributions) error
	// ValidateTargets prepares even future/expired targets without installing them.
	// Windows are unavailable without this capability; source-only consumers need not supply it.
	ValidateTargets func(Contributions) error
	// CriticalFailure must synchronously fence the bound Host and retain its signal; never join Service.
	CriticalFailure func()
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

type SourceState struct {
	ID         string
	Definition SourceDefinition
	Actor      string
	Status     string
	Pending    bool
	Outcome    string
	FreshUntil time.Time
	Prefixes   []netip.Prefix
	Promotions []IPContribution
}

type State struct {
	Lifetime string
	Closed   bool
	Outcome  string
	Sources  []SourceState
	Windows  []WindowState
}
