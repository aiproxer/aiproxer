package product

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type countingStarter struct {
	acp.ScriptedStarter
	starts atomic.Int32
	live   atomic.Int32
}

func (s *countingStarter) Start(args []string, dir string, env []string) (acp.Process, error) {
	p, err := s.ScriptedStarter.Start(args, dir, env)
	if err != nil {
		return nil, err
	}
	s.starts.Add(1)
	s.live.Add(1)
	return &countedProcess{Process: p, live: &s.live}, nil
}

type countedProcess struct {
	acp.Process
	live *atomic.Int32
	done sync.Once
}

func (p *countedProcess) Wait() error {
	err := p.Process.Wait()
	p.done.Do(func() { p.live.Add(-1) })
	return err
}

func TestEngine_BoundsSuccessfulTurnsAndReusesSession(t *testing.T) {
	t.Parallel()
	starter := &countingStarter{ScriptedStarter: acp.ScriptedStarter{
		SessionConfigOptions: []map[string]any{
			{"type": "select", "id": "model", "currentValue": "default-model", "options": []any{map[string]any{"value": "default-model"}}},
			{"type": "select", "id": "thought_level", "currentValue": "max", "options": []any{map[string]any{"value": "max"}}},
		},
	}}
	engine := NewWithStarter(Config{ConnectorConfig: acp.ConnectorConfig{Model: "default-model", DefaultWorkspace: t.TempDir()}}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	turn := func(id string) {
		t.Helper()
		call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "hello"}}}}}
		call.Session.AuthoritativeSessionID = id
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
	turn("linked")
	turn("linked")
	if got := starter.starts.Load(); got != 1 {
		t.Fatalf("linked session started %d processes", got)
	}
	for i := range 12 {
		turn(fmt.Sprintf("independent-%d", i))
		if got := starter.live.Load(); got > 4 {
			t.Fatalf("%d live processes after a completed turn", got)
		}
	}
	if got := starter.starts.Load(); got != 13 {
		t.Fatalf("started %d processes for 13 distinct sessions", got)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	if got := starter.live.Load(); got != 0 {
		t.Fatalf("%d live processes after shutdown", got)
	}
}

func TestEngine_RejectsImagesWithoutStartingProcess(t *testing.T) {
	t.Parallel()
	starter := &countingStarter{}
	engine := NewWithStarter(Config{ConnectorConfig: acp.ConnectorConfig{Model: "default-model", DefaultWorkspace: t.TempDir()}}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	for _, call := range []*aipapi.Call{
		{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartImageRef, ImageRef: "data:image/png;base64,AA=="}}}}},
		{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}}}}},
	} {
		stream, err := engine.Open(t.Context(), call)
		if stream != nil {
			_ = stream.Close()
		}
		if !errors.Is(err, aipapi.ErrCapabilityReject) {
			t.Fatalf("wanted capability rejection, got %v", err)
		}
	}
	if starter.starts.Load() != 0 {
		t.Fatal("image request started a process")
	}
}
