package runtimebundle_test

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
)

type panicDuringCleanupErrorFormatting struct{}

func (panicDuringCleanupErrorFormatting) Error() string { panic("secondary ledger diagnostic fault") }

func TestResourceLedger_PanicInCleanupDoesNotSkipSibling(t *testing.T) {
	t.Parallel()
	ledger := runtimebundle.NewResourceLedger()
	var sibling bool
	ledger.AddClose("sibling", runtimebundle.PhaseClose, func() error { sibling = true; return nil })
	ledger.AddClose("faulty", runtimebundle.PhaseClose, func() error { panic(panicDuringCleanupErrorFormatting{}) })
	err := ledger.Close(t.Context())
	if _, ok := errors.AsType[*safety.PanicError](err); !ok || !sibling {
		t.Fatalf("want isolated panic and sibling cleanup: err=%v sibling=%v", err, sibling)
	}
}
