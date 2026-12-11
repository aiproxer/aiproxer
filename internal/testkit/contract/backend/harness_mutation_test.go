package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/contract/semantic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBackendScenarioCall_DefaultsUseItemAuthority(t *testing.T) {
	for _, scenario := range semantic.BaselineScenarioCorpus() {
		t.Run(string(scenario.ID), func(t *testing.T) {
			call := backendScenarioCall(scenario, aipapi.Invocation{})
			if !call.HasItemAuthority() || call.Messages != nil {
				t.Fatalf("scenario default must use Items without a Messages mirror: %+v", call)
			}
			if len(call.Items) != 1 || call.Items[0].Role != aipapi.RoleUser || len(call.Items[0].Content) == 0 || call.Items[0].Content[0].Text != "hello" {
				t.Fatalf("scenario lost user input: %+v", call.Items)
			}
		})
	}
}

func TestCertifyBackendRejectsNilHarness(t *testing.T) {
	_, err := CertifyBackend(context.Background(), nil)
	if err == nil {
		t.Fatal("expected nil BackendHarness to fail")
	}
}

func TestCertifyBackendRejectsIncompatibleSubjectKind(t *testing.T) {
	h := selectionBackendHarness{subject: semantic.SubjectDescriptor{ID: "frontend", Kind: semantic.KindFrontend}}
	_, err := CertifyBackend(context.Background(), h)
	if err == nil {
		t.Fatal("expected incompatible SubjectKind to fail")
	}
}

type constructionErrorHarness struct{ selectionBackendHarness }

func (constructionErrorHarness) Backend(context.Context) (BackendView, error) {
	return nil, errors.New("construction failed")
}

func TestCertifyBackendRejectsConstructionError(t *testing.T) {
	h := constructionErrorHarness{selectionBackendHarness{subject: semantic.SubjectDescriptor{ID: "backend", Kind: semantic.KindBackendFamily}}}
	_, err := CertifyBackend(context.Background(), h)
	if err == nil {
		t.Fatal("expected backend construction error to fail")
	}
}
