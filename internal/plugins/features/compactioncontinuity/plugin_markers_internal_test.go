package compactioncontinuity

import (
	"testing"
	"time"
)

func TestPlugin_AddTurnLockedOnZeroValueInitializesMap(t *testing.T) {
	p := &Plugin{}
	key := turnKey{turnID: "turn-1", traceID: "trace-1", aLegID: "aleg-1"}
	turn, displaced := p.addTurnLocked(key, time.Unix(1_700_000_000, 0))
	if turn == nil || displaced {
		t.Fatalf("addTurnLocked = (%v, %v), want a fresh turn", turn, displaced)
	}
	if p.turns[key] != turn {
		t.Fatal("added turn is not indexed")
	}
}
