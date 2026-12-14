package openrouter_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connector-support/openaicompat"
	"github.com/aiproxer/aiproxer/connectors/openrouter/internal/service"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestStreamedBlobReachesOpenRouterRequestBody(t *testing.T) {
	t.Parallel()
	payload := "streamed-openrouter-" + strings.Repeat("x", 5<<20)
	var (
		mu       sync.Mutex
		captured []byte
		requests int
	)
	srv := httptest.NewServer(openaicompat.NewEmulator(openaicompat.EmulatorConfig{
		RequireBearer: false,
		OnRequestBody: func(body []byte) {
			mu.Lock()
			captured = append([]byte(nil), body...)
			requests++
			mu.Unlock()
		},
	}))
	t.Cleanup(srv.Close)

	desc, err := service.New().Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	offer := backendplugin.ProtocolOffer{
		Major:                   backendplugin.ProtocolMajorV2,
		Minor:                   desc.ProtocolMinor,
		Features:                append([]backendplugin.Feature(nil), desc.Features...),
		DisableTransportRetries: true,
	}
	start := bufconnHostWithOffer(
		service.FactoryKind,
		[]byte("base_url: "+srv.URL+"\n"),
		backendplugin.SecretBundle{Values: map[string][]byte{"api_key": []byte("test")}},
		offer,
	)
	sess, cleanup, err := start(context.Background(), service.New())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	text := ""
	inv := backendplugin.Invocation{
		RequestID: "streamed-request", AttemptID: "attempt", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "emu-model",
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "msg-0", Status: "completed", Role: backendplugin.RoleUser,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Blobs: []backendplugin.InvocationBlob{{
			ID:     "0",
			Length: uint64(len(payload)),
			SHA256: sha256.Sum256([]byte(payload)),
			Slot:   backendplugin.InvocationBlobSlot{Plane: backendplugin.InvocationBlobPlaneItemContent, ItemIndex: 0, PartIndex: 0, Field: backendplugin.InvocationBlobFieldText},
		}},
	}
	frames := []backendplugin.ClientFrame{{
		Kind: backendplugin.ClientFrameStart, InstanceID: "contract", Invocation: &inv,
	}}
	const chunk = 64 << 10
	for offset := 0; offset < len(payload); offset += chunk {
		end := min(offset+chunk, len(payload))
		frames = append(frames, backendplugin.ClientFrame{
			Kind:       backendplugin.ClientFrameBlobChunk,
			InstanceID: "contract",
			BlobChunk: &backendplugin.InvocationBlobChunk{
				ID: "0", Offset: uint64(offset), Data: []byte(payload[offset:end]), Final: end == len(payload),
			},
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream := &queuedFrames{ctx: ctx, frames: frames}
	if err := sess.Execute(stream); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !stream.terminalSuccess() {
		t.Fatal("connector must finish the streamed attempt successfully")
	}

	mu.Lock()
	body := append([]byte(nil), captured...)
	mu.Unlock()
	if !bytes.Contains(body, []byte(payload)) {
		t.Fatalf("provider request body does not contain the streamed payload (bytes=%d)", len(body))
	}

	t.Run("cancel before upstream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		withdrawn := &queuedFrames{ctx: ctx, frames: []backendplugin.ClientFrame{
			frames[0],
			{Kind: backendplugin.ClientFrameCancel, InstanceID: "contract", CancelReason: backendplugin.CancelReasonClient},
		}}
		if err := sess.Execute(withdrawn); !errors.Is(err, context.Canceled) {
			t.Fatalf("execute after cancellation: %v", err)
		}
		var validator backendplugin.StreamValidator
		for _, frame := range withdrawn.sent {
			if err := validator.Push(frame); err != nil {
				t.Fatal(err)
			}
		}
		if len(withdrawn.sent) != 3 || withdrawn.sent[1].CancelOutcome == nil || !withdrawn.sent[1].CancelOutcome.Acknowledged || withdrawn.sent[2].Terminal == nil || withdrawn.sent[2].Terminal.Status != backendplugin.TerminalCancelled {
			t.Fatalf("expected cancellation acknowledgement and terminal, got %v", withdrawn.sent)
		}
		mu.Lock()
		defer mu.Unlock()
		if requests != 1 {
			t.Fatalf("withdrawn Execute reached upstream, total requests=%d", requests)
		}
	})
}

type queuedFrames struct {
	ctx    context.Context
	frames []backendplugin.ClientFrame
	next   int
	mu     sync.Mutex
	sent   []backendplugin.ServerFrame
}

func (s *queuedFrames) Context() context.Context { return s.ctx }

func (s *queuedFrames) Recv() (backendplugin.ClientFrame, error) {
	if s.next < len(s.frames) {
		frame := s.frames[s.next]
		s.next++
		return frame, nil
	}
	<-s.ctx.Done()
	return backendplugin.ClientFrame{}, io.EOF
}

func (s *queuedFrames) Send(frame backendplugin.ServerFrame) error {
	s.mu.Lock()
	s.sent = append(s.sent, frame)
	s.mu.Unlock()
	return nil
}

func (s *queuedFrames) terminalSuccess() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, frame := range s.sent {
		if frame.Kind == backendplugin.ServerFrameTerminal && frame.Terminal != nil && frame.Terminal.Status == backendplugin.TerminalSuccess {
			return true
		}
	}
	return false
}
