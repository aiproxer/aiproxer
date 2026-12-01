package controlplane_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func validBaseEvent() cp.Event {
	return cp.Event{
		Category:       cp.CategoryAuth,
		OccurredAt:     time.Now(),
		RecordedAt:     time.Now(),
		Visibility:     cp.VisibilityDefault,
		EvidenceState:  cp.EvidenceRecorded,
		RedactionState: cp.RedactionNone,
		Detail:         &cp.AuthDetail{Outcome: "allow"},
		Source:         cp.SourceRef{Name: "authsink"},
	}
}

func TestValidateEventAcceptsValid(t *testing.T) {
	t.Parallel()
	if err := controlplane.ValidateEvent(validBaseEvent()); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

func TestValidateEventRejectsProblems(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mut  func(cp.Event) cp.Event
		want string
	}{
		{
			name: "unknown_category",
			mut:  func(e cp.Event) cp.Event { e.Category = cp.Category("bogus"); return e },
			want: "unknown category",
		},
		{
			name: "zero_occurred_at",
			mut:  func(e cp.Event) cp.Event { e.OccurredAt = time.Time{}; return e },
			want: "occurred_at",
		},
		{
			name: "zero_recorded_at",
			mut:  func(e cp.Event) cp.Event { e.RecordedAt = time.Time{}; return e },
			want: "recorded_at",
		},
		{
			name: "recorded_before_occurred",
			mut: func(e cp.Event) cp.Event {
				e.OccurredAt = time.Now()
				e.RecordedAt = e.OccurredAt.Add(-time.Minute)
				return e
			},
			want: "recorded_at precedes occurred_at",
		},
		{
			name: "unknown_visibility",
			mut:  func(e cp.Event) cp.Event { e.Visibility = cp.Visibility("bogus"); return e },
			want: "unknown visibility",
		},
		{
			name: "unknown_evidence_state",
			mut:  func(e cp.Event) cp.Event { e.EvidenceState = cp.EvidenceState("bogus"); return e },
			want: "unknown evidence state",
		},
		{
			name: "unknown_redaction_state",
			mut:  func(e cp.Event) cp.Event { e.RedactionState = cp.RedactionState("bogus"); return e },
			want: "unknown redaction state",
		},
		{
			name: "privileged_visibility_without_privileged_redaction",
			mut: func(e cp.Event) cp.Event {
				e.Visibility = cp.VisibilityPrivileged
				e.RedactionState = cp.RedactionNone
				return e
			},
			want: "privileged",
		},
		{
			name: "empty_source_name",
			mut:  func(e cp.Event) cp.Event { e.Source = cp.SourceRef{}; return e },
			want: "source",
		},
		{
			name: "oversized_source_name",
			mut: func(e cp.Event) cp.Event {
				e.Source = cp.SourceRef{Name: strings.Repeat("x", controlplane.MaxSourceNameLen+1)}
				return e
			},
			want: "source.name exceeds",
		},
		{
			name: "oversized_summary",
			mut:  func(e cp.Event) cp.Event { e.Summary = strings.Repeat("x", controlplane.MaxSummaryBytes+1); return e },
			want: "summary",
		},
		{
			name: "oversized_scope_labels",
			mut: func(e cp.Event) cp.Event {
				labels := make(map[string]string, controlplane.MaxScopeMapEntries+1)
				for i := range controlplane.MaxScopeMapEntries + 1 {
					labels["k"+itoa(i)] = "v"
				}
				e.Scope = cp.ScopeSnapshot{
					Principal: scope.PrincipalScopeView{PolicyLabels: labels},
				}
				return e
			},
			want: "scope",
		},
		{
			name: "zero_detail_blocks",
			mut:  func(e cp.Event) cp.Event { e.Detail = nil; return e },
			want: "exactly one detail block is required",
		},
		{
			name: "category_detail_mismatch_from_detail_swap",
			mut: func(e cp.Event) cp.Event {
				e.Detail = &cp.SessionDetail{Action: cp.SessionActionCreated}
				return e
			},
			want: "requires auth detail",
		},
		{
			name: "category_detail_mismatch",
			mut: func(e cp.Event) cp.Event {
				// Base event has Auth detail; change category to usage so the
				// SDK validator's ensureDetailMatchesCategory guard fires with
				// "requires usage detail".
				e.Category = cp.CategoryUsage
				return e
			},
			want: "requires usage detail",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := controlplane.ValidateEvent(c.mut(validBaseEvent()))
			if err == nil {
				t.Fatalf("invalid event accepted: %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q must contain %q", err.Error(), c.want)
			}
		})
	}
}

func TestValidateEventRejectsUnsafeEvidence(t *testing.T) {
	t.Parallel()
	// an event carrying a raw-token-looking summary must be rejected as unsafe
	ev := validBaseEvent()
	ev.Summary = "Bearer abcdef"
	if err := controlplane.ValidateEvent(ev); err == nil {
		t.Fatalf("unsafe bearer-bearing summary must be rejected")
	}
}

// TestValidateEventRejectsGitHubTokenSummaries proves every GitHub credential
// family is rejected as event summary text before it can be persisted or
// returned on the operator surface.
func TestValidateEventRejectsGitHubTokenSummaries(t *testing.T) {
	t.Parallel()
	tokens := []string{
		"github_pat_" + "mQvmaTor2lLXuf8VV7GjwR_JU8Bs9jVwTQpJTJ2cXsrrKHdfBPc56U4wJyOR5AnTgLsFO1g9PJ5QPtwhiM",
		"ghp_" + "aB3dE5fG7hI9jK1mN3pQ5rS7tU9vW1xY3zA5",
		"gho_" + "oQ3u8V5t2R7s4P1n6M9k",
		"ghu_" + "uH7t4S1p8O5n2M9k6J3d",
		"ghs_" + "sK9d6J3n8M5p2O7r4T1v",
		"ghr_" + "rW8v5T2n9M6k3J0d7S4u",
	}
	for _, token := range tokens {
		ev := validBaseEvent()
		ev.Summary = "backend rejected " + token
		if err := controlplane.ValidateEvent(ev); err == nil {
			t.Fatalf("summary carrying a GitHub token family was accepted (len=%d)", len(token))
		}
	}
}

// TestValidateEventAcceptsOrdinaryGitHubSummary proves the screening does not
// reject ordinary operator summary text.
func TestValidateEventAcceptsOrdinaryGitHubSummary(t *testing.T) {
	t.Parallel()
	ev := validBaseEvent()
	ev.Summary = "github login refused while the ghostwriter job ran"
	if err := controlplane.ValidateEvent(ev); err != nil {
		t.Fatalf("ordinary GitHub summary was rejected: %v", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
