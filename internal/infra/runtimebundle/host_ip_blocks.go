package runtimebundle

import (
	"context"
	"errors"
	"net/netip"
	"sync"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
)

var errHostCritical = errors.New("host admission state uncertain")

type hostCriticalFailure struct {
	mu      sync.Mutex
	manager *runtimehost.Manager
	signal  chan struct{}
	failed  bool
}

func (s *hostCriticalFailure) fail() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return
	}
	s.failed = true
	if s.manager != nil {
		s.manager.BeginShutdown()
	}
	close(s.signal)
}

func (s *hostCriticalFailure) bind(manager *runtimehost.Manager) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.manager != nil {
		return errors.New("runtimebundle: admission owner already bound")
	}
	s.manager = manager
	if s.failed {
		manager.BeginShutdown()
		return errHostCritical
	}
	return nil
}

func (h *Host) CriticalFailure() <-chan struct{} {
	if h.critical == nil {
		return nil
	}
	return h.critical.signal
}

func (h *Host) CriticalFailureError() error {
	select {
	case <-h.CriticalFailure():
		return errHostCritical
	default:
		return nil
	}
}

func (h *Host) IPBlocks() *coregeoip.IPBlocks {
	if h == nil || h.process == nil {
		return nil
	}
	return h.process.IPBlocks
}

func (h *Host) TerminateIPBlock(ctx context.Context, prefix netip.Prefix) (leglifecycle.TerminationResult, error) {
	return h.TerminateExecutions(ctx, func(call leglifecycle.LiveCall) bool {
		addr, parseErr := netip.ParseAddr(call.ClientIP)
		return parseErr == nil && prefix.Contains(addr.Unmap())
	})
}
