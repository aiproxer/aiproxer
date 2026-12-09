package runtimehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"gopkg.in/yaml.v3"
)

func TestProcessPolicyOpaqueReload(t *testing.T) {
	body := func(revision int, nativeID string) []byte {
		return fmt.Appendf(nil, `enterprise_limits: {revision: &revision %d}
plugins:
  backends:
    - id: inventory
      kind: custom-openai-compatible
      enabled: true
      config:
        backend_prefix: inventory
        base_url: http://127.0.0.1:9/v1
        models:
          source: inline
          items:
            - canonical_id: inventory/model
              native_id: %s
`, revision, nativeID)
	}
	loader := FuncEffectiveLoader(func(ctx context.Context, raw []byte) (*config.EffectiveConfig, error) {
		return config.LoadEffective(ctx, raw, config.LoadEffectiveOptions{Capabilities: config.CapabilitySet{config.CapabilityLiveLimits: true}})
	})
	nativeID := func(t *testing.T, cfg *config.Config) string {
		t.Helper()
		backend := cfg.Plugins.Backends[0]
		decoded, err := config.DecodeCompatibleModeConfig(backend.InstanceID(), backend.FactoryID(), backend.Config)
		if err != nil || len(decoded.Models.Items) != 1 {
			t.Fatalf("decode inventory: %v", err)
		}
		return decoded.Models.Items[0].NativeID
	}
	for _, tc := range []struct {
		name, before, after string
		revision            int
		category            sdkreload.ResultCategory
		reason              string
		wantNative          string
		wantRevision        int
		wantCompiles        int
	}{
		{"mixed_scalar_value", "01", "1", 2, sdkreload.ResultInvalid, "policy_mixed_reload", "01", 1, 0},
		{"ordinary_scalar_value", "01", "1", 1, sdkreload.ResultPublished, configreload.StagePublish, "1", 1, 1},
		{"mixed_scalar_tag", "!fixture 01", "!!str 01", 2, sdkreload.ResultInvalid, "policy_mixed_reload", "01", 1, 0},
		{"mixed_alias_target", "*revision", "*revision", 2, sdkreload.ResultInvalid, "policy_mixed_reload", "1", 1, 0},
		{"comment_and_policy", "01", "01 # presentation only", 2, sdkreload.ResultPublished, processPolicyReason, "01", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, changed := body(1, tc.before), body(tc.revision, tc.after)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, initial, 0o600); err != nil {
				t.Fatal(err)
			}
			src, err := configsource.NewFixedSource(path, 0)
			if err != nil {
				t.Fatal(err)
			}
			snap, _, err := src.ReadStable(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			activeSource, owner := snap.TakeBaseline()
			t.Cleanup(func() { _ = owner.Close(context.Background()) })
			active, err := loader.LoadEffective(t.Context(), initial)
			if err != nil {
				t.Fatal(err)
			}
			mgr := NewManager(4, nil)
			gen := mgr.PrepareRequestPlane("startup", newRunnerFakePlane(nil))
			if err := mgr.Publish(gen); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.ShutdownDetached(context.Background()) })
			liveRevision, compiles := 1, 0
			var compiled *config.Config
			coord, err := NewCoordinator(CoordinatorDeps{
				Source: src, Loader: loader, Manager: mgr, ActiveEffective: active, ActiveSource: activeSource, ActiveSourceOwner: owner,
				Compile: FuncCompiler(func(_ context.Context, cfg *config.Config, _ map[string]int) (PublishedRequestPlane, error) {
					compiles++
					compiled = cfg
					return newRunnerFakePlane(nil), nil
				}),
				PreparePolicy: func(_ context.Context, node yaml.Node) (func(), error) {
					var policy struct {
						Revision int `yaml:"revision"`
					}
					if err := node.Decode(&policy); err != nil {
						return nil, err
					}
					if policy.Revision == liveRevision {
						return nil, nil
					}
					return func() { liveRevision = policy.Revision }, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				coord.BeginShutdown()
				_ = coord.WaitForIdle(context.Background())
			})
			if err := os.WriteFile(path+".next", changed, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".next", path); err != nil {
				t.Fatal(err)
			}
			trigger := sdkreload.Trigger{Kind: sdkreload.TriggerAPI}
			res := coord.Reload(t.Context(), trigger)
			if res.Category != tc.category || res.ReasonCategory != tc.reason {
				t.Errorf("reload = %+v; want %s/%s", res, tc.category, tc.reason)
			}
			if liveRevision != tc.wantRevision || compiles != tc.wantCompiles || (mgr.Active() != gen) != (tc.wantCompiles > 0) {
				t.Errorf("revision=%d compiles=%d generation=%d; want revision=%d compiles=%d", liveRevision, compiles, mgr.Active().ID(), tc.wantRevision, tc.wantCompiles)
			}
			state := coord.state.ActiveInput(trigger, 0, mgr.Active().ID())
			if tc.category == sdkreload.ResultInvalid {
				if state.ActiveEffective != active || !sameActiveSource(state.ActiveSource, activeSource) {
					t.Fatal("mixed edit advanced the accepted baseline")
				}
			} else if sameActiveSource(state.ActiveSource, activeSource) {
				t.Fatal("successful edit did not adopt the replacement source")
			}
			if got := nativeID(t, state.ActiveEffective.Config); got != tc.wantNative {
				t.Errorf("accepted inventory native_id=%q, want %q", got, tc.wantNative)
			}
			if tc.wantCompiles > 0 && compiled != nil {
				if got := nativeID(t, compiled); got != tc.wantNative {
					t.Errorf("compiled inventory native_id=%q, want %q", got, tc.wantNative)
				}
			}
		})
	}
}

// A comment is presentation only. Every opaque config node is compared by
// effective node content, while the root policy subtree stays outside the
// non-policy comparison. This keeps a policy edit with comment-only opaque
// changes on the process-publication path.
func TestSameNonPolicyConfigIgnoresOpaqueComments(t *testing.T) {
	node := func(t *testing.T, body string) yaml.Node {
		t.Helper()
		var raw yaml.Node
		if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
			t.Fatal(err)
		}
		return *raw.Content[0]
	}
	row := func(id string, cfg yaml.Node) config.PluginConfig {
		return config.PluginConfig{ID: id, Kind: "fixture", Config: cfg}
	}
	a := &config.Config{
		NativeAPIs:    node(t, "openai_batch: {enabled: false} # one"),
		HostAdmission: node(t, "edge: {max: 1} # one"),
		RuntimePolicy: node(t, "policy: {revision: 1} # one"),
	}
	b := &config.Config{
		NativeAPIs:    node(t, "openai_batch: {enabled: false} # two"),
		HostAdmission: node(t, "edge: {max: 1} # two"),
		RuntimePolicy: node(t, "policy: {revision: 2} # two"),
	}
	for _, group := range []string{"frontends", "backends", "features"} {
		rowA, rowB := row(group, node(t, "setting: {value: 1} # one")), row(group, node(t, "setting: {value: 1} # two"))
		switch group {
		case "frontends":
			a.Plugins.Frontends, b.Plugins.Frontends = []config.PluginConfig{rowA}, []config.PluginConfig{rowB}
		case "backends":
			a.Plugins.Backends, b.Plugins.Backends = []config.PluginConfig{rowA}, []config.PluginConfig{rowB}
		case "features":
			a.Plugins.Features, b.Plugins.Features = []config.PluginConfig{rowA}, []config.PluginConfig{rowB}
		}
	}
	same, err := sameNonPolicyConfig(&config.EffectiveConfig{Config: a}, &config.EffectiveConfig{Config: b})
	if err != nil || !same {
		t.Fatalf("comment-only opaque change = same=%t err=%v", same, err)
	}
	b.Plugins.Backends[0].Config = node(t, "setting: {value: 2} # two")
	same, err = sameNonPolicyConfig(&config.EffectiveConfig{Config: a}, &config.EffectiveConfig{Config: b})
	if err != nil || same {
		t.Fatalf("real opaque value change = same=%t err=%v", same, err)
	}
}

type countedPolicySource struct {
	*configsource.FixedSource
	reads atomic.Int64
}

func (s *countedPolicySource) ReadStable(ctx context.Context, active *configsource.ActiveSourceVersion) (configsource.SourceSnapshot, configsource.AtomicResult, error) {
	s.reads.Add(1)
	return s.FixedSource.ReadStable(ctx, active)
}

func TestProcessPolicyFileAPIProvenanceAndPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := func(policy int) []byte { return fmt.Appendf(nil, "enterprise_limits: {revision: %d}\n", policy) }
	if err := os.WriteFile(path, body(1), 0o600); err != nil {
		t.Fatal(err)
	}
	fixed, err := configsource.NewFixedSource(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	source := &countedPolicySource{FixedSource: fixed}
	snap, _, err := source.ReadStable(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	activeSource, owner := snap.TakeBaseline()
	if activeSource.HandleIdentity.Platform == "linux" && !activeSource.RequiresLease() {
		t.Fatal("ext4 scratch required")
	}
	load := FuncEffectiveLoader(func(ctx context.Context, raw []byte) (*config.EffectiveConfig, error) {
		return config.LoadEffective(ctx, raw, config.LoadEffectiveOptions{Capabilities: config.CapabilitySet{config.CapabilityLiveLimits: true}})
	})
	eff, err := load.LoadEffective(t.Context(), body(1))
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(4, nil)
	plane := newRunnerFakePlane(nil)
	gen := mgr.PrepareRequestPlane("startup", plane)
	if err := mgr.Publish(gen); err != nil {
		t.Fatal(err)
	}
	var compiled atomic.Int64
	var live atomic.Int64
	live.Store(1)
	baseline := int64(1)
	var hold *runnerStageGate
	c, err := NewCoordinator(CoordinatorDeps{
		Source: source, Loader: load, Manager: mgr, ActiveSource: activeSource, ActiveSourceOwner: owner, ActiveEffective: eff,
		Compile: FuncCompiler(func(context.Context, *config.Config, map[string]int) (PublishedRequestPlane, error) {
			compiled.Add(1)
			return newRunnerFakePlane(nil), nil
		}),
		PreparePolicy: func(ctx context.Context, node yaml.Node) (func(), error) {
			var file struct {
				Revision int64 `yaml:"revision"`
			}
			if err := node.Decode(&file); err != nil {
				return nil, err
			}
			if hold != nil {
				if err := hold.Hold(ctx); err != nil {
					return nil, err
				}
			}
			if file.Revision == baseline {
				return nil, nil
			}
			if live.Load() != baseline && file.Revision != live.Load() {
				return nil, errors.New("conflict")
			}
			return func() { baseline = file.Revision; live.Store(file.Revision) }, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		c.BeginShutdown()
		_ = c.WaitForIdle(context.Background())
		_ = mgr.ShutdownDetached(context.Background())
	}()
	lease, ok := mgr.Acquire()
	if !ok {
		t.Fatal("missing active lease")
	}
	defer lease.Release()
	bound := withRequestBinding(t.Context(), newRequestBinding(lease))
	trigger := sdkreload.Trigger{Kind: sdkreload.TriggerAPI}
	atomicReplace := func(raw []byte) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, body(9), 0o600); err != nil {
		t.Fatal(err)
	}
	failed := c.Reload(t.Context(), trigger)
	if failed.Category != sdkreload.ResultSourceIntegrity {
		t.Fatalf("source integrity failure = %+v", failed)
	}
	reads := source.reads.Load()
	if res, err := c.PolicyCommand(bound, func(context.Context) (func(), error) { return func() { live.Store(2) }, nil }); err != nil || res.Category != sdkreload.ResultPublished || res.PreviousGeneration != gen.ID() {
		t.Fatalf("API publish: %+v %v", res, err)
	}
	if res, err := c.PolicyCommand(bound, func(context.Context) (func(), error) { return nil, nil }); err != nil || res.Category != sdkreload.ResultNoop {
		t.Fatalf("API noop: %+v %v", res, err)
	}
	st := c.Status()
	if source.reads.Load() != reads || st.SourceIntegrity != "failed" || !st.ControlDegraded || st.LastFailure.AttemptID != failed.AttemptID || baseline != 1 {
		t.Fatalf("API changed file state: %+v", st)
	}
	atomicReplace(body(3))
	if res := c.Reload(t.Context(), trigger); res.Category != sdkreload.ResultInvalid || c.Status().SourceIntegrity != "failed" {
		t.Fatalf("conflict healed file: %+v", res)
	}
	atomicReplace(body(2))
	reconciled := c.Reload(t.Context(), trigger)
	if reconciled.Category != sdkreload.ResultPublished || reconciled.ReasonCategory != processPolicyReason || mgr.Active() != gen || baseline != 2 || c.Status().SourceIntegrity != "ok" || !c.Status().ControlDegraded {
		t.Fatalf("reconciliation: %+v status=%+v", reconciled, c.Status())
	}
	if res := c.Reload(t.Context(), trigger); res.Category != sdkreload.ResultNoop || c.Status().ControlDegraded {
		t.Fatalf("validated file noop: %+v", res)
	}
	for _, entry := range c.Status().History {
		if entry.ReasonCategory == processPolicyReason && entry.CandidateGeneration != 0 {
			t.Fatal("process commit claimed new generation")
		}
	}
	hold = newRunnerStageGate()
	atomicReplace(body(4))
	done := make(chan sdkreload.Result, 1)
	go func() { done <- c.Reload(t.Context(), trigger) }()
	hold.WaitEnter(t)
	if pin, ok := mgr.Acquire(); !ok {
		t.Fatal("blocked compiler stalled acquisition")
	} else {
		pin.Release()
	}
	if res, err := c.PolicyCommand(bound, func(context.Context) (func(), error) { panic("busy writer entered") }); err != nil || res.Category != sdkreload.ResultBusy {
		t.Fatalf("API/file exclusion: %+v %v", res, err)
	}
	c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP})
	hold.Release()
	select {
	case res := <-done:
		if res.Category != sdkreload.ResultPublished || live.Load() != 4 || mgr.Active() != gen || compiled.Load() != 0 {
			t.Fatalf("held reload: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not finish")
	}
	if c.Status().LastResult.Category != sdkreload.ResultNoop {
		t.Fatal("coalesced HUP was not a new file attempt")
	}
	// An API edit owns a host context even after the client gives up.
	clientCtx, cancel := context.WithCancel(bound)
	cancel()
	if res, err := c.PolicyCommand(clientCtx, func(ctx context.Context) (func(), error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return func() { live.Store(5) }, nil
	}); err != nil || res.Category != sdkreload.ResultPublished || live.Load() != 5 {
		t.Fatalf("accepted edit inherited client cancellation: %+v %v", res, err)
	}
	apiGate := newRunnerStageGate()
	go func() {
		res, _ := c.PolicyCommand(bound, func(ctx context.Context) (func(), error) {
			if err := apiGate.Hold(ctx); err != nil {
				return nil, err
			}
			return func() { live.Store(6) }, nil
		})
		done <- res
	}()
	apiGate.WaitEnter(t)
	reads = source.reads.Load()
	if got := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP}); got.Category != sdkreload.ResultBusy {
		t.Fatal(got)
	}
	apiGate.Release()
	select {
	case res := <-done:
		if res.Category != sdkreload.ResultPublished || live.Load() != 6 {
			t.Fatal(res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("API attempt did not finish")
	}
	if source.reads.Load() != reads+1 || c.Status().LastResult.Category != sdkreload.ResultNoop {
		t.Fatal("coalesced API follow-up did not read the file")
	}
	shutdownGate := newRunnerStageGate()
	go func() {
		res, _ := c.PolicyCommand(bound, func(ctx context.Context) (func(), error) {
			_ = shutdownGate.Hold(ctx)
			return func() { live.Store(7) }, nil // A preparation may return late.
		})
		done <- res
	}()
	shutdownGate.WaitEnter(t)
	c.BeginShutdown()
	select {
	case res := <-done:
		if res.Category != sdkreload.ResultCanceled || live.Load() != 6 {
			t.Fatalf("late publication: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not join preparation")
	}
	if err := c.WaitForIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
}
