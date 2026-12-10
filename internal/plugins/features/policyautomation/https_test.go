package policyautomation_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
)

type auditEvents chan slog.Record

func (auditEvents) Enabled(context.Context, slog.Level) bool        { return true }
func (a auditEvents) Handle(_ context.Context, r slog.Record) error { a <- r.Clone(); return nil }
func (a auditEvents) WithAttrs([]slog.Attr) slog.Handler            { return a }
func (a auditEvents) WithGroup(string) slog.Handler                 { return a }

func waitSourceEvent(t *testing.T, events auditEvents, id, event string) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case record := <-events:
			var source, kind string
			record.Attrs(func(attr slog.Attr) bool {
				switch attr.Key {
				case "source":
					source = attr.Value.String()
				case "event":
					kind = attr.Value.String()
				}
				return true
			})
			if source == id && kind == event {
				return
			}
		case <-timeout.C:
			t.Fatalf("source %s never reported %s", id, event)
		}
	}
}

func TestService_ActualTLSClientDecodedBoundAndNoRedirect(t *testing.T) {
	small, err := gzipResponse("198.51.100.1\n")
	if err != nil {
		t.Fatal(err)
	}
	smallBytes, err := io.ReadAll(small.Body)
	_ = small.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	large, err := gzipResponse("198.51.100.2\n" + strings.Repeat("#\n", (1<<20)/2))
	if err != nil {
		t.Fatal(err)
	}
	largeBytes, err := io.ReadAll(large.Body)
	_ = large.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var redirectTargets atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			redirectTargets.Add(1)
			_, _ = w.Write([]byte("198.51.100.3\n"))
		default:
			w.Header().Set("Content-Encoding", "gzip")
			if r.URL.Path == "/large" {
				_, _ = w.Write(largeBytes)
			} else {
				_, _ = w.Write(smallBytes)
			}
		}
	}))
	defer server.Close()
	client := server.Client()
	defer client.CloseIdleConnections()
	owner := coregeoip.NewIPBlocks(time.Now)
	events := make(auditEvents, 32)
	s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(owner), HTTPClient: client, Logger: slog.New(events)})
	if err != nil {
		t.Fatal(err)
	}
	defer closeService(t, s)
	for _, path := range []string{"small", "large", "redirect"} {
		def := definition(path)
		def.URL = server.URL + "/" + path
		putSource(t, s, path, def)
		event := "degraded"
		if path == "small" {
			event = "active"
		}
		waitSourceEvent(t, events, path, event)
	}
	assertDenied(t, owner, "198.51.100.1", true)
	assertDenied(t, owner, "198.51.100.2", false)
	assertDenied(t, owner, "198.51.100.3", false)
	if redirectTargets.Load() != 0 {
		t.Fatal("service followed redirect through actual TLS client")
	}
	states := s.Snapshot().Sources
	if states[0].ID != "large" || states[0].Outcome != "invalid_feed" || states[1].ID != "redirect" || states[1].Outcome != "acquisition" {
		t.Fatalf("actual client failure status: %+v", states)
	}
	if client.CheckRedirect != nil || client.Timeout != 0 {
		t.Fatal("borrowed TLS client policy was mutated")
	}
}
