package prefixreuse

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestStore_CloseJoinsAdmittedRowCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 8, time.Hour)
		f.clock = time.Now
		f.deadline = time.Now().Add(time.Hour)
		entered, proceed := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-proceed:
			default:
				close(proceed)
			}
		}()
		f.alive = func(ctx context.Context, k Scope) bool {
			_ = f.s.Stats()
			close(entered)
			<-proceed
			return true
		}
		f.start(t)
		f.seed(t, 1, "history")
		synctest.Wait()
		<-time.After(time.Second)
		<-entered
		before := f.b.Stats()
		done := make(chan struct{})
		go func() { f.s.Close(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Close returned before admitted row callback joined")
		default:
		}
		if got := f.b.Stats(); got != before {
			t.Fatalf("in-flight row check lost pinned charges: %+v -> %+v", before, got)
		}
		close(proceed)
		<-done
		if got := f.b.Stats(); got != (BudgetStats{}) {
			t.Fatalf("joined close retained charges: %+v", got)
		}
	})
}

func TestStore_ClosedStagingKeepsItsOwnReservationUntilDiscard(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	c := f.stage(t, 1, "staged")
	before := f.b.Stats()
	f.s.Close()
	if got := f.b.Stats(); got != before {
		t.Fatalf("Close dropped live staging reservation: %+v -> %+v", before, got)
	}
	c.Discard()
	c.Discard()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("discarded staging leaked charges: %+v", got)
	}
}
