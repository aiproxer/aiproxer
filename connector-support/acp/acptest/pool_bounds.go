package acptest

import (
	"context"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// PoolBoundsEngine is the engine surface [AssertPoolBounds] drives. Every
// CLI subprocess connector engine exposes it.
type PoolBoundsEngine interface {
	Open(ctx context.Context, call *aipapi.Call) (aipapi.ManagedEventStream, error)
	Close() error
}

// RunTurn drives one text turn on engine to completion.
func RunTurn(t testing.TB, engine PoolBoundsEngine, call *aipapi.Call) {
	t.Helper()
	stream, err := engine.Open(t.Context(), call)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stream.Close(); err != nil {
			t.Errorf("close turn: %v", err)
		}
	}()
	for {
		ev, err := stream.Recv(t.Context())
		if err != nil {
			t.Fatalf("turn failed before completion: %v", err)
		}
		if ev.Kind == aipapi.EventResponseFinished {
			break
		}
	}
}

// AssertPoolBounds pins the bounded subprocess pool every CLI connector
// inherits from acp.BoundedPoolConfig: a repeated (linked) session reuses
// one process, and distinct-session churn never accumulates more than 4
// live agent processes. It closes the engine and asserts no process stays
// live.
func AssertPoolBounds(t testing.TB, engine PoolBoundsEngine, starter *CountingStarter) {
	t.Helper()
	turn := func(id string) {
		t.Helper()
		call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
		call.Session.AuthoritativeSessionID = id
		call.Session.ClientSessionID = id
		RunTurn(t, engine, call)
	}
	turn("linked")
	turn("linked")
	if got := starter.Starts(); got != 1 {
		t.Fatalf("linked session started %d processes", got)
	}
	for i := range 12 {
		turn(fmt.Sprintf("independent-%d", i))
		if got := starter.Live(); got > 4 {
			t.Fatalf("%d live processes after a completed turn", got)
		}
	}
	if got := starter.Starts(); got != 13 {
		t.Fatalf("started %d processes for 13 distinct sessions", got)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	if got := starter.Live(); got != 0 {
		t.Fatalf("%d live processes after shutdown", got)
	}
}
