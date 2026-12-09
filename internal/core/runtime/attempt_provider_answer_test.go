package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestProviderAnswerClassFromError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want usageevidence.ProviderAnswerClass
	}{
		{name: "nil", err: nil, want: usageevidence.ProviderAnswerNone},
		{name: "timeout", err: context.DeadlineExceeded, want: usageevidence.ProviderAnswerNone},
		{name: "cancel", err: context.Canceled, want: usageevidence.ProviderAnswerNone},
		{name: "transport", err: errors.New("dial tcp: connection refused"), want: usageevidence.ProviderAnswerNone},
		{name: "server_answer", err: aipapi.WithProviderAnswerStatus(errors.New("upstream HTTP 503"), 503), want: usageevidence.ProviderAnswerServerError},
		{name: "client_answer", err: aipapi.WithProviderAnswerStatus(errors.New("upstream HTTP 429"), 429), want: usageevidence.ProviderAnswerClientError},
		{name: "wrapped_answer", err: errors.Join(errors.New("executor: backend open"), aipapi.WithProviderAnswerStatus(errors.New("upstream HTTP 500"), 500)), want: usageevidence.ProviderAnswerServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerAnswerClassFromError(tc.err); got != tc.want {
				t.Fatalf("providerAnswerClassFromError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestProviderAnswerClassForLegKeepsOnlyPreOutputFailures(t *testing.T) {
	cases := []struct {
		name      string
		candidate usageevidence.ProviderAnswerClass
		committed bool
		outcome   usageevidence.LegOutcome
		surfaced  usageevidence.SurfacedState
		want      usageevidence.ProviderAnswerClass
	}{
		{
			name: "pre_output_failure", candidate: usageevidence.ProviderAnswerServerError,
			outcome: usageevidence.LegOutcomeFailed, surfaced: usageevidence.SurfacedNo,
			want: usageevidence.ProviderAnswerServerError,
		},
		{
			name: "after_output", candidate: usageevidence.ProviderAnswerServerError, committed: true,
			outcome: usageevidence.LegOutcomeFailed, surfaced: usageevidence.SurfacedNo,
			want: usageevidence.ProviderAnswerNone,
		},
		{
			name: "surfaced_leg", candidate: usageevidence.ProviderAnswerServerError,
			outcome: usageevidence.LegOutcomeFailed, surfaced: usageevidence.SurfacedYes,
			want: usageevidence.ProviderAnswerNone,
		},
		{
			name: "canceled_leg", candidate: usageevidence.ProviderAnswerClientError,
			outcome: usageevidence.LegOutcomeCanceled, surfaced: usageevidence.SurfacedNo,
			want: usageevidence.ProviderAnswerNone,
		},
		{
			name: "no_candidate", outcome: usageevidence.LegOutcomeFailed, surfaced: usageevidence.SurfacedNo,
			want: usageevidence.ProviderAnswerNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerAnswerClassForLeg(tc.candidate, tc.committed, tc.outcome, tc.surfaced); got != tc.want {
				t.Fatalf("providerAnswerClassForLeg = %q, want %q", got, tc.want)
			}
		})
	}
}
