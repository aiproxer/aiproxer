package acp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// strictTerminalSpec opts into correlated terminal completion without prompt
// admission, the seam CodeBuddy uses.
type strictTerminalSpec struct{ legacyOptionsSpec }

func (strictTerminalSpec) RequireTerminalPromptResponse() bool { return true }

// TestBuildStream_StrictTerminalOptInWithoutAdmission proves the strict
// completion policy is independent of PromptAdmissionSpec: an opted-in
// connector requires the correlated terminal response and withdraws a runtime
// whose stream ends before it.
func TestBuildStream_StrictTerminalOptInWithoutAdmission(t *testing.T) {
	t.Parallel()
	key := RuntimeKey{Workspace: t.TempDir(), Model: "m", ClientSession: "c"}
	pool := NewRuntimePool(RuntimePoolConfig{})
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetProcess(key, newFakeProcess(t), nil, "sid", "", "acp")
	if _, busy := pool.ClaimForTurn(t.Context(), key, ""); busy {
		t.Fatal("runtime must be claimable")
	}

	body := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}` + "\n"
	sess := &acpProtocolSession{
		proto:     &acpProtocol{spec: strictTerminalSpec{}, log: slog.Default()},
		cli:       &client{t: &unarySpyTransport{}},
		sessionID: "sid",
	}
	stream, err := sess.BuildStream(context.Background(), io.NopCloser(strings.NewReader(body)), 9, pool, key, 0)
	if err != nil {
		t.Fatal(err)
	}
	managed, ok := stream.(*poolManagedStream)
	if !ok {
		t.Fatalf("stream type %T", stream)
	}
	if !managed.strictTerminal || !managed.inner.requireTerminalResponse {
		t.Fatal("strict terminal opt-in did not reach the stream")
	}

	var sawText bool
	for {
		ev, recvErr := stream.Recv(context.Background())
		if recvErr != nil {
			if !errors.Is(recvErr, io.ErrUnexpectedEOF) {
				t.Fatalf("EOF without terminal response = %v, want io.ErrUnexpectedEOF", recvErr)
			}
			break
		}
		if ev.Kind == aipapi.EventTextDelta {
			sawText = true
		}
	}
	if !sawText {
		t.Fatal("text delta was not delivered before the incomplete end")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if rt := pool.Get(key); rt == nil || rt.HasProcess() {
		t.Fatal("incomplete strict-terminal turn left a reusable runtime")
	}
}

type refusingTerminalSpec struct{ strictTerminalSpec }

var errRefused = errors.New("terminal refusal")

func (refusingTerminalSpec) TerminalResultError(map[string]any) error { return errRefused }

func (refusingTerminalSpec) TerminalRPCError(err *RPCError) error { return err }

type pendingToolSummary struct{ failToolUpdateSink }

func (pendingToolSummary) FlushIncomplete() []aipapi.Event {
	return []aipapi.Event{{Kind: aipapi.EventTextDelta}}
}

func TestBuildStream_RefusalRetiresWithoutFlushingIncompleteTool(t *testing.T) {
	t.Parallel()
	key := RuntimeKey{Workspace: t.TempDir(), Model: "m", ClientSession: "c"}
	pool := NewRuntimePool(RuntimePoolConfig{})
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetProcess(key, newFakeProcess(t), nil, "sid", "", "acp")
	if _, busy := pool.ClaimForTurn(t.Context(), key, ""); busy {
		t.Fatal("runtime must be claimable")
	}
	sess := &acpProtocolSession{
		proto:     &acpProtocol{spec: refusingTerminalSpec{}, log: slog.Default()},
		cli:       &client{t: &unarySpyTransport{}},
		sessionID: "sid",
	}
	body := `{"jsonrpc":"2.0","id":9,"result":{"stopReason":"refusal"}}` + "\n"
	stream, err := sess.BuildStream(t.Context(), io.NopCloser(strings.NewReader(body)), 9, pool, key, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	managed, ok := stream.(*poolManagedStream)
	if !ok {
		t.Fatalf("stream type %T", stream)
	}
	managed.toolSink = pendingToolSummary{}
	if ev, err := stream.Recv(t.Context()); !errors.Is(err, errRefused) {
		t.Fatalf("Recv = (%v, %v), want terminal refusal", ev, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if rt := pool.Get(key); rt == nil || rt.HasProcess() {
		t.Fatal("terminal refusal left a reusable runtime")
	}
}

// TestBuildStream_NonOptInKeepsLegacyEOFCompletion pins the unchanged default:
// a connector without the policy still treats transport EOF after output as a
// completed turn.
func TestBuildStream_NonOptInKeepsLegacyEOFCompletion(t *testing.T) {
	t.Parallel()
	key := RuntimeKey{Workspace: t.TempDir(), Model: "m", ClientSession: "c"}
	pool := NewRuntimePool(RuntimePoolConfig{})
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetProcess(key, newFakeProcess(t), nil, "sid", "", "acp")
	if _, busy := pool.ClaimForTurn(t.Context(), key, ""); busy {
		t.Fatal("runtime must be claimable")
	}

	body := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}` + "\n"
	sess := &acpProtocolSession{
		proto:     &acpProtocol{spec: legacyOptionsSpec{}, log: slog.Default()},
		cli:       &client{t: &unarySpyTransport{}},
		sessionID: "sid",
	}
	stream, err := sess.BuildStream(context.Background(), io.NopCloser(strings.NewReader(body)), 9, pool, key, 0)
	if err != nil {
		t.Fatal(err)
	}
	var finished bool
	for {
		ev, recvErr := stream.Recv(context.Background())
		if recvErr != nil {
			if !errors.Is(recvErr, io.EOF) {
				t.Fatalf("legacy EOF = %v, want io.EOF", recvErr)
			}
			break
		}
		if ev.Kind == aipapi.EventResponseFinished {
			finished = true
		}
	}
	if !finished {
		t.Fatal("legacy EOF did not synthesize a terminal event")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if rt := pool.Get(key); rt == nil || !rt.HasProcess() {
		t.Fatal("legacy completion must keep the runtime reusable")
	}
}
