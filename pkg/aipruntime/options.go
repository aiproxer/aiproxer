package aipruntime

import (
	"io"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/featurehost"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"
)

// Feature is an in-process factory for an enabled plugins.features YAML row.
type Feature struct {
	ID    string // Trimmed registry ID; must be non-blank and unique.
	Build func(yaml.Node) (feature.FeatureBundle, error)
}

// Options configures public production composition. Authority providers use descriptor-bound registrations.
type Options struct {
	// ConfigPath is the YAML runtime config path (required).
	ConfigPath string
	// LogWriter receives bootstrap logger output; nil means discard for library use.
	LogWriter io.Writer

	// MeteringRecorder overrides the config-built metering journal recorder.
	MeteringRecorder metering.Recorder
	// MeteringObservationSink is the optional borrowed atomic sink paired with MeteringRecorder.
	MeteringObservationSink metering.AtomicObservationSink
	// MeteringObservationWriterSelection declares the process observation writer.
	MeteringObservationWriterSelection ObservationWriterSelection

	// RequestRegistrations bind descriptor, priority, and request authority.
	RequestRegistrations []authority.RequestRegistration
	// AttemptRegistrations bind descriptor, priority, and attempt authority; ConcurrencyRegistration binds concurrency authority.
	AttemptRegistrations    []authority.AttemptRegistration
	ConcurrencyRegistration *authority.ConcurrencyRegistration

	// UsageSnapshotSource supplies the usage-authority source-fetch metadata
	// view for publication and RefreshSnapshots. It is not enforcement evidence;
	// executable generations bind descriptor-bound registrations instead.
	UsageSnapshotSource economics.RuleSnapshotSource
	// ConcurrencySnapshotSource supplies the concurrency source-fetch metadata
	// view for publication and RefreshSnapshots.
	ConcurrencySnapshotSource economics.RuleSnapshotSource
	// RatingSnapshotSource supplies the rating/catalog source-fetch metadata
	// view for publication and RefreshSnapshots.
	RatingSnapshotSource economics.RatingSnapshotSource
	// EvidenceSink projects authority decisions into policy and control-plane evidence.
	EvidenceSink authority.EvidenceSink
	// MeteringQuerier is the enterprise metering query mount (requirement 12.1).
	// Bounded control-plane query filter expansion remains Phase 11.
	MeteringQuerier metering.Querier
	// TrafficObservers are merged with feature-bundle traffic observers.
	TrafficObservers []traffic.Observer
	// UsageObservers are merged with feature-bundle usage observers.
	UsageObservers []usage.Observer
	// PolicyObservers are chained into policy-decision evidence (additive to EvidenceSink).
	PolicyObservers []policydecision.Observer
	// Features adds non-nil build functions to the fixed startup and reload factory catalog.
	Features []Feature
	generationPublicationCallbacks
	// FeatureHostRegistrations carries typed startup-only host-feature bindings.
	FeatureHostRegistrations []featurehost.Registration
	// EnterpriseCapabilities declares provided capabilities; nil fails closed
	// for Enterprise-only accounting keys. BuildWithBilling declares billing.
	EnterpriseCapabilities []EnterpriseCapability
	// UsageLimits is the caller-owned admission, settlement, release, and usage
	// port shared by all generations of the host. Nil admits all requests;
	// a typed-nil port is rejected before I/O.
	//
	// Borrowed-attachment contract. One mutable instance is bound to exactly one
	// host build attempt, not merely one successful host: do not share it across
	// concurrent hosts or reuse it after a failed build or a closed host, and
	// distinct wrappers around one mutable service do not isolate it. Before
	// passing the port its owner must stop and join any external calls or
	// background producers. The runtime never closes the port or its store and
	// never registers it as an owned resource. Startup setters (the only
	// reconfiguration surface, probed from the optional method sets below) run
	// once before any authority operation and are never re-run during service or
	// reload; a retained callback becomes unusable after failed assembly or host
	// teardown and the owner retires the instance. A setter-less port is not
	// restricted by this rule; its own storage/scope contract decides sharing.
	//
	// Optional surfaces, each publicly nameable by a closed module:
	//   - controlplane.AccountingStatusReader: readiness status component;
	//   - Limits and Decisions: protected admin queries (disabled when absent),
	//     returning UsageLimitStatusResult and UsageDecisionHistoryResult;
	//   - SetStageMetrics(UsageStageMetrics): process stage metrics;
	//   - SetEvidenceSink(aipsdk/authority.EvidenceSink): process evidence.
	UsageLimits UsageLimits
	// IngressAdmission is borrowed for the host lifetime. It must be safe for
	// concurrent calls and must outlive active HTTP handlers and WebSocket turns.
	// Nil retains the stock allow-all behavior; the runtime does not close it.
	IngressAdmission IngressAdmission
	// StagedIngressAdmission is an alternative to IngressAdmission requiring
	// authoritative client resolution when trusted proxies are configured.
	StagedIngressAdmission StagedIngressAdmission
	// RemoteDecider supplies delegated auth decisions for remote/api_key_sso
	// policies; nil fails such a build instead of serving without the remote leg.
	RemoteDecider RemoteDecider
	// AdminMounts are protected operator handlers (mounted by task 4.2).
	AdminMounts []AdminMount
	// NativeRoutes and NativeEnrollment attach verified provider operations with CapabilityNativeBatch.
	// NativeBindingRequirements protects durable work registered through Runtime.WithNativeAdmission.
	NativeRoutes              []NativeRoute
	NativeEnrollment          NativeEnrollmentVerifier
	NativeBindingRequirements NativeBindingRequirements
	// NativeAuthProviders may end the configured chain with a terminal TypePrincipal for their own surface.
	NativeAuthProviders []httpauth.Provider
	// NativeSignerProviders resolve the cloud signer each backend owns for its
	// verified native binding. They are ordered and additive to the standard
	// distribution's own signers; nil keeps every backend unsigned.
	NativeSignerProviders []NativeSignerProvider
	// NativeResponsesDelegate serves provider-owned Responses lifecycle operations for the owner that claims the path.
	NativeResponsesDelegate NativeResponsesDelegate
	// RegisterStartupMetrics registers Enterprise collectors once at startup; an error aborts the build.
	RegisterStartupMetrics func(prometheus.Registerer) error
	// HostAdmission builds the optional process-lifetime host edge attachment from the startup snapshot.
	HostAdmission HostAdmissionFactory
}
