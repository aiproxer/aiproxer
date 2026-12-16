package backendplugin_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type panicRecoveryInstance struct {
	*stubInstance
	panicExecute *atomic.Bool
}

func (i *panicRecoveryInstance) Execute(stream backendplugin.ExecuteStream) error {
	if i.panicExecute.CompareAndSwap(true, false) {
		panic("connector-private-panic-payload")
	}
	return i.stubInstance.Execute(stream)
}

type panicRecoveryService struct {
	*stubService
	panicConfigure atomic.Bool
	panicExecute   atomic.Bool
}

func (s *panicRecoveryService) Configure(ctx context.Context, req backendplugin.ConfigureRequest) (backendplugin.ConfiguredInstance, error) {
	if s.panicConfigure.CompareAndSwap(true, false) {
		panic("connector-private-panic-payload")
	}
	inst, err := s.stubService.Configure(ctx, req)
	if err != nil {
		return nil, err
	}
	stub, ok := inst.(*closeCountingInstance)
	if !ok {
		return inst, nil
	}
	return &panicRecoveryInstance{stubInstance: &stub.stubInstance, panicExecute: &s.panicExecute}, nil
}

func TestGRPCServer_PanickingConfigureReturnsInternalAndServerSurvives(t *testing.T) {
	t.Parallel()
	svc := &panicRecoveryService{stubService: &stubService{}}
	client, stop := startBufServerWithOptions(t, svc, backendplugin.TransportServerOptions(0)...)
	defer stop()

	token := negotiateOK(t, client)
	svc.panicConfigure.Store(true)
	_, err := client.Configure(context.Background(), &backendpluginv1.ConfigureRequest{
		InstanceId: "inst", FactoryKind: "stub", ConfigYaml: []byte("k: v\n"),
		NegotiationToken: token,
		RuntimePolicy: &backendpluginv1.RuntimePolicy{
			DisableTransportRetries: true, MaxRequestBytes: 1 << 20,
		},
	})
	assertIsolatedPanicStatus(t, err)
	if strings.Contains(err.Error(), "connector-private-panic-payload") {
		t.Fatalf("panic payload leaked to client: %v", err)
	}

	if _, err := client.Configure(context.Background(), &backendpluginv1.ConfigureRequest{
		InstanceId: "inst", FactoryKind: "stub", ConfigYaml: []byte("k: v\n"),
		NegotiationToken: negotiateOK(t, client),
		RuntimePolicy: &backendpluginv1.RuntimePolicy{
			DisableTransportRetries: true, MaxRequestBytes: 1 << 20,
		},
	}); err != nil {
		t.Fatalf("configure after isolated panic: %v", err)
	}
}

func TestGRPCServer_PanickingExecuteReturnsInternalAndServerSurvives(t *testing.T) {
	t.Parallel()
	svc := &panicRecoveryService{stubService: &stubService{}}
	client, stop := startBufServerWithOptions(t, svc, backendplugin.TransportServerOptions(0)...)
	defer stop()

	configureWithRequestCap(t, client, "inst", 1<<20)
	svc.panicExecute.Store(true)
	err := runStartFrame(t, client, "inst", "hello")
	assertIsolatedPanicStatus(t, err)
	if strings.Contains(err.Error(), "connector-private-panic-payload") {
		t.Fatalf("panic payload leaked to client: %v", err)
	}

	if err := runStartFrame(t, client, "inst", "hello"); err != nil {
		t.Fatalf("execute after isolated panic: %v", err)
	}
}

func assertIsolatedPanicStatus(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("panicking RPC returned success")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Fatalf("status code = %s, want %s (%v)", code, codes.Internal, err)
	}
	if msg := status.Convert(err).Message(); msg != "connector: isolated panic" {
		t.Fatalf("status message = %q, want bounded isolated panic text", msg)
	}
}
