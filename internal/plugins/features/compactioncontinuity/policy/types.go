// Package policy resolves the continuity egress policy at request time.
//
// The resolver has no canonical Call input by design. Only proxy-owned typed
// execution context may supply a session override; client headers, session
// hints, extensions, and prompt content are not policy authority.
package policy

import "time"

// Categories is the allowlist of semantic continuity categories.
type Categories struct {
	Plan                 bool
	UserDecisions        bool
	Constraints          bool
	Rationale            bool
	RejectedAlternatives bool
}

// OptBool, OptInt, OptDuration and OptCategories carry an optional value
// without pointers. An Override therefore stays a plain copyable value: it can
// live in a context, be merged per request, and be resolved without allocating
// pointer presence for every label. Set distinguishes "absent" from "zero".
type OptBool struct {
	Set   bool
	Value bool
}

type OptInt struct {
	Set   bool
	Value int
}

type OptDuration struct {
	Set   bool
	Value time.Duration
}

type OptCategories struct {
	Set   bool
	Value Categories
}

func SomeBool(v bool) OptBool { return OptBool{Set: true, Value: v} }
func SomeInt(v int) OptInt    { return OptInt{Set: true, Value: v} }
func SomeDuration(v time.Duration) OptDuration {
	return OptDuration{Set: true, Value: v}
}
func SomeCategories(v Categories) OptCategories { return OptCategories{Set: true, Value: v} }

// CategoryPatch preserves omitted category values when labels provide only a
// subset of approved session controls.
type CategoryPatch struct {
	Plan                 OptBool
	UserDecisions        OptBool
	Constraints          OptBool
	Rationale            OptBool
	RejectedAlternatives OptBool
}

// any reports whether the patch carries at least one category value. An empty
// patch is indistinguishable from an absent one because applying it is a no-op
// on an already intersected value.
func (p CategoryPatch) any() bool {
	return p.Plan.Set || p.UserDecisions.Set || p.Constraints.Set || p.Rationale.Set || p.RejectedAlternatives.Set
}

// Extractor is the route and semantic child budget selected for one request.
// It intentionally carries no branch, account, session, or prompt identifiers.
type Extractor struct {
	Route           string
	Inherit         bool
	Timeout         time.Duration
	MaxInputTokens  int
	MaxOutputTokens int
}

// Limits contains the remaining bounded continuity resources.
type Limits struct {
	Timeout          time.Duration
	MaxInputTokens   int
	MaxOutputTokens  int
	BarrierTimeout   time.Duration
	CapsuleMaxTokens int
	CapsuleMaxBytes  int
	SourceMaxBytes   int
	ResultMaxBytes   int
	ResultMaxCount   int
}

// Defaults are immutable global feature defaults for one generation.
type Defaults struct {
	Enabled   bool
	Preserve  Categories
	Extractor Extractor
	Limits    Limits
}

// HardMaxima are operator safety limits. Enabled=false is a hard global
// disable. A non-empty ApprovedRoutes list is the only route allowlist for
// trusted per-session route replacement.
type HardMaxima struct {
	Enabled             bool
	Preserve            Categories
	ApprovedRoutes      []string
	AllowTranscriptRead bool
	AllowInherit        bool
	Limits              Limits
}

// LimitOverride contains optional trusted tighter bounds. A session value is
// accepted only when it is positive and no greater than both the global value
// and the operator maximum.
type LimitOverride struct {
	Timeout          OptDuration
	MaxInputTokens   OptInt
	MaxOutputTokens  OptInt
	BarrierTimeout   OptDuration
	CapsuleMaxTokens OptInt
	CapsuleMaxBytes  OptInt
	SourceMaxBytes   OptInt
	ResultMaxBytes   OptInt
	ResultMaxCount   OptInt
}

// Override is the explicitly approved, proxy-owned per-session control set.
// Preserve is a complete category value when set; omitted categories are not
// guessed from client data. Every field is a value, so an Override is safe to
// copy and share; presence is carried by the Opt* Set flags.
type Override struct {
	Enabled       OptBool
	Preserve      OptCategories
	PreservePatch CategoryPatch
	Route         string
	RouteSet      bool
	Inherit       OptBool
	Limits        LimitOverride

	// routeApproved is set only by the proxy-owned context constructor or the
	// reserved trusted session label parser; it is intentionally not a wire
	// field callers can deserialize.
	routeApproved bool
}

// TranscriptAuthorization is the scope retained for an optional authorized
// transcript read. It must not be passed to the extractor prompt.
type TranscriptAuthorization struct {
	SessionID   string
	PrincipalID string
	TenantID    string
	WorkspaceID string
}

// Effective is the request-local policy after precedence and hard bounds.
type Effective struct {
	Enabled        bool
	Preserve       Categories
	Extractor      Extractor
	Limits         Limits
	TrustedSession bool
	TranscriptRead bool
}
