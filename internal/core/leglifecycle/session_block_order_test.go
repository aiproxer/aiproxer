package leglifecycle

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestSessionBlock_PublicationOrdersConcurrentAdmissionBeforeWake(t *testing.T) {
	testSessionBlockPublication(t, scope.Qualifier{})
}

func TestQualifiedSessionBlock_PublicationOrdersConcurrentAdmissionBeforeWake(t *testing.T) {
	testSessionBlockPublication(t, scope.Qualifier{Tenant: scope.Known("tenant"), Department: scope.Known("dept")})
}

func testSessionBlockPublication(t *testing.T, q scope.Qualifier) {
	t.Helper()
	facts := LiveFacts{Tenant: q.Tenant.Value, TenantKnown: q.Tenant.Known, Department: q.Department.Value, DepartmentKnown: q.Department.Known}
	view := facts.principalScope()
	entered := make(chan struct{})
	release := make(chan struct{})
	var pause atomic.Bool
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time {
		if pause.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return time.Unix(400, 0)
	}})
	live := c.StartObservedALeg("ordered", true, facts)
	if live == nil {
		t.Fatal("initial admission refused")
	}
	t.Cleanup(live.End)
	t.Cleanup(resume)
	woke := make(chan bool, 1)
	stop := live.OnOperatorTermination(func() { woke <- c.SessionBlockedFor("ordered", view) })
	t.Cleanup(func() { stop() })
	pause.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := c.TerminateSessionQualified(t.Context(), SessionBlockKey{ALegID: "ordered", Qualifier: q}, "", time.Minute)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("withdrawal did not reach block publication")
	}
	admitted := make(chan *ALeg, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		admitted <- c.StartObservedALeg("ordered", true, facts)
	}()
	<-started
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if next := <-admitted; next != nil {
		next.End()
		t.Fatal("registration racing block publication was admitted")
	}
	select {
	case blocked := <-woke:
		if !blocked {
			t.Fatal("operator wake preceded the session block")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("operator wake was not delivered")
	}
	if !errors.Is(live.Err(), ErrOperatorTerminated) {
		t.Fatalf("execution admitted before publication was not withdrawn: %v", live.Err())
	}
}
