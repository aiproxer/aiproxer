//go:build integration

package runtimebundle_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_OpenResponsesCreateBodyLimit(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	t.Setenv("AIP_SPILL_HOST_FIXTURE_KEY", "fixture")
	type upload struct {
		Messages []struct{ Role, Content string }
	}
	type send struct {
		wire upload
		err  error
	}
	sends := make(chan send, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var got send
		dec := json.NewDecoder(r.Body)
		got.err = dec.Decode(&got.wire)
		if got.err == nil {
			if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
				got.err = fmt.Errorf("expected EOF after upstream JSON: %v", err)
			}
		}
		sends <- got
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	observed := make(chan []int64, 4)
	newHandler := func(t *testing.T, limits string) http.Handler {
		handler, _ := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
%scontinuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openresponses
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: target
      enabled: true
      config:
        backend_prefix: target
        api_key_env_var_root: AIP_SPILL_HOST_FIXTURE_KEY
        base_url: %q
        models:
          source: inline
          items:
            - canonical_id: target/fixture
              native_id: fixture
`, limits, upstream.URL+"/v1"), func(_ context.Context, call *aipapi.Call) {
			var spilled []int64
			for _, item := range call.Items {
				for _, part := range item.Content {
					if part.TextBlob != nil {
						spilled = append(spilled, part.TextLen())
					}
				}
			}
			observed <- spilled
		})
		return handler
	}
	const create = "/openresponses/v1/responses"
	const compact = create + "/compact"
	const mib = 1 << 20
	handler := newHandler(t, "  max_request_body_bytes: 33554432\n")
	for _, tc := range []struct {
		name        string
		parts, size int
		typed, gzip bool
		spilled     bool
	}{
		{name: "inert shorthand below threshold", parts: 1, size: 32 << 10},
		{name: "typed 20 MiB", parts: 4, size: 5 * mib, typed: true, spilled: true},
		{name: "shorthand 20 MiB gzip", parts: 4, size: 5 * mib, gzip: true, spilled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, texts := sizedOpenResponsesInput(tc.parts, tc.size, tc.typed)
			var reader io.Reader = strings.NewReader(body)
			if tc.gzip {
				var compressed bytes.Buffer
				gz := gzip.NewWriter(&compressed)
				_, err := io.WriteString(gz, body)
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				reader = &compressed
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, create, reader)
			req.Header.Set("Content-Type", "application/json")
			if tc.gzip {
				req.Header.Set("Content-Encoding", "gzip")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "fixture-ok")
			require.Contains(t, rec.Body.String(), "event: response.completed\n")
			require.Len(t, observed, 1, "canonical execute")
			var want []int64
			if tc.spilled {
				for _, value := range texts {
					want = append(want, int64(len(value)))
				}
			}
			require.Equal(t, want, <-observed)
			require.Len(t, sends, 1, "one full upstream POST")
			got := <-sends
			require.NoError(t, got.err)
			require.Len(t, got.wire.Messages, len(texts))
			for i, msg := range got.wire.Messages {
				require.Equal(t, "user", msg.Role)
				require.True(t, msg.Content == texts[i], "text or order changed at message %d (got %d bytes)", i, len(msg.Content))
			}
			assertNoCanonicalSpillFiles(t, dir)
		})
	}

	// Spill storage is the in-memory slab pool, so unavailability is a
	// ledger budget refusal: a one-slab budget cannot admit a 96 KiB
	// part (two slabs), and the fragment stays canonical and inline.
	t.Run("unavailable spill stays canonical and inline", func(t *testing.T) {
		unavailableHandler := newHandler(t, "  max_request_body_bytes: 33554432\n  spill:\n    budget_bytes: 65536\n")
		body, texts := sizedOpenResponsesInput(1, 96<<10, false)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, create, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		unavailableHandler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "fixture-ok")
		require.Len(t, observed, 1, "canonical execute")
		require.Empty(t, <-observed, "no part may spill when the ledger refuses")
		require.Len(t, sends, 1, "one full upstream POST")
		got := <-sends
		require.NoError(t, got.err)
		require.Len(t, got.wire.Messages, len(texts))
		for i, msg := range got.wire.Messages {
			require.Equal(t, "user", msg.Role)
			require.True(t, msg.Content == texts[i], "text or order changed at message %d (got %d bytes)", i, len(msg.Content))
		}
		assertNoCanonicalSpillFiles(t, dir)
	})

	t.Run("default aggregate", func(t *testing.T) {
		defaultHandler := newHandler(t, "")
		body, _ := sizedOpenResponsesInput(2, 5*mib, true)
		rec := postCanonicalSpill(t, defaultHandler, create, body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, observed, 1)
		require.Equal(t, []int64{5 * mib, 5 * mib}, <-observed)
		require.Len(t, sends, 1)
		require.NoError(t, (<-sends).err)
		assertNoCanonicalSpillFiles(t, dir)

		body, _ = sizedOpenResponsesInput(8, 4*mib, true)
		rec = postCanonicalSpill(t, defaultHandler, create, body)
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		require.Empty(t, observed)
		require.Empty(t, sends)
		assertNoCanonicalSpillFiles(t, dir)
	})
	for _, tc := range []struct {
		name, path          string
		parts, size, status int
	}{
		{"configured aggregate overflow", create, 8, 4 * mib, http.StatusRequestEntityTooLarge},
		{"single part over limit", create, 1, 8*mib + 1, http.StatusBadRequest},
		{"compact configured aggregate overflow", compact, 8, 4 * mib, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := sizedOpenResponsesInput(tc.parts, tc.size, true)
			if tc.path == compact {
				body = strings.Replace(body, `,"stream":true,"store":false`, "", 1)
			}
			rec := postCanonicalSpill(t, handler, tc.path, body)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Empty(t, observed)
			require.Empty(t, sends)
			assertNoCanonicalSpillFiles(t, dir)
		})
	}
}

func sizedOpenResponsesInput(parts, size int, typed bool) (string, []string) {
	var body strings.Builder
	body.WriteString(`{"model":"target:fixture","stream":true,"store":false,"input":[`)
	texts := make([]string, parts)
	for i := range texts {
		if i > 0 {
			body.WriteByte(',')
		}
		body.WriteByte('{')
		if typed {
			body.WriteString(`"type":"message",`)
		}
		marker := fmt.Sprintf("fixture-%d é", i)
		texts[i] = marker + strings.Repeat(string(byte('a'+i)), size-len(marker))
		fmt.Fprintf(&body, `"role":"user","content":%q}`, texts[i])
	}
	body.WriteString(`]}`)
	return body.String(), texts
}
