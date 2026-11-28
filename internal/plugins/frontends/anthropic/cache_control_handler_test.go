package anthropic_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type cacheControlContextExecutor struct {
	called bool
	strict bool
	call   *aipapi.Call
}

func (e *cacheControlContextExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.called = true
	e.strict = capabilities.StrictCacheControl(ctx)
	e.call = call
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "ok"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (e *cacheControlContextExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return nil
}
func (e *cacheControlContextExecutor) WallClock() func() time.Time { return nil }

type cacheControlWarnSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *cacheControlWarnSink) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (s *cacheControlWarnSink) Handle(_ context.Context, record slog.Record) error {
	var line strings.Builder
	line.WriteString(record.Message)
	record.Attrs(func(attr slog.Attr) bool {
		line.WriteString(" ")
		line.WriteString(attr.Key)
		line.WriteString("=")
		line.WriteString(attr.Value.String())
		return true
	})
	s.mu.Lock()
	s.lines = append(s.lines, line.String())
	s.mu.Unlock()
	return nil
}

func (s *cacheControlWarnSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *cacheControlWarnSink) WithGroup(string) slog.Handler      { return s }

func (s *cacheControlWarnSink) count(key, value string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	needle := " " + key + "=" + value
	found := 0
	for _, line := range s.lines {
		if strings.Contains(line, needle) {
			found++
		}
	}
	return found
}

func serveCacheControlRequest(t *testing.T, h *anthropic.Handler, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHandler_BindsConfiguredCacheControlPolicyToExecutionContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy string
		wantStrict   bool
	}{
		{name: "unset_defaults_to_serve", policy: "", wantStrict: false},
		{name: "serve", policy: "serve", wantStrict: false},
		{name: "reject", policy: "reject", wantStrict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec := &cacheControlContextExecutor{}
			h := &anthropic.Handler{
				Exec:                 exec,
				DefaultRouteSelector: cacheControlTestRoute,
				Config:               anthropic.Config{CacheControlPolicy: tc.policy},
			}
			rr := serveCacheControlRequest(t, h, cacheControlRequest(""))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
			}
			if !exec.called {
				t.Fatal("executor was not called")
			}
			if exec.strict != tc.wantStrict {
				t.Fatalf("strict fact = %v, want %v", exec.strict, tc.wantStrict)
			}
		})
	}
}

func TestHandler_StrictCacheControlRefusesUnsupportedBreakpointBeforeExecutor(t *testing.T) {
	t.Parallel()
	exec := &cacheControlContextExecutor{}
	h := &anthropic.Handler{
		Exec:                 exec,
		DefaultRouteSelector: cacheControlTestRoute,
		Config:               anthropic.Config{CacheControlPolicy: "reject"},
	}
	rr := serveCacheControlRequest(t, h, cacheControlBlockBody("nested_tool_result", "tool_result"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if exec.called {
		t.Fatal("strict refusal reached the executor")
	}
}

func TestHandler_ReportsEachUnsupportedCacheControlClassOncePerGeneration(t *testing.T) {
	t.Parallel()
	sink := &cacheControlWarnSink{}
	exec := &cacheControlContextExecutor{}
	h := &anthropic.Handler{
		Exec:                 exec,
		DefaultRouteSelector: cacheControlTestRoute,
		Log:                  slog.New(sink),
		Config:               anthropic.Config{CacheControlPolicy: "serve"},
	}
	body := []byte(`{
  "model":"claude-3-5-haiku-20241022",
  "max_tokens":64,
  "system":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QQ=="},"cache_control":{"type":"ephemeral"}}],
  "tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
  "messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QQ=="},"cache_control":{"type":"ephemeral"}}]}]
}`)
	for range 2 {
		rr := serveCacheControlRequest(t, h, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	}
	if !exec.called {
		t.Fatal("executor was not called")
	}
	for _, class := range []string{"system", "message_content"} {
		if got := sink.count("class", class); got != 1 {
			t.Fatalf("warning count for %s = %d, want 1; lines=%v", class, got, sink.lines)
		}
	}
	if got := sink.count("class", "tool"); got != 0 {
		t.Fatalf("supported tool breakpoint was reported as a loss: %d", got)
	}
	for _, line := range sink.lines {
		if strings.Contains(line, "ephemeral") || strings.Contains(line, "ping") {
			t.Fatalf("warning echoed request content: %q", line)
		}
	}
}
