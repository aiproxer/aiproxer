package runtimebundle

import (
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
)

// The keepalive wheel is a process-owned singleton: built by
// NewProcessServices, borrowed by generations, closed only through the
// ProcessServices closers (here via ps.Close in cleanup).
func TestProcessServices_ownsKeepaliveWheel(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Routing:     config.RoutingConfig{MaxAttempts: 3},
		Continuity:  config.ContinuityConfig{Store: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "wheel.db")},
		AdminBlocks: &config.AdminBlocksConfig{Scope: "fleet"},
	}
	ps, err := NewProcessServices(t.Context(), ProcessServicesInput{
		Cfg:  cfg,
		Log:  slog.New(slog.DiscardHandler),
		Opts: &BuildOptions{PluginRegistry: pluginreg.NewRegistry()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ps.KeepaliveWheel == nil {
		t.Fatal("ProcessServices.KeepaliveWheel is nil")
	}
	// The wheel is live before Close: a slot fires.
	var fires atomic.Int64
	slot := ps.KeepaliveWheel.NewSlot(200*time.Millisecond, func() { slotCb(&fires) })
	deadline := time.Now().Add(3 * time.Second)
	for fires.Load() == 0 && time.Now().Before(deadline) {
		<-time.After(5 * time.Millisecond)
	}
	slot.Release()
	if fires.Load() == 0 {
		t.Fatal("keepalive wheel slot never fired before Close")
	}
	if err := ps.Close(); err != nil {
		t.Fatal(err)
	}
	// After owner Close the wheel must be stopped: a fresh slot never fires.
	before := fires.Load()
	late := ps.KeepaliveWheel.NewSlot(20*time.Millisecond, func() { fires.Add(1) })
	<-time.After(120 * time.Millisecond)
	late.Release()
	if got := fires.Load(); got != before {
		t.Fatalf("wheel fired after ProcessServices.Close: before=%d after=%d", before, got)
	}
}

func slotCb(c *atomic.Int64) { c.Add(1) }
