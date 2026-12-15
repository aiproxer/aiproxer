package adapter

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/host"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestManagedStream_ExternalConnectorCrash(t *testing.T) {
	t.Parallel()
	const env = "AIP_TEST_CONNECTOR_CRASH_CHILD"
	if mode := os.Getenv(env); mode != "" {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := grpc.NewServer()
		backendpluginv1.RegisterBackendPluginServer(server, &crashingConnector{commit: mode == "postcommit"})
		if _, err := fmt.Fprintln(os.Stdout, lis.Addr().String()); err != nil {
			t.Fatal(err)
		}
		if err := server.Serve(lis); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, mode := range []string{"precommit", "postcommit"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagedStream_ExternalConnectorCrash$")
			cmd.Env = append(os.Environ(), env+"="+mode)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			lines := bufio.NewScanner(stdout)
			if !lines.Scan() {
				t.Fatalf("connector did not report its listening address: %v", lines.Err())
			}
			conn, err := grpc.NewClient("passthrough:///"+lines.Text(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDisableRetry())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			neg := backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureAccountingEvidence, backendplugin.FeatureOrderedItems}}
			sess := host.NewSessionForTesting(backendpluginv1.NewBackendPluginClient(conn), conn, "instance", neg)
			var invalidations atomic.Int32
			stream := openPanicTestStream(ctx, t, sess, Options{
				Negotiation: neg, InvalidateGeneration: func() { invalidations.Add(1) },
			})

			committed := mode == "postcommit"
			if !lines.Scan() || lines.Text() != "started" {
				t.Fatalf("connector didn't begin Execute: %q (%v)", lines.Text(), lines.Err())
			}
			if committed {
				ev, err := stream.Recv(ctx)
				if err != nil || ev.Kind != aipapi.EventTextDelta {
					t.Fatalf("connector did not deliver content before crash: kind=%q err=%v", ev.Kind, err)
				}
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exit) {
				t.Fatalf("expected the connector child to exit, got %v", err)
			}
			_, err = stream.Recv(ctx)
			var classified *ClassifiedError
			if !errors.As(err, &classified) || classified.Code != "transport" ||
				classified.Retryable == committed || classified.OutputCommitted != committed {
				t.Fatalf("external crash (committed=%v): got %v", committed, err)
			}
			if invalidations.Load() != 1 {
				t.Fatalf("invalidations = %d, want 1", invalidations.Load())
			}
			if committed {
				evidence := stream.DrainUsageEvidence()
				if len(evidence) != 1 || evidence[0].InputTokens != 13 {
					t.Fatalf("external crash lost observed provider usage: %+v", evidence)
				}
			}
		})
	}
}

type crashingConnector struct {
	backendpluginv1.UnimplementedBackendPluginServer
	commit bool
}

func (c *crashingConnector) Execute(rpc backendpluginv1.BackendPlugin_ExecuteServer) error {
	if _, err := rpc.Recv(); err != nil {
		return err
	}
	bridge := &crashChildStream{rpc}
	if c.commit {
		if err := sendPanicTestEvidence(bridge, nil); err != nil {
			return err
		}
	} else if err := bridge.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccepted}); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(os.Stdout, "started"); err != nil {
		return err
	}
	<-rpc.Context().Done()
	return rpc.Context().Err()
}

type crashChildStream struct {
	backendpluginv1.BackendPlugin_ExecuteServer
}

func (s *crashChildStream) Recv() (backendplugin.ClientFrame, error) {
	msg, err := s.BackendPlugin_ExecuteServer.Recv()
	if err != nil {
		return backendplugin.ClientFrame{}, err
	}
	return backendplugin.ClientFrameFromProto(msg)
}

func (s *crashChildStream) Send(frame backendplugin.ServerFrame) error {
	msg, err := backendplugin.ServerFrameToProto(frame)
	if err != nil {
		return err
	}
	return s.BackendPlugin_ExecuteServer.Send(msg)
}
