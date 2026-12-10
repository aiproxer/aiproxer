package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/frontendid"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/localturn"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type liveAgentRewrite struct{}

func (liveAgentRewrite) ID() string                        { return "rewrite-agent" }
func (liveAgentRewrite) Order() int                        { return 0 }
func (liveAgentRewrite) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (liveAgentRewrite) Handle(_ context.Context, call *aipapi.Call, _ *sdkhooks.SubmitMeta) (sdkhooks.SubmitDecision, error) {
	call.Invocation.ClientUserAgent = "opencode/1.0 rewritten-ua-canary"
	return sdkhooks.SubmitDecision{}, nil
}

func TestLiveAttribution_OriginalIngressOrdinaryAndLocal(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, tc := range []struct{ name, ua, want string }{
			{"recognized", "pi-coding-agent/1.0 original-ua-canary", "pi"},
			{"missing", "", "unknown"},
			{"unrecognized", "OpenAI/JS 4.0", "unknown"},
			{"ambiguous", "pi-coding-agent/1.0 codex_cli_rs/2.0", "unknown"},
			{"invalid", "pi-coding-agent/1.0\nprivate", "unknown"},
			{"oversized", "pi-coding-agent/1.0 " + strings.Repeat("x", 513), "unknown"},
		} {
			name := "ordinary/" + tc.name
			if local {
				name = "local/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				var handlers []localturn.Handler
				if local {
					handlers = []localturn.Handler{&fakeHandler{id: "local-agent", mode: sdkhooks.FailClosed, matchFn: func(context.Context, aipapi.Call, localturn.Meta) (localturn.MatchResult, error) {
						return localturn.MatchResult{Claimed: true, Indexes: []int{0}, Reason: "test"}, nil
					}}}
				}
				ex, _, _ := newLocalExecutor(t, newFakeTagger(), handlers)
				ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{liveAgentRewrite{}}})
				ctx := execDetachedCtx(t.Context())
				ctx = frontendid.With(ctx, "actual-serving")
				ctx = execctx.WithSourceAddr(ctx, netip.MustParseAddr("::ffff:192.0.2.1"))
				ctx = scope.WithScope(ctx, scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("opaque-key-id")})
				call := &aipapi.Call{Route: aipapi.RouteIntent{Selector: "openai:gpt-4"}, Invocation: aipapi.Invocation{ClientUserAgent: tc.ua}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "private-prompt-canary"}}}}}
				pr, _, cleanup, err := ex.prepareRequest(ctx, call)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanup()
				if pr.isLocal != local {
					t.Fatalf("local=%v, want %v", pr.isLocal, local)
				}
				if local {
					defer func() {
						if err := pr.localStream.Close(); err != nil {
							t.Error(err)
						}
					}()
				}
				if pr.call.Invocation.ClientUserAgent != "opencode/1.0 rewritten-ua-canary" {
					t.Fatal("submit rewrite did not run")
				}
				call.Invocation.ClientUserAgent = "droid/9.0"
				rows := ex.lifecycleCoordinator().Snapshot()
				if len(rows) != 1 || rows[0].Frontend != "actual-serving" || rows[0].ClientIP != "192.0.2.1" || rows[0].Principal != "alice" || rows[0].Credential != "opaque-key-id" {
					t.Fatalf("serving facts: %+v", rows)
				}
				encoded, err := json.Marshal(rows)
				if err != nil {
					t.Fatal(err)
				}
				if rows[0].Agent != tc.want {
					t.Fatalf("captured agent=%q, want %q", rows[0].Agent, tc.want)
				}
				for _, secret := range []string{"original-ua-canary", "rewritten-ua-canary", "private-prompt-canary"} {
					if strings.Contains(string(encoded), secret) {
						t.Fatal("live facts retained raw UA or content")
					}
				}
			})
		}
	}
}

type blockingLocalStream struct{}

func (blockingLocalStream) Recv(ctx context.Context) (aipapi.Event, error) {
	<-ctx.Done()
	return aipapi.Event{}, ctx.Err()
}

func (blockingLocalStream) Close() error { return nil }

func TestOperatorTerminate_LocalServedStreamObservation(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	stream := &liveLocalStream{EventStream: blockingLocalStream{}, observation: coord.ObserveLocalCall("local", leglifecycle.LiveFacts{Principal: "alice"})}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := stream.Recv(ctx)
		done <- err
	}()
	var result leglifecycle.TerminationResult
	for result.Scopes == 0 {
		var err error
		if result, err = coord.TerminateLineage(ctx, "local", nil); err != nil {
			t.Fatal(err)
		}
		if ctx.Err() != nil {
			t.Fatal("local observation never matched")
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
			t.Fatalf("local Recv: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("scope-less local observation was not woken")
	}
	if rows := coord.Snapshot(); len(rows) != 0 {
		t.Fatalf("terminated local observation retained: %+v", rows)
	}
	if _, err := stream.Recv(ctx); !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
		t.Fatalf("subsequent Recv: %v", err)
	}
}
