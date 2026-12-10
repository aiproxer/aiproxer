package runtimebundle

import (
	"context"
	"net/http"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	concurrencyapp "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/ingressdefense"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	ssessionapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	infraGeoIP "github.com/aiproxer/aiproxer/internal/infra/geoip"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins/featurehost"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type candidateExecutionGroup struct {
	executor      *runtime.Executor
	routePrefixes []string
	// defaultRoute is the configured default route the frontends fall back to.
	// The executor applies the model aliases to it, so the route the executor
	// runs is the effective default route the operator check approved.
	defaultRoute string
	// defaultModelBinding is the generation-owned canonical-to-native binding
	// of a default route derived from a discovered model. It is nil for every
	// other default route.
	defaultModelBinding *defaultModelBinding
	decodeAdmission     aipsdk.DecodeAdmission
	upstreamHTTP        *http.Client
}
type candidateSecurityGroup struct {
	httpAuth           []httpauth.Provider
	secureSessionStore ssessionapp.Store
	authEvents         *auth.EventDispatcher
	runtimeSnapshot    *extensions.RequestRuntimeSnapshot
	geoip              *config.CompiledGeoIP
	// selfDefense is the immutable, reloadable generation policy projection. The
	// process-owned adaptive state it borrows is referenced separately, because
	// capacity and TTL are restart-required and never generation-scoped.
	selfDefense *config.CompiledSelfDefense
}
type candidateModelGroup struct {
	catalog         *modelcatalog.CatalogRuntime
	registry        *modelregistry.Registry
	registryRuntime *modelregistry.Runtime
	backendKinds    map[string]string
	nativeBindings  map[string]nativeBinding
}
type candidateOperationsGroup struct {
	tokenAccountingAdmin *accountingapp.Service
	readinessReport      *controlplane.ReadinessReportService
	secretGuardInventory *diag.InventoryExtras
	terminalRegistry     *terminalworkapp.Registry
	// hostProjections carries the candidate generation admin projections and policy factories.
	hostProjections featurehost.HostProjections
}
type candidateProcessRefs struct {
	// ps is the owning process, for test inspection of process-owned services.
	ps                   *ProcessServices
	store                b2bua.Store
	pluginRegistry       *pluginreg.Registry
	metrics              *metrics.Bundle
	controlPlaneQueries  *controlplane.QueryService
	usageAuthority       usagelimit.Authority
	concurrencyAuthority *concurrencyapp.Service
	meteringQuerier      metering.Querier
	geoip                *infraGeoIP.Service
	ingressDefense       *ingressdefense.State
	ipBlocks             *coregeoip.IPBlocks
	spillLedger          *spill.Ledger
}
type candidateAssembly struct {
	execution                      candidateExecutionGroup
	security                       candidateSecurityGroup
	models                         candidateModelGroup
	operations                     candidateOperationsGroup
	process                        candidateProcessRefs
	ledger                         *ResourceLedger
	lifeMu                         sync.Mutex
	lifeClaimed, ledgerTransferred bool
	terminalWorkReady              func(context.Context) error
	terminalWorkRT                 *terminalWorkRuntime
}

var _ interface {
	Quiesce(context.Context) error
	Close() error
} = (*candidateAssembly)(nil)
