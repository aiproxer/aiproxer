package runtimehost

import (
	"context"
	"log/slog"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// DeliverSIGHUPReload submits a fixed-source reload and contains failures in the sink.
func DeliverSIGHUPReload(ctx context.Context, reload func(context.Context, sdkreload.Trigger) sdkreload.Result) {
	hostCtx := context.WithoutCancel(ctx)
	err := safety.Call(safety.BoundaryWorker, "sighup_reload", func() error {
		reload(hostCtx, sdkreload.Trigger{
			Kind:       sdkreload.TriggerSIGHUP,
			AcceptedAt: time.Now().UTC(),
			SafeActor:  "sighup",
		})
		return nil
	})
	if pe, ok := err.(*safety.PanicError); ok {
		safety.LogPanic(hostCtx, slog.Default(), "SIGHUP reload sink panicked", pe)
	}
}
