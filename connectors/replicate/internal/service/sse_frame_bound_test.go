package service

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestSSEPredictionStream_RejectsUnboundedDataFrame(t *testing.T) {
	line := "data: " + strings.Repeat("x", 32<<10) + "\n"
	body := io.NopCloser(strings.NewReader(strings.Repeat(line, (maxSSEFrameBytes/(32<<10))+2)))
	stream := newSSEPredictionStream(context.Background(), body, "", "", nil)

	if _, err := stream.Recv(context.Background()); err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	_, err := stream.Recv(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("unbounded SSE frame error = %v, want frame size bound", err)
	}
}

func TestSSEPredictionStream_ScannerErrorSuppressesPartialTrailingFrame(t *testing.T) {
	line := "data: " + strings.Repeat("x", 32<<10) + "\n"
	body := strings.Repeat(line, 4) + "data: " + strings.Repeat("y", maxSSEFrameBytes+4096)
	stream := newSSEPredictionStream(context.Background(), io.NopCloser(strings.NewReader(body)), "", "", nil)

	if _, err := stream.Recv(context.Background()); err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	if _, err := stream.Recv(context.Background()); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("second Recv err = %v, want scanner token-too-long error, not partial trailing data", err)
	}
}
