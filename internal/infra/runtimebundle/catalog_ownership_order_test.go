package runtimebundle

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/hostcredentials"
)

const catalogOwnershipSnapshot = `{"z":{"id":"z","models":[{"id":"a","tool_call":true}]}}`

func TestBuildModelRuntime_CredentialRejectionClosesCatalogConnectionOnRollback(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		ModelCatalog: config.ModelCatalogConfig{
			ExternalUpdatesEnabled: true,
			UpdateInterval:         "1h",
			SourceURL:              "https://catalog.invalid/snapshot",
			CachePath:              filepath.Join(t.TempDir(), "catalog.json"),
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}

	clientConn, serverConn := net.Pipe()
	conn := &catalogIdleConn{Conn: clientConn}
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	go func() {
		if _, err := http.ReadRequest(bufio.NewReader(serverConn)); err == nil {
			_, _ = fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s",
				len(catalogOwnershipSnapshot), catalogOwnershipSnapshot)
		}
	}()
	client := &http.Client{
		Transport: &http.Transport{
			DialTLSContext: func(_ context.Context, _, _ string) (net.Conn, error) { return conn, nil },
		},
		Timeout: 5 * time.Second,
	}
	idle := make(chan error, 1)
	parent := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		PutIdleConn: func(err error) { idle <- err },
	})
	ledger := NewResourceLedger()
	_, err := buildModelRuntime(parent, buildContext{
		Cfg:     cfg,
		Opts:    &BuildOptions{},
		Parent:  parent,
		HostEnv: catalogRejectedCredentialEnv{},
		Ledger:  ledger,
	}, client, nil, nil)
	select {
	case idleErr := <-idle:
		if idleErr != nil {
			t.Fatalf("initial catalog connection was not pooled: %v", idleErr)
		}
	default:
		t.Fatal("initial catalog refresh did not return a connection to the idle pool")
	}
	if !errors.Is(err, hostcredentials.ErrRoot1Misconfigured) {
		t.Fatalf("expected credential rejection after catalog acquisition, got %v", err)
	}
	if conn.closed.Load() {
		t.Fatal("catalog connection closed before rollback")
	}
	if err := ledger.Rollback(parent); err != nil {
		t.Fatal(err)
	}
	if !conn.closed.Load() {
		t.Fatal("rollback left the catalog connection idle")
	}
}

type catalogIdleConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *catalogIdleConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type catalogRejectedCredentialEnv struct{}

func (catalogRejectedCredentialEnv) Lookup(name string) (string, bool) {
	if name == "OPENAI_API_KEY_1" {
		return "synthetic-credential", true
	}
	return "", false
}

func (catalogRejectedCredentialEnv) Snapshot() []string {
	return []string{"OPENAI_API_KEY_1=synthetic-credential"}
}

func TestStartModelCatalog_ShutdownJoinsPeriodicRefreshBeforeClose(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"rollback", "retirement", "close-only"} {
		t.Run(mode, func(t *testing.T) {
			cachePath := filepath.Join(t.TempDir(), "catalog.json")
			synctest.Test(t, func(t *testing.T) {
				periodic := make(chan struct{})
				canceled := make(chan struct{})
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()

				initial := true
				client := &http.Client{Transport: catalogRoundTripper(func(req *http.Request) (*http.Response, error) {
					if initial {
						initial = false
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(catalogOwnershipSnapshot)),
						}, nil
					}
					close(periodic)
					<-req.Context().Done()
					close(canceled)
					<-release
					return nil, req.Context().Err()
				})}
				ledger := NewResourceLedger()
				cat, err := startModelCatalog(t.Context(), &config.Config{ModelCatalog: config.ModelCatalogConfig{
					ExternalUpdatesEnabled: true,
					SourceURL:              "https://catalog.invalid/snapshot",
					CachePath:              cachePath,
					UpdateInterval:         "1h",
				}}, client, nil, ledger)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := cat.Active(); !ok {
					t.Fatal("initial refresh did not publish synchronously")
				}
				// The real production interval elapses instantly on the bubble's clock.
				select {
				case <-periodic:
				case <-time.After(2 * time.Hour):
					t.Fatal("periodic refresh never started")
				}

				done := make(chan error, 1)
				go func() {
					switch mode {
					case "rollback":
						done <- ledger.Rollback(t.Context())
					case "retirement":
						done <- errors.Join(ledger.Quiesce(t.Context()), ledger.Close(t.Context()))
					default:
						// inventoryLiveSnapshot.Close reaches the ledger directly,
						// without a preceding Quiesce.
						done <- ledger.Close(t.Context())
					}
				}()
				synctest.Wait()
				select {
				case <-canceled:
				default:
					t.Fatal("shutdown did not cancel periodic refresh")
				}
				select {
				case err := <-done:
					t.Fatalf("shutdown returned before periodic refresh finished: %v", err)
				default:
				}
				if err := cat.Start(t.Context()); err == nil {
					t.Fatal("catalog was closed while periodic refresh was still running")
				}

				unblock()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if err := cat.Start(t.Context()); err != nil {
					t.Fatalf("catalog was not closed after joining periodic refresh: %v", err)
				}
				if err := cat.Close(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

type catalogRoundTripper func(*http.Request) (*http.Response, error)

func (f catalogRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type nonCloneableIdleTransport struct {
	idleCalls atomic.Int32
}

func (t *nonCloneableIdleTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected round trip")
}

func (t *nonCloneableIdleTransport) CloseIdleConnections() {
	t.idleCalls.Add(1)
}

func TestCloneCatalogHTTPClientDoesNotClaimNonCloneableInjectedTransport(t *testing.T) {
	t.Parallel()
	transport := &nonCloneableIdleTransport{}
	injected := &http.Client{Transport: transport}
	clone, cleanup := cloneCatalogHTTPClient(injected)
	if clone == injected {
		t.Fatal("catalog client must be a client clone")
	}
	if clone.Transport != transport {
		t.Fatal("non-cloneable transport identity should be shared but non-owned")
	}
	cleanup()
	if got := transport.idleCalls.Load(); got != 0 {
		t.Fatalf("candidate claimed injected transport cleanup: calls=%d", got)
	}
	if !strings.Contains(fmt.Sprintf("%T", clone.Transport), "nonCloneableIdleTransport") {
		t.Fatalf("unexpected transport type %T", clone.Transport)
	}
}
