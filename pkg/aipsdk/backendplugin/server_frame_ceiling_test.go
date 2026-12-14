package backendplugin_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// startBufServerWithOptions starts a buffer-connection plugin server built with
// extra gRPC server options, mirroring the production Serve path.
func startBufServerWithOptions(t *testing.T, svc backendplugin.Service, opts ...grpc.ServerOption) (backendpluginv1.BackendPluginClient, func()) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(opts...)
	backendpluginv1.RegisterBackendPluginServer(gs, backendplugin.NewGRPCServer(testOffer(), svc))
	go func() { _ = gs.Serve(lis) }()
	dialer := func(context.Context, string) (net.Conn, error) { return lis.Dial() }
	conn, err := grpc.NewClient("passthrough:///buf", grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	return backendpluginv1.NewBackendPluginClient(conn), func() {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	}
}

func configureWithRequestCap(t *testing.T, client backendpluginv1.BackendPluginClient, instanceID string, maxRequestBytes uint64) {
	t.Helper()
	token := negotiateOK(t, client)
	if _, err := client.Configure(context.Background(), &backendpluginv1.ConfigureRequest{
		InstanceId: instanceID, FactoryKind: "stub", ConfigYaml: []byte("k: v\n"),
		NegotiationToken: token,
		RuntimePolicy: &backendpluginv1.RuntimePolicy{
			DisableTransportRetries: true,
			MaxRequestBytes:         maxRequestBytes,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func runStartFrame(t *testing.T, client backendpluginv1.BackendPluginClient, instanceID, text string) error {
	t.Helper()
	stream, err := client.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&backendpluginv1.ExecuteClientFrame{
		Kind:       backendpluginv1.ClientFrameKind_CLIENT_FRAME_KIND_START,
		InstanceId: instanceID,
		Invocation: &backendpluginv1.Invocation{
			RequestId: "r", AttemptId: "a", ALegId: "aleg", BLegId: "bleg", CanonicalModelId: "m",
			Items: []*backendpluginv1.InvocationItem{{
				Kind: "message", Id: "m1", Status: "completed", Role: backendpluginv1.Role_ROLE_USER,
				Content: []*backendpluginv1.InvocationContentPart{{Kind: backendpluginv1.PartKind_PART_KIND_TEXT, Text: &text}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = stream.CloseSend()
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func TestGRPCServer_ClientFrameCeilingFollowsConfiguredRequestPolicy(t *testing.T) {
	t.Parallel()
	client, stop := startBufServer(t, &stubService{})
	defer stop()

	// Two instances with different declared request caps on the same server
	// prove the ceiling is per configured instance, not a process constant.
	configureWithRequestCap(t, client, "wide", 32<<20)
	configureWithRequestCap(t, client, "narrow", 2<<20)

	payload := strings.Repeat("x", (2<<20)+1024)

	if err := runStartFrame(t, client, "wide", payload); err != nil {
		t.Fatalf("instance with declared 32 MiB request cap rejected a 2 MiB start frame: %v", err)
	}
	if err := runStartFrame(t, client, "narrow", payload); err == nil {
		t.Fatal("instance with declared 2 MiB request cap accepted an oversized start frame")
	}
}

func TestGRPCServer_TransportAdmitsPolicySizedStartFrameAboveGRPCDefault(t *testing.T) {
	t.Parallel()
	client, stop := startBufServerWithOptions(t, &stubService{}, backendplugin.TransportServerOptions(32<<20)...)
	defer stop()

	configureWithRequestCap(t, client, "wide", 32<<20)

	// Above grpc-go's 4 MiB default receive limit, below the declared cap.
	payload := strings.Repeat("x", 5<<20)
	if err := runStartFrame(t, client, "wide", payload); err != nil {
		t.Fatalf("policy-admissible 5 MiB start frame rejected: %v", err)
	}
}

func TestGRPCServer_SmallExecuteCeilingPreservesConfigureBudget(t *testing.T) {
	t.Parallel()
	const executeCap = 128 << 10
	client, stop := startBufServerWithOptions(t, &stubService{}, backendplugin.TransportServerOptions(executeCap)...)
	defer stop()

	token := negotiateOK(t, client)
	resp, err := client.Configure(t.Context(), &backendpluginv1.ConfigureRequest{
		InstanceId:       "narrow",
		FactoryKind:      "stub",
		ConfigYaml:       []byte("key: " + strings.Repeat("x", executeCap) + "\n"),
		NegotiationToken: token,
		RuntimePolicy: &backendpluginv1.RuntimePolicy{
			DisableTransportRetries: true,
			MaxRequestBytes:         executeCap,
			MaxStreamFrameBytes:     executeCap,
		},
	})
	if err != nil || resp.GetInstanceId() != "narrow" {
		t.Fatalf("Configure within the YAML budget: instance=%q err=%v", resp.GetInstanceId(), err)
	}
	if err := runStartFrame(t, client, "narrow", strings.Repeat("x", executeCap)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized Execute should fail instance validation, got %v", err)
	}
}
