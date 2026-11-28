package host

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc"
)

func TestSession_ExecuteContainsHostPumpPanics(t *testing.T) {
	t.Parallel()
	const env = "AIP_TEST_EXECUTE_HOST_PANIC"
	if fault := os.Getenv(env); fault != "" {
		testExecuteHostPanic(t, fault)
		return
	}
	for _, fault := range []string{"input_recv", "input_send", "input_conversion", "close_send", "output_recv", "output_send", "stream_close", "report_error"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSession_ExecuteContainsHostPumpPanics$")
			cmd.Env = append(os.Environ(), env+"="+fault)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("host fault %s: %v\n%s", fault, err, out)
			}
		})
	}
}

const hostPanicPayload = "test-private-host-panic-payload"

func testExecuteHostPanic(t *testing.T, fault string) {
	t.Helper()
	client := &panicExecuteClient{fault: fault}
	s := &Session{client: client}
	input := &panicHostInput{ctx: t.Context(), fault: fault}
	err := s.Execute(input)
	if err == nil || strings.Contains(err.Error(), hostPanicPayload) {
		t.Fatalf("expected a safe host failure, got %v", err)
	}
	if fault != "input_conversion" && !strings.Contains(err.Error(), "isolated panic") {
		t.Fatalf("expected a host panic error, got %v", err)
	}
	if input.closes != 1 || client.ctx.Err() == nil {
		t.Fatalf("cleanup: stream closes=%d RPC context error=%v", input.closes, client.ctx.Err())
	}
	if fault == "input_send" && !client.stream.closeSent {
		t.Fatal("send panic left the send lock held or skipped joining the input pump")
	}

	// A subsequent Execute can acquire the same session rather than waiting
	// behind a leaked lifecycle entry or lock.
	client.fault = ""
	if err := s.Execute(&panicHostInput{ctx: t.Context()}); err != nil {
		t.Fatalf("next healthy Execute: %v", err)
	}
}

type panicExecuteClient struct {
	backendpluginv1.BackendPluginClient
	fault  string
	ctx    context.Context
	stream *panicExecuteRPC
}

func (c *panicExecuteClient) Execute(ctx context.Context, _ ...grpc.CallOption) (backendpluginv1.BackendPlugin_ExecuteClient, error) {
	c.ctx = ctx
	c.stream = &panicExecuteRPC{ctx: ctx, fault: c.fault, sendClosed: make(chan struct{})}
	return c.stream, nil
}

type panicExecuteRPC struct {
	backendpluginv1.BackendPlugin_ExecuteClient
	ctx        context.Context
	fault      string
	sendClosed chan struct{}
	closeSent  bool
	terminal   bool
}

func (s *panicExecuteRPC) Send(*backendpluginv1.ExecuteClientFrame) error {
	if s.fault == "input_send" {
		panic(hostPanicPayload)
	}
	return nil
}

func (s *panicExecuteRPC) CloseSend() error {
	s.closeSent = true
	close(s.sendClosed)
	if s.fault == "close_send" {
		panic(hostPanicPayload)
	}
	return nil
}

func (s *panicExecuteRPC) Recv() (*backendpluginv1.ExecuteServerFrame, error) {
	switch s.fault {
	case "output_recv":
		panic(hostPanicPayload)
	case "input_recv", "input_send", "input_conversion", "report_error":
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
	if !s.terminal {
		s.terminal = true
		return &backendpluginv1.ExecuteServerFrame{
			Kind: backendpluginv1.ServerFrameKind_SERVER_FRAME_KIND_TERMINAL, Sequence: 1,
			Terminal: &backendpluginv1.Terminal{Status: backendpluginv1.TerminalStatus_TERMINAL_STATUS_SUCCESS},
		}, nil
	}
	<-s.sendClosed
	return nil, io.EOF
}

type panicHostInput struct {
	ctx    context.Context
	fault  string
	sent   bool
	closes int
}

func (s *panicHostInput) Context() context.Context { return s.ctx }
func (s *panicHostInput) Recv() (backendplugin.ClientFrame, error) {
	switch s.fault {
	case "input_recv":
		panic(hostPanicPayload)
	case "report_error":
		return backendplugin.ClientFrame{}, panickingHostError{}
	case "input_conversion":
		return backendplugin.ClientFrame{Kind: backendplugin.ClientFrameCancel, CancelReason: "invalid"}, nil
	}
	if s.sent {
		return backendplugin.ClientFrame{}, io.EOF
	}
	s.sent = true
	return backendplugin.ClientFrame{Kind: backendplugin.ClientFrameCancel, InstanceID: "fake", CancelReason: backendplugin.CancelReasonClient}, nil
}

func (s *panicHostInput) Send(backendplugin.ServerFrame) error {
	if s.fault == "output_send" {
		panic(hostPanicPayload)
	}
	return nil
}

func (s *panicHostInput) Close() error {
	s.closes++
	if s.fault == "stream_close" {
		panic(hostPanicPayload)
	}
	return nil
}

type panickingHostError struct{}

func (panickingHostError) Error() string { return "host input failure" }
func (panickingHostError) Is(error) bool { panic(hostPanicPayload) }
