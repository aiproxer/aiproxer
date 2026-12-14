package frontendpipe_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

func TestInjectedRetentionPrecedesPreflight(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		ledger                 *spill.Ledger
		size, budget, occupied int64
		unknownLength          bool
	}{
		{"ordinary short malformed", nil, 5 << 10, 8 << 10, 4 << 10, false},
		{"injected short malformed", spill.NewLedger(), 5 << 10, 8 << 10, 4 << 10, false},
		{"inline fallback malformed", &spill.Ledger{}, 72 << 10, 128 << 10, 68 << 10, false},
		{"ordinary unknown length near threshold", nil, 63 << 10, spill.Threshold, 4 << 10, true},
		{"injected unknown length near threshold", spill.NewLedger(), 63 << 10, spill.Threshold, 4 << 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.ledger != nil {
				ctx = frontendpipe.WithCanonicalSpillLedger(ctx, tc.ledger)
			}
			limiter := decodeqos.New(1, tc.budget)
			release, ok, err := limiter.TryRetain(ctx, tc.occupied)
			if err != nil || !ok {
				t.Fatalf("prefill: ok=%v err=%v", ok, err)
			}
			defer release()
			log := &orderingLog{}
			exec := &orderingExec{log: log}
			spec := newOrderingSpec(log, exec, nil, nil)
			spec.TrafficPorts = traffic.PortBundle{}
			spec.DecodeAdmission = limiter
			var eof bool
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/create", &eofProbe{
				Reader: strings.NewReader("{" + strings.Repeat("q", int(tc.size)-1)),
				onEOF:  func() { eof = true; release() },
			})
			req.ContentLength = tc.size
			if tc.unknownLength {
				req.ContentLength = -1
			}
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusTooManyRequests || res.Header().Get("Retry-After") != "1" || exec.called || eof {
				t.Fatalf("HTTP=%d retry=%q execute=%t EOF=%t; want early retained-byte rejection", res.Code, res.Header().Get("Retry-After"), exec.called, eof)
			}
			release()
			if releaseAll, ok, err := limiter.TryRetain(ctx, tc.budget); err != nil || !ok {
				t.Fatalf("retained backing leaked: ok=%v err=%v", ok, err)
			} else {
				releaseAll()
			}
		})
	}
}

func TestInjectedCaptureChargesOnlyLiveBacking(t *testing.T) {
	body := `{"input":"` + strings.Repeat("x", spill.Threshold+1024) + `"}`
	for _, tc := range []struct {
		name                      string
		budget                    int64
		exact, storageUnavailable bool
		status                    int
	}{
		{"compact with disk-backed body larger than byte budget", spill.Threshold, false, false, http.StatusOK},
		{"exact replay must fit beside live tail", int64(len(body)), true, false, http.StatusTooManyRequests},
		{"exact replay with room for both buffers", 2 * spill.Threshold, true, false, http.StatusOK},
		{"inline fallback", 2 * spill.Threshold, true, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := spill.NewLedger()
			if tc.storageUnavailable {
				ledger = &spill.Ledger{}
			}
			ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), ledger)
			limiter := decodeqos.New(1, tc.budget)
			log := &orderingLog{}
			exec := &orderingExec{log: log}
			spec := newOrderingSpec(log, exec, nil, nil)
			spec.TrafficPorts = traffic.PortBundle{}
			spec.DecodeAdmission = limiter
			if !tc.exact {
				spec.SpillFields = frontendpipe.FragmentPaths([][]string{{"input"}}, nil)
			}
			var eof, decoded bool
			checkDecodePermit := func(want bool) {
				t.Helper()
				release, ok, err := limiter.TryAcquire(ctx, 0)
				if ok {
					release()
				}
				if err != nil || ok != want {
					t.Fatalf("free decode permit=%t err=%v, want %t", ok, err, want)
				}
			}
			spec.Decode = func(d frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				decoded = true
				if !eof {
					t.Fatal("decode before EOF")
				}
				checkDecodePermit(false)
				if tc.exact && string(d.Body) != body {
					t.Fatal("exact replay changed original body")
				}
				if !tc.exact && len(d.Body) > 512 {
					t.Fatal("codec did not receive compact payload")
				}
				if release, ok, err := limiter.TryRetain(ctx, tc.budget-int64(len(d.Body))+1); ok || err != nil {
					if ok {
						release()
					}
					t.Fatalf("codec ingress backing was not charged: ok=%t err=%v", ok, err)
				}
				var input struct{ Input string }
				if err := json.Unmarshal(d.Body, &input); err != nil {
					return nil, err
				}
				call := orderingValidCall()
				call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: input.Input}
				return &frontendpipe.Decoded{Call: call}, nil
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/create", &eofProbe{
				// Two-tier admission (#3126): the count slot is acquired before the
				// body read, so the permit is held (not free) at EOF.
				Reader: strings.NewReader(body), onEOF: func() { checkDecodePermit(false); eof = true },
			})
			if tc.storageUnavailable {
				req.ContentLength = int64(len(body))
			}
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			wantDecoded := tc.status == http.StatusOK
			if res.Code != tc.status || decoded != wantDecoded || exec.called != wantDecoded || (tc.status == http.StatusTooManyRequests && res.Header().Get("Retry-After") != "1") {
				t.Fatalf("HTTP=%d retry=%q decoded=%t execute=%t; want %d decoded=%t", res.Code, res.Header().Get("Retry-After"), decoded, exec.called, tc.status, wantDecoded)
			}
			checkDecodePermit(true)
			if release, ok, err := limiter.TryRetain(ctx, tc.budget); err != nil || !ok {
				t.Fatalf("retained backing leaked: ok=%v err=%v", ok, err)
			} else {
				release()
			}
		})
	}
}

type eofProbe struct {
	io.Reader
	onEOF func()
}

func (r *eofProbe) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF && r.onEOF != nil {
		check := r.onEOF
		r.onEOF = nil
		check()
	}
	return n, err
}

func useSpillDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	return dir
}

func spillFiles(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

type ingressRawTap struct{ body []byte }

func (t *ingressRawTap) WriteRaw(_ context.Context, leg traffic.Leg, _ traffic.CaptureMeta, body []byte) error {
	if leg == traffic.LegCTP {
		t.body = bytes.Clone(body)
	}
	return nil
}

func TestInjectedCreateCaptureAndDecodeAdmission(t *testing.T) {
	// Include UTF-8 crossing read boundaries, JSON escapes and decoded whitespace.
	large := " \u2000" + strings.Repeat("α🙂<>\n", 1<<17) + "\t "
	for _, tc := range []struct {
		name, payload                                                  string
		gzip, raw, failBudget, cancel, malformed, reject, executeError bool
		borrowed, noCapture                                            bool
		threshold                                                      int64
	}{
		{name: "identity", payload: large},
		{name: "raised threshold compact", threshold: 128 << 10, payload: strings.Repeat("abα", 100000)},
		{name: "raised threshold exact replay", threshold: 128 << 10, payload: strings.Repeat("abα", 100000), raw: true},
		{name: "raised threshold stays inline", threshold: 128 << 10, payload: strings.Repeat("x", 96<<10)},
		{name: "lowered threshold compact", threshold: (8 << 10) + 123, payload: strings.Repeat("abα", 6000)},
		{name: "lowered threshold exact replay", threshold: 8 << 10, payload: strings.Repeat("x", 8<<10), raw: true},
		{name: "lowered threshold stays inline", threshold: 8 << 10, payload: strings.Repeat("x", (8<<10)-2)},
		{name: "sub-chunk threshold spills decoded fragment", threshold: 64, payload: strings.Repeat("x", 64), noCapture: true},
		{name: "sub-chunk threshold with multi-block capture", threshold: 64, payload: strings.Repeat("abc", 5000)},
		{name: "verbatim string borrows captured bytes", payload: strings.Repeat("x", 2*spill.Threshold-len(`{"model":"stub:chosen","input":`)-3), borrowed: true},
		{name: "late escape requires decoded backing", payload: strings.Repeat("x", 2*spill.Threshold-len(`{"model":"stub:chosen","input":`)-5) + `\`},
		{name: "gzip", payload: large, gzip: true},
		{name: "small", payload: strings.Repeat("a", spill.Threshold-128)},
		{name: "wire only", payload: strings.Repeat("a", spill.Threshold-2)},
		{name: "raw traffic", payload: large, gzip: true, raw: true},
		{name: "budget fallback", payload: large, failBudget: true},
		{name: "cancel before decode", payload: large, cancel: true},
		{name: "preflight before decode", payload: large, malformed: true},
		{name: "admission reject", payload: large, reject: true},
		{name: "executor error", payload: large, executeError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useSpillDir(t)
			log := &orderingLog{}
			exec := &orderingExec{log: log}
			if tc.executeError {
				exec.err = errors.New("fixture refused execution")
			}
			admission := &orderingAdmission{log: log, reject: tc.reject}
			spec := newOrderingSpec(log, exec, admission, nil)
			spec.TrafficPorts = traffic.PortBundle{}
			tap := &ingressRawTap{}
			if tc.raw {
				spec.TrafficPorts.Raw = tap
			}
			spec.SpillFields = frontendpipe.FragmentPaths([][]string{{"input"}}, nil)
			quote, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			body := append(append([]byte(`{"model":"stub:chosen","input":`), quote...), '}')
			if tc.malformed {
				body = append(body, '{')
			}
			encoded := body
			if tc.gzip {
				var buf bytes.Buffer
				w := gzip.NewWriter(&buf)
				if _, err := w.Write(body); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				encoded = buf.Bytes()
			}
			ledger := spill.NewLedger()
			threshold := int64(spill.Threshold)
			if tc.threshold != 0 {
				threshold = tc.threshold
				ledger, err = spill.NewLedgerWithOptions(spill.Options{ThresholdBytes: threshold})
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.failBudget {
				ledger = &spill.Ledger{}
			}
			ctx, cancel := context.WithCancel(frontendpipe.WithCanonicalSpillLedger(t.Context(), ledger))
			defer cancel()
			var captured bool
			reader := &eofProbe{Reader: bytes.NewReader(encoded), onEOF: func() {
				if admission.calls != 0 {
					t.Fatal("decode admitted before the uploader hit EOF")
				}
				if !tc.gzip {
					captured = ledger.UsedBytes() != 0
				}
				if tc.cancel {
					cancel()
				}
			}}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/create", reader)
			if tc.gzip {
				req.Header.Set("Content-Encoding", "gzip")
			}
			fallback := tc.failBudget
			wantBlob := int64(len(tc.payload)) >= threshold && !fallback
			var decodes int
			var blob *aipapi.ContentBlob
			spec.Decode = func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				decodes++
				if admission.calls != 1 || admission.releases != 0 {
					t.Fatal("decode did not hold exactly one permit")
				}
				if dctx.RouteSelector != "stub:chosen" {
					t.Fatalf("selector %q", dctx.RouteSelector)
				}
				if wantBlob && !tc.raw && len(dctx.Body) > 512 {
					t.Fatalf("decoder saw %d bytes; eligible span was materialized", len(dctx.Body))
				}
				var request struct{ Input string }
				if err := json.Unmarshal(dctx.Body, &request); err != nil {
					return nil, err
				}
				call := orderingValidCall()
				call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: request.Input}
				return &frontendpipe.Decoded{Call: call, RouteSelector: dctx.RouteSelector}, nil
			}
			spec.AfterDecode = func(_ context.Context, decoded *frontendpipe.Decoded) error {
				if admission.releases != 1 {
					t.Fatal("permit retained through after-decode hook")
				}
				p := decoded.Call.Items[0].Content[0]
				blob = p.TextBlob
				if (blob != nil) != wantBlob {
					t.Fatalf("blob present = %t; want %t", blob != nil, wantBlob)
				}
				if tc.borrowed {
					// The capture must be backed once, not duplicated. Rounding up to
					// whole slabs is the only admissible overhead; a duplicate
					// backing would roughly double the charge.
					if used := ledger.UsedBytes(); used < int64(len(body)) || used > int64(len(body))+spill.SlabSize {
						t.Fatalf("duplicate spill backing: used=%d, body=%d", used, len(body))
					}
					if blob.SHA256() != (aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: tc.payload}).TextSHA256() {
						t.Fatal("borrowed digest does not match decoded bytes")
					}
				}
				r, err := p.OpenText()
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(r)
				closeErr := r.Close()
				if err != nil || closeErr != nil || string(got) != tc.payload {
					t.Fatalf("payload mismatch: got %d bytes, want %d, err=%v close=%v", len(got), len(tc.payload), err, closeErr)
				}
				return nil
			}
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, rec, req)
			if !tc.gzip && captured != (int64(len(body)) >= threshold && !fallback && !tc.noCapture) {
				t.Fatalf("provisional storage before EOF = %t", captured)
			}
			if files := spillFiles(t, dir); len(files) != 0 {
				t.Fatalf("%d request spill files written after return", len(files))
			}
			if used := ledger.UsedBytes(); used != 0 {
				t.Fatalf("request spill retained %d bytes after return", used)
			}
			if tc.cancel || tc.malformed || tc.reject {
				wantAdmissions := 0
				if tc.reject {
					wantAdmissions = 1
				}
				if admission.calls != wantAdmissions || decodes != 0 || exec.called || rec.Code < 400 {
					t.Fatalf("status=%d admits=%d decodes=%d executed=%t", rec.Code, admission.calls, decodes, exec.called)
				}
				return
			}
			if admission.calls != 1 || admission.weights[0] != int64(len(body)) || decodes != 1 || !exec.called {
				t.Fatalf("incorrect decode admission or execution: calls=%d weights=%v decodes=%d executed=%t status=%d", admission.calls, admission.weights, decodes, exec.called, rec.Code)
			}
			if tc.raw && !bytes.Equal(tap.body, body) {
				t.Fatal("raw tap did not receive original decompressed body")
			}
			if blob != nil {
				if r, err := blob.Open(); !errors.Is(err, aipapi.ErrContentBlobRead) {
					if r != nil {
						_ = r.Close()
					}
					t.Fatalf("late Open error=%v", err)
				}
			}
		})
	}
}
