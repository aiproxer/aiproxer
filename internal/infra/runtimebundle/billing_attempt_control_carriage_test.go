package runtimebundle_test

// FS1 attempt-control carriage at the production build seam: the public
// monetary assembly hands the binding's optional prepared-send attachment to
// ProductionOptions, and buildExecutorRuntime must install that exact port on
// the served executor. The rows drive the real ProcessServices + candidate
// compile an operator process uses; nothing here constructs an executor by
// hand.
//
// A declaring executor owns the prepared send: it registers request-scoped
// account work and authorizes exactly one send through the carried port before
// the provider opens. A nil port is the legacy/no-FS1 shape and changes
// nothing.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	coreruntime "github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"gopkg.in/yaml.v3"
)

const (
	bf802rStoreID   = "store-bf802r"
	bf802rAccountID = "acct-bf802r"
	bf802rBackendID = "carriage-backend"
	bf802rModelID   = "carriage-model"
	bf802rProfileID = "openai.chat.text.fs1"
	bf802rProvider  = "provider-acct-bf802r"
)

// TestFS1AttemptControlCarriageInstallsThePort proves the production build
// carries ProductionOptions.BillingAttemptControl onto the served executor and
// that an FS1 attempt then registers and authorizes through it.
func TestFS1AttemptControlCarriageInstallsThePort(t *testing.T) {
	t.Run("carried_control_owns_the_prepared_send", func(t *testing.T) {
		control := &bf802rControl{}
		opens := &bf802rOpens{}
		_, cand := mustProcessAndCandidate(t, bf802rConfig(t), &runtimebundle.BuildOptions{
			PluginRegistry: bf802rRegistry(t),
			Production:     bf802rProduction(control),
		})
		ex := cand.Executor()
		if ex.AttemptControl == nil {
			t.Fatal("the served executor carries no attempt control: the production assembly dropped it")
		}
		bf802rInstallBackend(ex, opens, execbackend.PreparedSendAccountingVersionV1)

		if err := bf802rExecute(t, ex); err != nil {
			t.Fatalf("served request err=%v, want a funded and served attempt", err)
		}
		registers, authorizes := control.counts()
		if registers != 1 {
			t.Fatalf("account-work registrations=%d, want exactly one through the carried port", registers)
		}
		if authorizes != 1 {
			t.Fatalf("send authorizations=%d, want exactly one through the carried port", authorizes)
		}
		if got := opens.Load(); got != 1 {
			t.Fatalf("provider opens=%d, want exactly one authorized send", got)
		}
	})

	t.Run("nil_control_keeps_the_legacy_path", func(t *testing.T) {
		opens := &bf802rOpens{}
		_, cand := mustProcessAndCandidate(t, bf802rConfig(t), &runtimebundle.BuildOptions{
			PluginRegistry: bf802rRegistry(t),
			Production:     bf802rProduction(nil),
		})
		ex := cand.Executor()
		if ex.AttemptControl != nil {
			t.Fatal("an assembly without the attachment must leave the executor port nil")
		}
		// The legacy adapter shape performs no prepared-send step at all: with no
		// carried control the request is served exactly as before.
		bf802rInstallBackend(ex, opens, 0)
		if err := bf802rExecute(t, ex); err != nil {
			t.Fatalf("legacy served request err=%v, want the pre-FS1 behavior unchanged", err)
		}
		if got := opens.Load(); got != 1 {
			t.Fatalf("provider opens=%d, want exactly one", got)
		}
	})
}

// bf802rConfig is the minimal served configuration this seam needs.
func bf802rConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Server:      config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:     config.RoutingConfig{DefaultRoute: bf802rBackendID + ":" + bf802rModelID, MaxAttempts: 1},
		Continuity:  config.ContinuityConfig{InMemory: true, Store: "memory"},
		Diagnostics: config.DiagnosticsConfig{SharedSecret: strings.Repeat("s", 12)},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{Kind: "carriage-stub", ID: bf802rBackendID, Enabled: true, Config: yaml.Node{}}},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

// bf802rRegistry registers the stub factory instance the configuration names.
func bf802rRegistry(t *testing.T) *pluginreg.Registry {
	t.Helper()
	reg := pluginreg.NewRegistry()
	if err := reg.RegisterBackend("carriage-stub", func(yaml.Node, *http.Client, pluginreg.BackendFactoryDeps) (execbackend.Backend, error) {
		return execbackend.Backend{
			Caps:            aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			BackendPrefixes: []string{bf802rBackendID},
			ModelInventory:  testModelInventory(),
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return reg
}

// bf802rProduction is the monetary production seam the public assembly fills.
func bf802rProduction(control billingport.AttemptControl) runtimebundle.ProductionOptions {
	return runtimebundle.ProductionOptions{
		BillingCreditGate:        bf802rGate{},
		BillingExposureAdmission: bf802rAdmission{},
		BillingTerminalUsageSink: bf802rSink{},
		BillingIdentity: coreruntime.BillingIdentity{
			AccountID: func(context.Context, aipapi.Call) string { return bf802rAccountID },
			StoreID:   func(context.Context) string { return bf802rStoreID },
		},
		BillingAttemptControl: control,
	}
}

// bf802rInstallBackend replaces the stub's open with one that performs the
// adapter-side prepared-send step, exactly like a declaring adapter.
func bf802rInstallBackend(ex *coreruntime.Executor, opens *bf802rOpens, version uint32) {
	ex.Backends = map[string]execbackend.Backend{
		bf802rBackendID: {
			Caps:                          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps:                 aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{Operation: aipapi.OperationOpenAIChatCompletions, Modes: []aipapi.TransportMode{aipapi.TransportModeStreaming}}),
			EnforcesMaxOutputTokens:       true,
			PreparedSendAccountingVersion: version,
			Open: func(ctx context.Context, _ aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opens.Add(1)
				if version == 0 {
					// Legacy adapter: no prepared-send step, no owner required.
					return aipapi.NewFixedEventStream([]aipapi.Event{
						{Kind: aipapi.EventResponseStarted},
						{Kind: aipapi.EventResponseFinished},
					}), nil
				}
				receipt, err := sdkbilling.BeforePreparedSend(ctx, sdkbilling.PreparedSendInput{
					Backend:              cand.Primary.Backend,
					Model:                cand.Primary.Model,
					EconomicProfileID:    bf802rProfileID,
					RequestDigest:        bf802rDigest,
					InputCeiling:         economics.RouteOutputBound{Tokens: 32, Present: true},
					CatalogOutputCeiling: economics.RouteOutputBound{Tokens: 64, Present: true},
					TransmittedOutputCap: economics.RouteOutputBound{Tokens: 16, Present: true},
					OutputCapEnforced:    true,
					Multiplicity:         1,
					ProviderAccountRef:   bf802rProvider,
				})
				if err != nil {
					return nil, err
				}
				if receipt.Token == "" {
					return nil, errors.New("no prepared-send owner is attached")
				}
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
}

// bf802rDigest is a literal request digest (64 hex characters).
const bf802rDigest = "6f2a1c4d0b7e9f38a51d2c6b8e4f7091a3b5c7d9e1f20304050607080910a1b1"

// bf802rExecute drives one canonical request through the served executor.
func bf802rExecute(t *testing.T, ex *coreruntime.Executor) error {
	t.Helper()
	maxOut := 16
	ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{
		SubjectKind: scope.SubjectHuman,
		PrincipalID: scope.Known(bf802rAccountID),
		TenantID:    scope.Known("tenant-bf802r"),
		Origin:      scope.OriginClient,
	})
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Route:      aipapi.RouteIntent{Selector: bf802rBackendID + ":" + bf802rModelID},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "carriage probe"}}}},
		Options:    aipapi.GenerationOptions{MaxOutputTokens: &maxOut},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
	})
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	for {
		_, recvErr := stream.Recv(ctx)
		if errors.Is(recvErr, io.EOF) {
			return nil
		}
		if recvErr != nil {
			return recvErr
		}
	}
}

// bf802rControl is the deterministic neutral attempt-control double. It records
// the trusted facts the runtime hands to the port and evaluates no money.
type bf802rControl struct {
	mu         sync.Mutex
	registers  int
	authorizes int
	seq        int64
}

var _ billingport.AttemptControl = (*bf802rControl)(nil)

func (c *bf802rControl) Authorize(_ context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	c.mu.Lock()
	c.authorizes++
	c.seq++
	grant := fmt.Sprintf("grant-bf802r-%d", c.seq)
	c.mu.Unlock()
	return billingport.AttemptAuthorizationResult{
		GrantID: grant, Fresh: true, Epoch: 1, FundingVersion: 1,
		Send: billingport.AttemptSendIdentity{
			StoreID: in.Subject.StoreID, AccountID: in.AccountID,
			CallID: in.Subject.BillingCallID, BLegID: in.Subject.BLegID,
			SendOrdinal: in.SendOrdinal, MaterialID: "material-bf802r",
			RequestDigest: in.RequestDigest, GrantID: grant,
			State: "authorized_unknown", ProviderAccountRef: in.ProviderAccountRef,
		},
	}, nil
}

func (c *bf802rControl) RegisterWork(_ context.Context, _ billingport.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
	c.mu.Lock()
	c.registers++
	c.mu.Unlock()
	return func() {}, nil
}

func (*bf802rControl) SealCall(context.Context, billingport.FundingCallSealInput) error { return nil }

func (*bf802rControl) RecordDisposition(context.Context, billingport.SendDispositionInput) error {
	return nil
}

func (c *bf802rControl) counts() (registers, authorizes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registers, c.authorizes
}

// bf802rOpens counts provider opens this row's executor performed.
type bf802rOpens struct {
	mu   sync.Mutex
	open int
}

func (o *bf802rOpens) Add(_ int) {
	o.mu.Lock()
	o.open++
	o.mu.Unlock()
}

func (o *bf802rOpens) Load() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.open
}

// bf802rGate, bf802rAdmission and bf802rSink are the minimal monetary ports the
// served executor requires; they decide nothing about money.
type bf802rGate struct{}

func (bf802rGate) Check(context.Context, string) error { return nil }

type bf802rAdmission struct{}

func (bf802rAdmission) Admit(_ context.Context, in coreruntime.BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	return billingport.CallExposure{
		AccountID: bf802rAccountID,
		CallID:    in.CallID,
		AttemptExposure: billingport.AttemptExposureHandle{
			StoreID: bf802rStoreID, BillingCallID: in.CallID,
			ExposureID: "exposure-bf802r", QuoteID: "quote-bf802r",
		},
		Status: billingport.ExposureOpen,
	}, nil
}

type bf802rSink struct{}

func (bf802rSink) AppendCall(context.Context, usageevidence.CallUsageRecord) error { return nil }

func (bf802rSink) AppendLeg(context.Context, usageevidence.CallLegUsageRecord) error { return nil }

// StartOwnedResources and Close are the binding-owned lifecycle the process
// boundary starts once for a complete external monetary binding.
func (bf802rSink) StartOwnedResources(context.Context) error { return nil }

func (bf802rSink) Close() error { return nil }
