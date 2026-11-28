package state_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/state"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func TestScratch2045MemDeadlineStaysWithCapturedValue(t *testing.T) {
	const scope = aipstate.ScopeGlobal
	const namespace, key = "scratch-selector", "key"
	start := time.Unix(1700, 123).UTC()
	oldDeadline := start.Add(time.Minute)
	replaceAt := start.Add(3 * time.Second)
	newDeadline := replaceAt.Add(2 * time.Minute)
	var clock, samples atomic.Int64
	clock.Store(start.UnixNano())
	s := state.NewMem(func() time.Time {
		samples.Add(1)
		return time.Unix(0, clock.Load()).UTC()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Put(ctx, scope, namespace, key, 7, time.Minute); err != nil {
		t.Fatal(err)
	}
	clock.Store(start.Add(time.Second).UnixNano())
	before := samples.Load()

	d := gatedStateDecode{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(d.release) })
	var workers sync.WaitGroup
	defer func() {
		release()
		workers.Wait()
	}()
	type result struct {
		found    bool
		deadline time.Time
		err      error
	}
	read := make(chan result, 1)
	workers.Go(func() {
		found, deadline, err := state.GetMemWithDeadline(ctx, s, scope, namespace, key, &d)
		read <- result{found: found, deadline: deadline, err: err}
	})
	select {
	case <-d.entered:
	case r := <-read:
		t.Fatalf("deadline read returned before decoding: %+v", r)
	case <-ctx.Done():
		t.Fatal("decoder did not reach the gate")
	}

	clock.Store(replaceAt.UnixNano())
	write := make(chan error, 1)
	workers.Go(func() {
		if err := s.Put(ctx, scope, namespace, "unrelated", "ok", 0); err != nil {
			write <- err
			return
		}
		var out string
		if found, err := s.Get(ctx, scope, namespace, "unrelated", &out); err != nil || !found || out != "ok" {
			write <- fmt.Errorf("unrelated Get: found=%v value=%q err=%v", found, out, err)
			return
		}
		write <- s.Put(ctx, scope, namespace, key, 99, 2*time.Minute)
	})
	select {
	case err := <-write:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("unrelated read/write or selector replacement blocked behind decoder")
	}
	release()

	var got result
	select {
	case got = <-read:
	case <-ctx.Done():
		t.Fatal("deadline read did not finish after decoder release")
	}
	used := samples.Load() - before
	var live int
	if found, err := s.Get(ctx, scope, namespace, key, &live); err != nil || !found || live != 99 {
		t.Fatalf("replacement absent after read: found=%v value=%d err=%v", found, live, err)
	}
	if got.err != nil || !got.found || d.Value != 7 {
		t.Fatalf("did not decode original snapshot: found=%v value=%d err=%v", got.found, d.Value, got.err)
	}
	if got.deadline.Equal(newDeadline) {
		t.Fatalf("2045 SPLIT-LOOKUP RED: old value 7 paired with replacement deadline %s, want original %s", got.deadline, oldDeadline)
	}
	if !got.deadline.Equal(oldDeadline) {
		t.Fatalf("original selector deadline = %s, want %s", got.deadline, oldDeadline)
	}
	if used != 2 {
		t.Fatalf("clock samples during overlap = %d, want one for the read and one for the replacement Put", used)
	}
}

func TestScratch2045MemDeadlineStockSemantics(t *testing.T) {
	const scope = aipstate.ScopeGlobal
	const namespace = "scratch-selector"
	start := time.Unix(1800, 456).UTC()
	clk := &mutableClock{t: start}
	s := state.NewMem(clk.Now)
	ctx := t.Context()
	if err := s.Put(ctx, scope, namespace, "immortal", "keep", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, scope, namespace, "expires", "brief", time.Second); err != nil {
		t.Fatal(err)
	}
	assert := func(key string, wantFound bool, wantValue string, wantDeadline time.Time) {
		t.Helper()
		out := "untouched"
		found, deadline, err := state.GetMemWithDeadline(ctx, s, scope, namespace, key, &out)
		if err != nil || found != wantFound || out != wantValue || !deadline.Equal(wantDeadline) {
			t.Fatalf("%s: found=%v value=%q deadline=%s err=%v; want %v %q %s", key, found, out, deadline, err, wantFound, wantValue, wantDeadline)
		}
	}
	assert("missing", false, "untouched", time.Time{})
	clk.t = start.Add(time.Second - time.Nanosecond)
	assert("expires", true, "brief", start.Add(time.Second))
	clk.t = start.Add(time.Second)
	assert("expires", false, "untouched", time.Time{})
	assert("immortal", true, "keep", time.Time{})
}
