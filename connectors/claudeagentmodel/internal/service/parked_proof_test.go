package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connectors/claudeagentmodel/internal/bridge"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func parkedProducerCall(t *testing.T, name string) *aipapi.Call {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "bridge", "testdata", "parked-proof", "producer-calls.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Calls map[string]struct {
			Call       aipapi.Call
			Invocation aipapi.Invocation
		}
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	produced, ok := fixture.Calls[name]
	if !ok {
		t.Fatalf("missing producer call %q", name)
	}
	produced.Call.Invocation = produced.Invocation
	produced.Call.ID = name
	produced.Call.Session.AuthoritativeSessionID = "parked-proof"
	return &produced.Call
}

func parkedProofEngine(t *testing.T, now func() time.Time) (*engine, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "releases.ndjson")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deps := testDeps(t)
	deps.sidecar.Script = toolScript(t)
	if now != nil {
		deps.now = now
	}
	eng, err := newEngine(t.Context(), testConfig(t), nil, deps)
	if err != nil {
		t.Fatal(err)
	}
	eng.env = append(eng.env, "FAKE_RELEASE_LOG="+log)
	t.Cleanup(func() {
		if err := eng.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return eng, log
}

func parkedReleases(t *testing.T, path string, want int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "\n"); got != want {
		t.Fatalf("tool_result frames=%d want=%d: %s", got, want, data)
	}
}

func finishParkedProof(t *testing.T, eng *engine, call *aipapi.Call) {
	t.Helper()
	stream, err := eng.Open(t.Context(), call)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	events, err := drainEvents(t, stream)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	terminals := 0
	for _, event := range events {
		if event.Kind == aipapi.EventTextDelta {
			text.WriteString(event.Delta)
		}
		if event.Kind == aipapi.EventResponseFinished {
			terminals++
			if event.FinishReason != "end_turn" {
				t.Fatalf("terminal=%+v", event)
			}
		}
		if event.Kind == aipapi.EventWarning && event.WarningCode == "continuation_replayed" {
			t.Fatal("replayed instead of resuming")
		}
	}
	if text.String() != "got:contents" || terminals != 1 {
		t.Fatalf("text=%q terminals=%d", text.String(), terminals)
	}
}

func TestParkedProof_ProducerTransition(t *testing.T) {
	for _, freshName := range []string{"legacy_fresh", "ordered_fresh"} {
		t.Run(freshName, func(t *testing.T) {
			t.Parallel()
			eng, log := parkedProofEngine(t, nil)
			events := openAndPark(t, eng, parkedProducerCall(t, freshName))
			if len(events) == 0 || events[len(events)-1].FinishReason != "tool_use" {
				t.Fatalf("did not park: %v", events)
			}
			session, err := eng.sessions.Lookup("toolu_01ABC", "parked-proof")
			if err != nil {
				t.Fatal(err)
			}
			pending, ok := session.PendingSnapshot()
			if !ok || pending.ItemAuthority != (freshName == "ordered_fresh") {
				t.Fatalf("pending=%+v ok=%t", pending, ok)
			}
			if freshName == "legacy_fresh" {
				if fmt.Sprintf("%x", pending.Prefix) != "893bf6b97b9ac26f129a2257ea59c1f5b19d3fd75270c28cb7224e249b1a268b" || fmt.Sprintf("%x", pending.PrefixSeparateText) != "bc0babd3451b85227ed06324e7900da684fbcd93d16e976417dadf3035d2651c" {
					t.Fatalf("legacy proof changed: %+v", pending)
				}
			}
			for _, tc := range []struct {
				name   string
				mutate func(*aipapi.Call)
			}{
				{"changed instructions", func(c *aipapi.Call) { c.Instructions[0].Parts[0].Text = "changed instruction" }},
				{"removed instructions", func(c *aipapi.Call) { c.Instructions = nil }},
				{"instruction role", func(c *aipapi.Call) { c.Instructions[0].Role = aipapi.RoleDeveloper }},
				{"changed arguments", func(c *aipapi.Call) { c.Items[2].ToolCall.Arguments = `{"file_path":"elsewhere"}` }},
				{"duplicate call", func(c *aipapi.Call) { c.Items = append(c.Items[:3], c.Items[2], c.Items[3]) }},
				{"reordered text", func(c *aipapi.Call) { c.Items[1], c.Items[2] = c.Items[2], c.Items[1] }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					call := parkedProducerCall(t, "ordered_continuation")
					tc.mutate(call)
					stream, err := eng.Open(t.Context(), call)
					if err == nil {
						_ = stream.Close()
						t.Fatal("tampered continuation authorized a release")
					}
					if !strings.Contains(terminalCode(t, err), bridge.CodeContinuationMismatch) {
						t.Fatalf("err=%v", err)
					}
					after, ok := session.PendingSnapshot()
					if !ok || after.Prefix != pending.Prefix || after.ItemAuthority != pending.ItemAuthority {
						t.Fatal("refusal consumed or changed the parked proof")
					}
					parkedReleases(t, log, 0)
				})
			}
			// A selected live session is binding; an unknown session key is not a veto
			// of the existing stateless exact-ID proof.
			foreign := parkedProducerCall(t, freshName)
			foreign.ID = "foreign"
			foreign.Session.AuthoritativeSessionID = "foreign"
			foreign.Instructions[0].Parts[0].Text = "another conversation"
			openAndPark(t, eng, foreign)
			wrong := parkedProducerCall(t, "ordered_continuation")
			wrong.Session.AuthoritativeSessionID = "foreign"
			if stream, err := eng.Open(t.Context(), wrong); err == nil {
				_ = stream.Close()
				t.Fatal("different live session authorized release")
			} else if !strings.Contains(terminalCode(t, err), bridge.CodeContinuationMismatch) {
				t.Fatal(err)
			}
			parkedReleases(t, log, 0)

			honest := parkedProducerCall(t, "ordered_continuation")
			finishParkedProof(t, eng, honest)
			if stream, err := eng.Open(t.Context(), honest); err == nil {
				_ = stream.Close()
				t.Fatal("replay authorized another release")
			} else if !strings.Contains(terminalCode(t, err), bridge.CodeContinuationConsumed) {
				t.Fatal(err)
			}
			if err := eng.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			parkedReleases(t, log, 1)
			if eng.sessions.LiveRuntimes() != 0 {
				t.Fatal("native session survived shutdown")
			}
		})
	}
}

func TestParkedProof_OrderedToLegacySeparateText(t *testing.T) {
	eng, log := parkedProofEngine(t, nil)
	openAndPark(t, eng, parkedProducerCall(t, "ordered_fresh"))
	if stream, err := eng.Open(t.Context(), parkedProducerCall(t, "legacy_inline")); err == nil {
		_ = stream.Close()
		t.Fatal("item proof accepted inline text domain")
	} else if !strings.Contains(terminalCode(t, err), bridge.CodeContinuationMismatch) {
		t.Fatal(err)
	}
	parkedReleases(t, log, 0)
	finishParkedProof(t, eng, parkedProducerCall(t, "legacy_separate"))
	if err := eng.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	parkedReleases(t, log, 1)
}

func TestParkedProof_ExpiredTransitionNeverReleases(t *testing.T) {
	var offset atomic.Int64
	base := time.Now()
	eng, log := parkedProofEngine(t, func() time.Time { return base.Add(time.Duration(offset.Load())) })
	openAndPark(t, eng, parkedProducerCall(t, "legacy_fresh"))
	offset.Store(int64(2 * time.Hour))
	if stream, err := eng.Open(t.Context(), parkedProducerCall(t, "ordered_continuation")); err == nil {
		_ = stream.Close()
		t.Fatal("expired call authorized release")
	} else if !strings.Contains(terminalCode(t, err), bridge.CodeContinuationExpired) {
		t.Fatal(err)
	}
	if err := eng.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	parkedReleases(t, log, 0)
}
