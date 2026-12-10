// Package visibilityfixture shares the real Host and management HTTP topology
// for live-visibility integration tests.
package visibilityfixture

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func Config(key, runtimeDSN, connectionMode, scope, upstreamBaseURL string) string {
	return fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  auth_mode: external
access:
  mode: multi_user
  self_defense: {enabled: false}
  geoip: {enabled: false}
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - {key_id: visible-key, principal_id: alice, key: %q, attribution: {tenant_id: tenant-a}}
routing:
  max_attempts: 1
  default_route: "upstream:live-model"
continuity:
  store: postgres
  postgres_dsn: %q
database:
  connection_mode: %s
  schema_mode: verify_only
  max_open_conns: 1
  max_idle_conns: 1
live_visibility: {cluster_scope: %q}
logging: {level: error, format: text}
diagnostics: {enabled: false}
plugins:
  frontends:
    - {id: openai-legacy, enabled: true, config: {}}
  backends:
    - kind: custom-openai-legacy-compatible
      id: upstream
      enabled: true
      config: {backend_prefix: upstream, base_url: %q}
`, key, runtimeDSN, connectionMode, scope, upstreamBaseURL)
}

type Node struct {
	Host       *runtimebundle.Host
	Data       *httptest.Server
	Management *management.Server
	Path       string
	Close      func()
}

func Build(ctx context.Context, t *testing.T, configuration, bearer string) *Node {
	t.Helper()
	node := &Node{Path: filepath.Join(t.TempDir(), "config.yaml")}
	if err := os.WriteFile(node.Path, []byte(configuration), 0o600); err != nil {
		t.Fatal("private config write failed")
	}
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{ConfigPath: node.Path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP})
	if err != nil {
		t.Fatal("actual Host build failed: prepare continuity and live-inventory through direct-admin migration before the gate")
	}
	node.Host = host
	node.Close = sync.OnceFunc(func() {
		if node.Management != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := node.Management.Shutdown(shutCtx)
			cancel()
			if err != nil {
				t.Error("management shutdown failed")
			}
		}
		if node.Data != nil {
			node.Data.Close()
		}
		hostCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := host.Close(hostCtx); err != nil {
			t.Error("Host close failed")
		}
	})
	t.Cleanup(node.Close)
	node.Data = httptest.NewServer(host.HTTPHandler())
	node.Management, err = management.New(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	if err = node.Management.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return node
}

func (n *Node) Watch(ctx context.Context, t *testing.T, bearer, query string) (*http.Response, *bufio.Reader) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+n.Management.Addr()+"/calls/watch"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	client := &http.Client{Timeout: 60 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("protected watch open failed")
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response, bufio.NewReader(response.Body)
}

type Event struct {
	ID    string
	Type  string
	Data  string
	Reset bool
}

func ReadEvent(t *testing.T, br *bufio.Reader) Event {
	t.Helper()
	return readEvent(t, br, false)
}

func ReadEventOrHeartbeat(t *testing.T, br *bufio.Reader) Event {
	t.Helper()
	return readEvent(t, br, true)
}

func readEvent(t *testing.T, br *bufio.Reader, includeHeartbeat bool) Event {
	t.Helper()
	var ev Event
	var envelope struct {
		Reset bool `json:"reset"`
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("cluster watch stream ended: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if ev.Data == "" {
				continue
			}
			if err := json.Unmarshal([]byte(ev.Data), &envelope); err != nil {
				t.Fatalf("cluster watch data not JSON: %v", err)
			}
			ev.Reset = envelope.Reset
			return ev
		}
		switch {
		case strings.HasPrefix(line, ":"):
			if includeHeartbeat {
				return Event{Type: "heartbeat"}
			}
		case strings.HasPrefix(line, "id:"):
			ev.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			ev.Type = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			ev.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		default:
			t.Fatalf("unexpected SSE line %q", line)
		}
	}
}

func CheckFrame(t *testing.T, data string, secrets ...string) {
	t.Helper()
	if len(data) == 0 || len(data) > 2<<20 {
		t.Fatalf("watch frame bound violated: %d bytes", len(data))
	}
	for _, secret := range secrets {
		if strings.Contains(data, secret) {
			t.Fatal("watch frame leaked content or credential")
		}
	}
}
