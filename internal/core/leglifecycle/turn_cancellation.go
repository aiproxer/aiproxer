package leglifecycle

import (
	"context"
	"sync"
)

type turnCancellationKey struct{}

// TurnCancellation carries the one live cancellation capability returned by
// an admitted execution to its caller.
type TurnCancellation struct {
	mu     sync.Mutex
	cancel func(context.Context) error
}

func WithTurnCancellation(ctx context.Context, capture *TurnCancellation) context.Context {
	return context.WithValue(ctx, turnCancellationKey{}, capture)
}

func TakeTurnCancellation(ctx context.Context) (context.Context, *TurnCancellation) {
	capture := TurnCancellationFromContext(ctx)
	if capture == nil {
		return ctx, nil
	}
	return WithTurnCancellation(ctx, nil), capture
}

func TurnCancellationFromContext(ctx context.Context) *TurnCancellation {
	capture, _ := ctx.Value(turnCancellationKey{}).(*TurnCancellation)
	return capture
}

func (c *TurnCancellation) Bind(cancel func(context.Context) error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel == nil {
		c.cancel = cancel
	}
}

func (c *TurnCancellation) Bound() func(context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancel
}

type ActiveTurn interface {
	Cancel(context.Context) error
}

type activeTurnRegistration struct {
	turn ActiveTurn
}

// ActiveTurns indexes externally addressable live turns across generations.
type ActiveTurns struct {
	byID sync.Map
}

func (a *ActiveTurns) Register(id string, turn ActiveTurn) func() {
	entry := &activeTurnRegistration{turn: turn}
	a.byID.Store(id, entry)
	return func() { a.byID.CompareAndDelete(id, entry) }
}

func (a *ActiveTurns) Lookup(id string) ActiveTurn {
	value, _ := a.byID.Load(id)
	entry, ok := value.(*activeTurnRegistration)
	if !ok {
		return nil
	}
	return entry.turn
}
