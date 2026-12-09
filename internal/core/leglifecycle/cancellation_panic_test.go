package leglifecycle

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const cleanupPanicPayload = "private-cleanup-panic-payload"

type panicCleanupLeg struct {
	CloseOnlyAttempt
	cancel func() CancelResult
	close  func() error
}

func (l panicCleanupLeg) Cancel(context.Context, CancelCause) CancelResult { return l.cancel() }
func (l panicCleanupLeg) Recv(context.Context) (aipapi.Event, error)       { return aipapi.Event{}, io.EOF }
func (l panicCleanupLeg) Close() error                                     { return l.close() }

func TestALeg_CancelPanicDoesNotStopSiblingCleanup(t *testing.T) {
	const child = "AIP_TEST_CANCEL_PANIC_CHILD"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestALeg_CancelPanicDoesNotStopSiblingCleanup$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cleanup subprocess: %v\n%s", err, output)
		}
		if strings.Contains(string(output), cleanupPanicPayload) {
			t.Fatal("cleanup subprocess exposed panic payload")
		}
		return
	}

	leg := NewCoordinator(CoordinatorConfig{}).StartALeg("a")
	var cancels, closes atomic.Int32
	for _, id := range []string{"cancel-panic", "close-panic", "ok"} {
		err := leg.RegisterBLeg(t.Context(), BLegHandle{ID: id, Attempt: panicCleanupLeg{
			cancel: func() CancelResult {
				cancels.Add(1)
				if id == "cancel-panic" {
					panic(cleanupPanicPayload)
				}
				return CancelResult{Mode: CancelModeProvider}
			},
			close: func() error {
				closes.Add(1)
				if id == "close-panic" {
					panic(cleanupPanicPayload)
				}
				return nil
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	err := leg.Cancel(t.Context(), CancelCause{Kind: CancelExplicit})
	var isolated *safety.PanicError
	if !errors.As(err, &isolated) || strings.Contains(err.Error(), cleanupPanicPayload) ||
		!strings.Contains(err.Error(), "b_leg_cancel") || !strings.Contains(err.Error(), "b_leg_close") {
		t.Fatalf("cleanup error did not retain both safe operation failures: %v", err)
	}
	if cancels.Load() != 3 || closes.Load() != 3 {
		t.Fatalf("physical cleanup: cancels=%d closes=%d; want 3 each", cancels.Load(), closes.Load())
	}
	if again := leg.Cancel(t.Context(), CancelCause{Kind: CancelContextDone}); again != err {
		t.Fatalf("repeated cancellation = %v; want original failure %v", again, err)
	}
}
