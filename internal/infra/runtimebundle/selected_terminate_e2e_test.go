package runtimebundle_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

type selectedUsageObserver struct{ events chan usage.Event }

func (o selectedUsageObserver) OnUsage(_ context.Context, ev usage.Event) error {
	o.events <- ev
	return nil
}

func TestSelectedTerminate_StockHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	selectedRelease, siblingRelease := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
			return
		}
		var req struct{ Messages []struct{ Content string } }
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 {
			w.WriteHeader(400)
			return
		}
		prompt := req.Messages[len(req.Messages)-1].Content
		opens.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		const chunk = "data: {\"id\":\"chatcmpl-selected\",\"model\":\"live-model\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,"
		// Usage precedes the visible barrier, so withdrawal cannot discard unread evidence.
		_, _ = io.WriteString(w, chunk+`"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`+"\n\n")
		_, _ = fmt.Fprintf(w, chunk+"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\n", prompt+"-before")
		if http.NewResponseController(w).Flush() != nil {
			return
		}
		var release <-chan struct{}
		switch prompt {
		case "selected":
			release = selectedRelease
		case "sibling":
			release = siblingRelease
		}
		if release != nil {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprintf(w, chunk+"\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", prompt+"-after")
	}))
	defer up.Close()
	defer cancel()
	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 3
  default_route: "upstream:live-model"
continuity:
  in_memory: true
  store: memory
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: upstream
      enabled: true
      config:
        backend_prefix: upstream
        base_url: %q
`, up.URL+"/v1")
	path := filepath.Join(t.TempDir(), "selected.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	observed := make(chan usage.Event, 32)
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP, Production: runtimebundle.ProductionOptions{UsageObservers: []usage.Observer{selectedUsageObserver{observed}}}})
	if err != nil {
		t.Fatal(err)
	}
	hostServeCleanup(t, host)
	data := httptest.NewServer(host.HTTPHandler())
	defer data.Close()
	defer cancel()
	const bearer = "management-selected-token-12345"
	mgmt, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(mgmt.Mux())
	defer admin.Close()
	type liveStream struct {
		headers http.Header
		reader  *bufio.Reader
		prefix  string
	}
	open := func(prompt string, prior http.Header) liveStream {
		t.Helper()
		body := fmt.Sprintf(`{"model":"upstream:live-model","stream":true,"messages":[{"role":"user","content":%q}]}`, prompt)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, data.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if prior != nil {
			req.Header.Set(aipsdk.HeaderSessionID, prior.Get(aipsdk.HeaderSessionID))
			req.Header.Set(aipsdk.HeaderResumeToken, prior.Get(aipsdk.HeaderResumeToken))
		}
		resp, err := data.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("open %s: %d %s", prompt, resp.StatusCode, body)
		}
		reader := bufio.NewReader(resp.Body)
		var prefix strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			prefix.WriteString(line)
			if strings.Contains(line, prompt+"-before") {
				break
			}
		}
		return liveStream{resp.Header, reader, prefix.String()}
	}
	finish := func(s liveStream, prompt string) {
		t.Helper()
		tail, err := io.ReadAll(s.reader)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(tail), prompt+"-after") || !strings.Contains(string(tail), `"finish_reason":"stop"`) || !strings.Contains(string(tail), "[DONE]") {
			t.Fatalf("surviving turn %s: %s", prompt, tail)
		}
	}
	// Resume two overlapping executions from the same real, completed lineage.
	seed := open("seed", nil)
	finish(seed, "seed")
	selected := open("selected", seed.headers)
	aID := selected.headers.Get(aipsdk.HeaderALegID)
	if aID == "" || seed.headers.Get(aipsdk.HeaderALegID) != aID {
		t.Fatal("fixture did not resume lineage")
	}
	request := func(method, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, admin.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := admin.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("management response cacheable")
		}
		return resp.StatusCode, string(raw)
	}
	status, inventory := request(http.MethodGet, "/calls", "")
	var rows []struct {
		ALegID string `json:"a_leg_id"`
		Turns  []struct {
			BLegs []struct {
				ID    string `json:"b_leg_id"`
				State string `json:"state"`
			} `json:"b_legs"`
		} `json:"turns"`
	}
	if status != 200 || json.Unmarshal([]byte(inventory), &rows) != nil || len(rows) != 1 || rows[0].ALegID != aID || len(rows[0].Turns) != 1 {
		t.Fatalf("live inventory: %d %s", status, inventory)
	}
	bID := ""
	for _, turn := range rows[0].Turns {
		for _, b := range turn.BLegs {
			if b.State == "bridged" && bID == "" {
				bID = b.ID
			}
		}
	}
	if bID == "" {
		t.Fatalf("no bridged target in %s", inventory)
	}
	sibling := open("sibling", seed.headers)
	if sibling.headers.Get(aipsdk.HeaderALegID) != aID {
		t.Fatal("fixture did not create same-A-leg overlapping executions")
	}
	status, inventory = request(http.MethodGet, "/calls", "")
	if status != 200 || json.Unmarshal([]byte(inventory), &rows) != nil || len(rows) != 1 || len(rows[0].Turns) != 2 {
		t.Fatalf("sibling inventory: %d %s", status, inventory)
	}
	route := "/calls/" + aID + "/b-legs/" + bID + "/terminate"
	status, body := request(http.MethodPost, route, `{"reason":"private-operator-note"}`)
	if status != 200 || !strings.Contains(body, `"accepted":true`) || !strings.Contains(body, bID) {
		t.Fatalf("selected management acceptance: %d %s", status, body)
	}
	tail, err := io.ReadAll(selected.reader)
	if err != nil {
		t.Fatal(err)
	}
	wire := selected.prefix + string(tail)
	// Same #2400 chat oracle as frontendpipe.TestOperatorTerminate_ProtocolFailureAfterCommit.
	if strings.Count(wire, `"error"`) != 1 || !strings.Contains(wire, "call terminated by operator") || !strings.Contains(wire, "selected-before") || strings.Contains(wire, "[DONE]") || strings.Contains(wire, `"finish_reason":"stop"`) || strings.Contains(wire, "selected-after") || strings.Contains(wire, "private-operator-note") {
		t.Fatalf("selected failure terminal: %s", wire)
	}
	usageSeen := false
	for !usageSeen {
		select {
		case ev := <-observed:
			if ev.BLegID == bID && ev.InputTokens == 11 && ev.OutputTokens == 7 {
				usageSeen = true
			}
		case <-ctx.Done():
			t.Fatal("accepted attempt usage evidence lost")
		}
	}
	close(siblingRelease)
	finish(sibling, "sibling")
	later := open("later", seed.headers)
	finish(later, "later")
	if later.headers.Get(aipsdk.HeaderALegID) != aID {
		t.Fatal("later turn lost lineage")
	}
	if opens.Load() != 4 {
		t.Fatalf("transparent retry/continuation: opens=%d", opens.Load())
	}
	if status, body := request(http.MethodPost, route, `{}`); status != 404 {
		t.Fatalf("ended target: %d %s", status, body)
	}
}
