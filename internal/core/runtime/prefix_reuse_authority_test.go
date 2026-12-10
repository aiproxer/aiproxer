package runtime

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/modelview"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/osidentity"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func prefixSessionForScope(ctx context.Context, t *testing.T, f *prefixFixture) aipapi.SessionRef {
	t.Helper()
	prep, err := f.e.PrepareSecureSession(ctx, SecureSessionPrepInput{})
	if err != nil {
		t.Fatal(err)
	}
	br, err := prep.ExecuteBeginTurn(prep.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = prep.ResolveALeg(prep.Context(), br.Record.ALegID); err != nil {
		t.Fatal(err)
	}
	return aipapi.SessionRef{AuthoritativeSessionID: string(br.Record.SessionID), ResumeToken: string(br.Response.ResumeToken), ALegID: br.Record.ALegID}
}

func TestPrefixReuse_TenantAuthority(t *testing.T) {
	for _, name := range []string{"unknown-tenant", "unknown-tenant-local-mode", "known-tenant", "local", "local-disabled", "local-other-id", "local-other-issuer", "local-other-auth", "unknown-principal"} {
		t.Run(name, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			cfg := ExecutorConfig{Core: f.e.CoreRuntime, Security: f.e.SecurityRuntime, Routing: f.e.RoutingRuntime, Extension: f.e.ExtensionRuntime}
			cfg.Security.SyntheticLocalPrincipal = name != "unknown-tenant" && name != "known-tenant" && name != "local-disabled"
			f.e = NewExecutor(cfg)
			v := scope.PrincipalScopeView{Origin: scope.OriginClient, SubjectKind: scope.SubjectHuman, PrincipalID: scope.Known("authenticated-user"), AuthMethod: scope.Known("oidc"), SafeClaims: map[string]string{"issuer": "trusted-issuer"}}
			switch name {
			case "known-tenant":
				v.TenantID = scope.Known("authenticated-tenant")
			case "local", "local-disabled", "local-other-id", "local-other-issuer", "local-other-auth":
				v = localSyntheticScopeForRuntime()
				switch name {
				case "local-other-id":
					v.PrincipalID = scope.Known("other-local")
				case "local-other-issuer":
					v.SafeClaims["issuer"] = "other"
				case "local-other-auth":
					v.AuthMethod = scope.Known("oidc")
				}
			case "unknown-principal":
				v.PrincipalID.Known = false
				v.TenantID = scope.Known("authenticated-tenant")
			}
			ctx := scope.WithScope(f.ctx, v)
			s := prefixSessionForScope(ctx, t, f)
			f.touches.Store(0)
			r, ctx := f.request(ctx, s, prefixReferenceSelector)
			p, ok := r.probe(ctx, s, prefixReferenceSelector)
			want := name == "known-tenant" || name == "local"
			if ok != want || ok && !p.valid(ctx) {
				t.Fatalf("lookup=%v want=%v", ok, want)
			}
			if f.touches.Load() != 0 || f.opens.Load() != 0 {
				t.Fatal("probe admitted effects")
			}
			stream, err := f.e.Execute(ctx, prefixCall(s, prefixReferenceSelector))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = aipapi.Collect(ctx, stream); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.takeReceipt(ctx); ok != want {
				t.Fatalf("publication=%v want=%v", ok, want)
			}
			if f.touches.Load() != 1 || f.opens.Load() != 1 {
				t.Fatal("ordinary authenticated execution changed")
			}
		})
	}
}

func TestPrefixReuse_StockLocalNoOpIdentityBoundary(t *testing.T) {
	decision, err := (coreauth.LocalNoOpAuthenticator{OS: &osidentity.Provider{}}).Authenticate(t.Context(), sdkauth.InboundCallMeta{})
	if err != nil {
		t.Fatal(err)
	}
	built, err := coreauth.BuildScope(coreauth.ScopeBuildInput{Decision: decision})
	if err != nil {
		t.Fatal(err)
	}
	if built.Scope.SubjectKind != scope.SubjectLocal || built.Scope.AuthMethod != scope.Known("local_noop") || !built.Scope.PrincipalID.IsKnown() || built.Principal.ID == "" || !built.Scope.TenantID.IsUnknown() || built.Scope.SafeClaims["issuer"] != "" {
		t.Fatal("stock auth did not produce the reference identity shape")
	}
	for _, name := range []string{"stock", "mode-disabled", "nonlocal-subject", "other-auth", "external-issuer", "legacy-tenant-unknown", "unknown-principal", "remote-policy-lookalike", "multiuser-policy-lookalike", "required-key-policy-lookalike", "unset-policy", "unknown-auth", "synthetic-issuer-lookalike", "nonlocal-unknown-tenant-value", "internal-origin", "known-empty-tenant"} {
		t.Run(name, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			cfg := ExecutorConfig{Core: f.e.CoreRuntime, Security: f.e.SecurityRuntime, Routing: f.e.RoutingRuntime, Extension: f.e.ExtensionRuntime}
			cfg.Security.SessionAuditPolicy = coreauth.SessionAuditPolicy{AccessMode: sdkauth.AccessSingleUser, HandlerKind: sdkauth.HandlerLocalNoop, RequiredLevel: sdkauth.LevelNone}
			v := built.Scope.Clone()
			switch name {
			case "mode-disabled":
				cfg.Security.SyntheticLocalPrincipal = false
			case "nonlocal-subject":
				v.SubjectKind = scope.SubjectHuman
			case "other-auth":
				v.AuthMethod = scope.Known("oidc")
			case "external-issuer":
				v.SafeClaims = map[string]string{"issuer": "trusted-external-issuer"}
			case "legacy-tenant-unknown":
				v.SafeClaims = map[string]string{"tenant": "claim-is-not-known-tenant-authority"}
			case "unknown-principal":
				v.PrincipalID.Known = false
			case "remote-policy-lookalike":
				cfg.Security.SessionAuditPolicy.HandlerKind = sdkauth.HandlerRemote
			case "multiuser-policy-lookalike":
				cfg.Security.SessionAuditPolicy.AccessMode = sdkauth.AccessMultiUser
			case "required-key-policy-lookalike":
				cfg.Security.SessionAuditPolicy.RequiredLevel = sdkauth.LevelAPIKey
			case "unset-policy":
				cfg.Security.SessionAuditPolicy = coreauth.SessionAuditPolicy{}
			case "unknown-auth":
				v.AuthMethod.Known = false
			case "synthetic-issuer-lookalike":
				v.SafeClaims = map[string]string{"issuer": syntheticLocalPrincipalIssuer}
			case "nonlocal-unknown-tenant-value":
				v.SubjectKind = scope.SubjectHuman
				v.AuthMethod = scope.Known("oidc")
				v.TenantID = scope.Value{Value: "not-known", Known: false}
			case "internal-origin":
				v.Origin = scope.OriginInternal
			case "known-empty-tenant":
				cfg.Security.SyntheticLocalPrincipal = false
				cfg.Security.SessionAuditPolicy = coreauth.SessionAuditPolicy{AccessMode: sdkauth.AccessMultiUser, HandlerKind: sdkauth.HandlerRemote, RequiredLevel: sdkauth.LevelAPIKey}
				v.SubjectKind = scope.SubjectHuman
				v.AuthMethod = scope.Known("oidc")
				v.TenantID = scope.Known("")
				v.SafeClaims = map[string]string{"issuer": "trusted-external-issuer", "tenant": "must-not-win"}
			}
			f.e = NewExecutor(cfg)
			ctx := scope.WithScope(f.ctx, v)
			session := prefixSessionForScope(ctx, t, f)
			before, err := f.mem.LoadByALegID(ctx, session.ALegID)
			if err != nil {
				t.Fatal(err)
			}
			f.touches.Store(0)
			r, ctx := f.request(ctx, session, prefixReferenceSelector)
			proof, ok := r.probe(ctx, session, prefixReferenceSelector)
			want := name == "stock" || name == "known-empty-tenant"
			if ok != want || ok && !proof.valid(ctx) {
				t.Errorf("lookup=%v want=%v", ok, want)
			}
			if f.touches.Load() != 0 || f.opens.Load() != 0 || f.gate.calls.Load() != 1 {
				t.Fatal("probe caused turn effects/readiness")
			}
			after, err := f.mem.LoadByALegID(ctx, session.ALegID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("probe changed session record")
			}
			if ok && name == "stock" && (proof.key.owner.Issuer != "" || proof.key.owner.Tenant != "" || proof.key.owner.ID != built.Principal.ID) {
				t.Fatal("proof replaced actual identity")
			}
			if ok && name == "known-empty-tenant" && proof.key.owner.Tenant != "" {
				t.Fatal("legacy tenant claim overrode explicit known-empty")
			}
			stream, err := f.e.Execute(ctx, prefixCall(session, prefixReferenceSelector))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = aipapi.Collect(ctx, stream); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.takeReceipt(ctx); ok != want {
				t.Errorf("receipt=%v want=%v", ok, want)
			}
			if f.touches.Load() != 1 || f.opens.Load() != 1 {
				t.Fatal("ordinary session/backend execution changed")
			}
		})
	}
}

func TestPrefixReuse_SameWireModelRetainsLogicalAndNativeIdentity(t *testing.T) {
	for _, component := range []string{"logical", "native"} {
		t.Run(component, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			view := modelregistry.EmptyBoundView()
			selector := prefixReferenceSelector
			origins := []routing.RouteOrigin{routing.RouteOriginDefault, routing.RouteOriginExplicit}
			if component == "logical" {
				registry := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: []modelregistry.BackendInventory{{
					BackendID: "capacity", Kind: "custom-openai-legacy-compatible", BackendPrefixes: []string{"capacity"}, Provider: modelinventory.StaticProvider{Source: modelinventory.SourceStaticInline, Models: []modelinventory.Model{
						{CanonicalID: "vendor/one", NativeID: "capacity-model"},
						{CanonicalID: "vendor/two", NativeID: "capacity-model"},
					}},
				}}})
				if err := registry.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				view = registry.BoundView()
				selector = "capacity:vendor/one"
				aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{{Pattern: "^capacity:vendor/one$", Replacement: "capacity:vendor/two"}})
				if err != nil {
					t.Fatal(err)
				}
				cfg := ExecutorConfig{Core: f.e.CoreRuntime, Security: f.e.SecurityRuntime, Routing: f.e.RoutingRuntime, Extension: f.e.ExtensionRuntime}
				cfg.Routing.SelectorAliases = aliases
				f.e = NewExecutor(cfg)
				origins[0] = routing.RouteOriginNamedModel
			}
			ctx := modelregistry.WithBoundView(f.ctx, view)
			ctx = routing.WithNativeModelResolver(ctx, view)
			ctx = modelview.WithIdentity(ctx, modelview.Derive(7, "synthetic-config", view.Generation(), ""))
			ctx = routing.WithDefaultRouteBindings(ctx, routing.DefaultRouteBindings{{Backend: "capacity", Model: "capacity-model", Native: "capacity-model"}})
			base := f.e.Backends["capacity"]
			f.e.Backends["capacity"] = execbackend.Backend{Caps: base.Caps, Open: func(ctx context.Context, call aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				if candidate.Primary.Backend != "capacity" || candidate.Primary.Model != "capacity-model" {
					t.Errorf("unexpected actual backend/wire model: %+v", candidate.Primary)
				}
				return base.Open(ctx, call, candidate)
			}}
			var keys []prefixScopeKey
			for i, origin := range origins {
				requestCtx := routing.WithRouteOrigin(ctx, origin)
				r, requestCtx := f.request(requestCtx, f.session, selector)
				proof, ok := r.probe(requestCtx, f.session, selector)
				if !ok {
					t.Fatal("probe miss")
				}
				stream, err := f.e.Execute(requestCtx, prefixCall(f.session, selector))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = aipapi.Collect(requestCtx, stream); err != nil {
					t.Fatal(err)
				}
				receipt, ok := r.takeReceipt(requestCtx)
				if !ok || receipt.key != proof.key {
					t.Fatal("actual turn did not confirm the same prepared route")
				}
				keys = append(keys, receipt.key)
				if proof.valid(routing.WithRouteOrigin(requestCtx, origins[1-i])) {
					t.Fatal("changed logical/native route left proof usable")
				}
			}
			if keys[0] == keys[1] {
				t.Fatal("same wire model lost distinct logical/native route identity")
			}
		})
	}
}

func TestPrefixReuse_ConfirmationMatchesPreparedRoute(t *testing.T) {
	for _, change := range []string{"none", "backend", "logical-model", "native-model"} {
		t.Run(change, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			ctx := routing.WithNativeModelResolver(f.ctx, modelregistry.EmptyBoundView())
			ctx = routing.WithRouteOrigin(ctx, routing.RouteOriginDefault)
			ctx = routing.WithDefaultRouteBindings(ctx, routing.DefaultRouteBindings{{Backend: "capacity", Model: "capacity-model", Native: "capacity-model"}})
			r, ctx := f.request(ctx, f.session, prefixReferenceSelector)
			proof, ok := r.probe(ctx, f.session, prefixReferenceSelector)
			if !ok {
				t.Fatal("probe miss")
			}
			r.actual = &prefixTurnReceipt{request: r, key: proof.key, deadline: proof.deadline}
			primary := routing.Primary{Backend: "capacity", Model: "capacity-model", NativeModel: "capacity-model"}
			switch change {
			case "backend":
				primary.Backend = "other"
			case "logical-model":
				primary.Model = "other"
			case "native-model":
				primary.NativeModel = ""
			}
			plan := &routePlanState{routeFacts: routeFacts{sel: &routing.Selector{Alternatives: []routing.FailoverAlt{{Primary: &primary}}}}}
			prefixReuseConfirm(ctx, f.e, &preparedRequest{call: prefixCall(f.session, prefixReferenceSelector)}, plan)
			if _, ok := r.takeReceipt(ctx); ok != (change == "none") {
				t.Fatalf("prepared route change %q publication=%v", change, ok)
			}
		})
	}
}

func TestPrefixReuse_EffectiveBackendRoutesMustNotAlias(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{{Pattern: "^capacity:capacity-model$", Replacement: "other:capacity-model"}})
	if err != nil {
		t.Fatal(err)
	}
	var opened atomic.Value
	base := f.e.Backends["capacity"]
	for _, backend := range []string{"capacity", "other"} {
		f.e.Backends[backend] = execbackend.Backend{Caps: base.Caps, Open: func(ctx context.Context, c aipapi.Call, a routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opened.Store(a.Primary.Backend)
			return base.Open(ctx, c, a)
		}}
	}
	cfg := ExecutorConfig{Core: f.e.CoreRuntime, Security: f.e.SecurityRuntime, Routing: f.e.RoutingRuntime, Extension: f.e.ExtensionRuntime}
	cfg.Routing.SelectorAliases = aliases
	f.e = NewExecutor(cfg)
	var proofs []prefixScopeProof
	var receipts []prefixTurnReceipt
	for i, origin := range []routing.RouteOrigin{routing.RouteOriginNamedModel, routing.RouteOriginExplicit} {
		ctx := routing.WithRouteOrigin(f.ctx, origin)
		r, ctx := f.request(ctx, f.session, prefixReferenceSelector)
		p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
		if !ok {
			t.Fatal("expected real positive profile")
		}
		proofs = append(proofs, p)
		stream, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = aipapi.Collect(ctx, stream); err != nil {
			t.Fatal(err)
		}
		want := []string{"capacity", "other"}[i]
		if opened.Load() != want {
			t.Fatalf("actual backend=%v want=%s", opened.Load(), want)
		}
		receipt, ok := r.takeReceipt(ctx)
		if !ok {
			t.Fatal("expected receipt on successful ordinary turn")
		}
		receipts = append(receipts, receipt)
		if receipt.key != p.key {
			t.Fatal("receipt did not confirm the lookup route")
		}
	}
	if proofs[0].key == proofs[1].key || receipts[0].key == receipts[1].key {
		t.Fatal("distinct actual backend routes share lookup and publication scope identity")
	}

	for _, validateFirst := range []bool{false, true} {
		ctx := routing.WithRouteOrigin(f.ctx, routing.RouteOriginNamedModel)
		r, ctx := f.request(ctx, f.session, prefixReferenceSelector)
		p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
		if !ok {
			t.Fatal("probe miss")
		}
		ctx = routing.WithRouteOrigin(ctx, routing.RouteOriginExplicit)
		if validateFirst && p.valid(ctx) {
			t.Fatal("origin-dependent changed backend left prior proof usable")
		}
		stream, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = aipapi.Collect(ctx, stream); err != nil {
			t.Fatal(err)
		}
		if opened.Load() != "other" {
			t.Fatal("ordinary origin-dependent route changed")
		}
		if _, ok := r.takeReceipt(ctx); ok {
			t.Fatal("changed effective route confirmed publication")
		}
	}
}
