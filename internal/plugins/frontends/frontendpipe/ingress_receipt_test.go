package frontendpipe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/stretchr/testify/require"
)

func TestIngressBoundFactsAndOriginalOperation(t *testing.T) {
	v := scope.PrincipalScopeView{PrincipalID: scope.Known("principal"), TenantID: scope.Known("tenant"), CredentialID: scope.Known("key"), Origin: scope.OriginClient}
	for _, mismatch := range []bool{false, true} {
		principal := v.Principal()
		if mismatch {
			principal.ID = "other"
		}
		ctx := httpauth.WithSatisfiedLevel(httpauth.WithPrincipal(scope.WithScope(t.Context(), v), principal), auth.LevelAPIKey)
		addr := netip.MustParseAddr("192.0.2.1")
		ctx = execctx.WithSourceAddr(ctx, addr)
		var operation context.Context
		var got usagelimit.IngressAdmissionInput
		var release int
		h := httpcontract.WithIngressAdmission(func(ctx context.Context, in usagelimit.IngressAdmissionInput) (usagelimit.IngressReceipt, error) {
			operation, got = ctx, in
			return usagelimit.IngressReceipt{Release: func() { release++ }}, nil
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bound := httpcontract.IngressAdmissionFromContext(r.Context())
			require.NotNil(t, bound)
			turn, cancel := context.WithCancel(scope.WithScope(execctx.WithSourceAddr(r.Context(), netip.MustParseAddr("192.0.2.2")), scope.PrincipalScopeView{}))
			defer cancel()
			receipt, err := bound(turn, usagelimit.IngressInference)
			require.NoError(t, err)
			require.Same(t, turn, operation)
			require.Equal(t, v, got.Scope)
			require.Equal(t, addr, got.Source)
			if mismatch {
				require.Empty(t, got.AuthLevel)
			} else {
				require.Equal(t, auth.LevelAPIKey, got.AuthLevel)
			}
			receipt.Release()
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil))
		require.Equal(t, 1, release)
	}
}

type ingressTestStream struct {
	events []aipapi.Event
	err    error
	closed bool
}

func (s *ingressTestStream) Recv(context.Context) (aipapi.Event, error) {
	if len(s.events) == 0 {
		return aipapi.Event{}, io.EOF
	}
	e := s.events[0]
	s.events = s.events[1:]
	return e, s.err
}
func (s *ingressTestStream) Close() error { s.closed = true; return s.err }

func TestIngressAcceptanceOnlyPositiveConsumedEvent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []aipapi.Event
		err    error
		want   int
	}{
		{"not_positive", []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventError}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "failed"}}, nil, 0},
		{"positive_once", []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "hello"}, {Kind: aipapi.EventTextDelta, Delta: "world"}, {Kind: aipapi.EventResponseFinished}}, nil, 1},
		{"empty_completion", []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, nil, 1},
		{"incomplete", []aipapi.Event{{Kind: aipapi.EventResponseFinished, ResponseStatus: "incomplete"}}, nil, 1},
		{"error_bearing_recv", []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "ignored"}}, errors.New("recv failed"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &ingressTestStream{events: append([]aipapi.Event(nil), tc.events...), err: tc.err}
			require.Same(t, inner, ObserveIngressAcceptance(t.Context(), inner))
			var count int
			ctx := httpcontract.WithIngressAcceptance(t.Context(), func(kind usagelimit.IngressAcceptance) {
				require.Equal(t, usagelimit.IngressAcceptanceCanonical, kind)
				count++
			})
			s := ObserveIngressAcceptance(ctx, inner)
			require.Zero(t, count)
			for _, want := range tc.events {
				got, err := s.Recv(context.WithoutCancel(ctx))
				require.Equal(t, want, got)
				require.Equal(t, tc.err, err)
			}
			_, err := s.Recv(ctx)
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, tc.want, count)
			require.Equal(t, tc.err, s.Close())
			require.True(t, inner.closed)
		})
	}
}
