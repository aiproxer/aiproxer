package app

import (
	"context"
	"errors"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// Ticker is a stoppable pulse source used for tick/renew loops.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type stdTicker struct {
	t *time.Ticker
}

func (t stdTicker) C() <-chan time.Time { return t.t.C }
func (t stdTicker) Stop()               { t.t.Stop() }

func defaultNewTicker(d time.Duration) Ticker {
	return stdTicker{t: time.NewTicker(d)}
}

// Select the source directly in its owner's loop; no forwarding goroutine
// outlives the poll worker or the claim.
type processorTicks struct {
	pulse  <-chan struct{}
	clock  <-chan time.Time
	ticker Ticker
}

func (p *Processor) openTicks(pulse <-chan struct{}, interval time.Duration, operation string) (processorTicks, error) {
	if pulse != nil || interval <= 0 {
		return processorTicks{pulse: pulse}, nil
	}
	ticker, err := safety.CallValue(safety.BoundaryWorker, operation, func() (Ticker, error) {
		return p.cfg.NewTicker(interval), nil
	})
	if err != nil {
		return processorTicks{}, err
	}
	ticks := processorTicks{ticker: ticker}
	ticks.clock, err = safety.CallValue(safety.BoundaryWorker, operation, func() (<-chan time.Time, error) {
		if ch := ticker.C(); ch != nil {
			return ch, nil
		}
		return nil, errors.New("terminal work ticker returned no channel")
	})
	if err != nil {
		return processorTicks{}, joinProcessorErrors(err, ticks.stop())
	}
	return ticks, nil
}

func (t processorTicks) enabled() bool {
	return t.pulse != nil || t.clock != nil
}

func (t processorTicks) next(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case _, ok := <-t.pulse:
		return ok
	case _, ok := <-t.clock:
		return ok
	}
}

func (t processorTicks) stop() error {
	if t.ticker == nil {
		return nil
	}
	return safety.Call(safety.BoundaryWorker, "terminal_work_ticker_stop", func() error {
		t.ticker.Stop()
		return nil
	})
}
