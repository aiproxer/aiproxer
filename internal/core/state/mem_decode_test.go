package state_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/state"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

type gatedStateDecode struct {
	entered chan struct{}
	release chan struct{}
	Value   int
}

func (d *gatedStateDecode) UnmarshalJSON(raw []byte) error {
	close(d.entered)
	<-d.release
	return json.Unmarshal(raw, &d.Value)
}

func TestMem_DecodeDoesNotBlockStateAccess(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := state.NewMem(time.Now)
	scope := aipstate.ScopeGlobal
	if err := s.Put(ctx, scope, "slow", "key", 7, 0); err != nil {
		t.Fatal(err)
	}
	d := gatedStateDecode{entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		found, err := s.Get(ctx, scope, "slow", "key", &d)
		if err != nil || !found || d.Value != 7 {
			err = fmt.Errorf("in-flight Get lost its snapshot: found=%v value=%d err=%v", found, d.Value, err)
		}
		result <- err
	}()
	select {
	case <-d.entered:
	case err := <-result:
		t.Fatalf("Get returned before entering decoder: %v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		if err := s.Put(ctx, scope, "other", "key", "ok", 0); err != nil {
			writeDone <- err
			return
		}
		var out string
		if found, err := s.Get(ctx, scope, "other", "key", &out); err != nil || !found || out != "ok" {
			writeDone <- fmt.Errorf("unrelated Get: found=%v value=%q err=%v", found, out, err)
			return
		}
		if err := s.Put(ctx, scope, "slow", "key", 99, 0); err != nil {
			writeDone <- err
			return
		}
		writeDone <- s.Delete(ctx, scope, "slow", "key")
	}()
	select {
	case err := <-writeDone:
		close(d.release)
		decodeErr := <-result
		if err != nil || decodeErr != nil {
			t.Fatalf("concurrent access: %v; gated decode: %v", err, decodeErr)
		}
	case <-time.After(5 * time.Second):
		close(d.release)
		<-result
		<-writeDone
		t.Fatal("state access blocked behind decode")
	}
	if found, err := s.Get(ctx, scope, "slow", "key", nil); err != nil || found {
		t.Fatalf("Get after Delete: found=%v err=%v", found, err)
	}
}
