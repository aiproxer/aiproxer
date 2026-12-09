package runtimebundle

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

func TestRawCaptureLifetimeWarning(t *testing.T) {
	t.Parallel()
	first := stubRawSink{id: "first-capture-id"}
	second := stubRawSink{id: "second-capture-id"}
	marked := httpcontract.CopyingRawCapture(first)
	for _, tc := range []struct {
		name  string
		sinks []traffic.RawCaptureSink
		warn  bool
	}{
		{name: "disabled"},
		{name: "all proven", sinks: []traffic.RawCaptureSink{marked, httpcontract.CopyingRawCapture(second)}},
		{name: "custom single", sinks: []traffic.RawCaptureSink{second}, warn: true},
		{name: "mixed with multiple unclassified sinks", sinks: []traffic.RawCaptureSink{marked, first, second}, warn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			cs := aipfeature.NewContributionSet()
			if len(tc.sinks) != 0 {
				if err := aipfeature.Contribute(cs, aipfeature.PlaneRawCaptureSinks, "capture-feature-id", tc.sinks); err != nil {
					t.Fatal(err)
				}
			}
			out := buildExtensionRuntime(buildContext{
				Cfg: &config.Config{}, Parent: t.Context(), Log: slog.New(slog.NewJSONHandler(&log, nil)),
				Opts: &BuildOptions{FeaturePlanes: cs.Freeze()},
			}, time.Now, nil, nil, nil, extensions.SecretGuardPlane{}, nil, nil)
			if got := httpcontract.RawCaptureEndsAtReturn(out.Snap.RawCapture()); got == tc.warn {
				t.Fatalf("classified=%t, want %t", got, !tc.warn)
			}
			if !tc.warn {
				if log.Len() != 0 {
					t.Fatalf("unexpected warning: %s", log.Bytes())
				}
				return
			}
			var record map[string]string
			if err := json.Unmarshal(log.Bytes(), &record); err != nil {
				t.Fatalf("want exactly one JSON warning: %v; log=%q", err, log.Bytes())
			}
			if len(record) != 4 || record[slog.TimeKey] == "" || record[slog.LevelKey] != "WARN" ||
				record[slog.MessageKey] != "canonical ingress uses legacy decode admission" ||
				record["reason"] != "raw_capture_lifetime_unverified" {
				t.Fatalf("unexpected warning fields: %v", record)
			}
		})
	}
}
