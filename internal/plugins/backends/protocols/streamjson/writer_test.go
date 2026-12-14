package streamjson

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type boundedSource string

func (s boundedSource) Len() int64       { return int64(len(s)) }
func (s boundedSource) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s boundedSource) Open() (io.ReadCloser, error) {
	return boundedReader{strings.NewReader(string(s))}, nil
}

type boundedReader struct{ r *strings.Reader }

func (r boundedReader) Read(p []byte) (int, error) {
	if len(p) > 32<<10 {
		return 0, errors.New("payload read exceeds 32 KiB")
	}
	return r.r.Read(p)
}
func (r boundedReader) Close() error { return nil }

func TestEncodedBodySend_HTTP2UploadsAfterResponseHeaders(t *testing.T) {
	payload := strings.Repeat("x", 2<<20)
	blob, err := aipapi.NewContentBlob(boundedSource(payload))
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}}
	body, expectedDigest, err := PrepareDigested(t.Context(), []byte(`{"text":"slot"}`), fragments)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()

	readUpload := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.ContentLength != body.Len() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "!")
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		select {
		case <-readUpload:
		case <-r.Context().Done():
			return
		}
		digest := sha256.New()
		n, err := io.Copy(digest, r.Body)
		if err != nil || n != body.Len() || !bytes.Equal(digest.Sum(nil), expectedDigest[:]) {
			return
		}
		_, _ = io.WriteString(w, "complete")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := body.Send(req, srv.Client().Do)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body.Close()
	var first [1]byte
	if _, err := io.ReadFull(resp.Body, first[:]); err != nil || first[0] != '!' {
		t.Fatalf("provider upload start = %q, %v (status %d)", first, err, resp.StatusCode)
	}
	close(readUpload)
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != "complete" {
		t.Fatalf("provider upload acknowledgement = %q, %v", got, err)
	}
}

func TestEncodedBodySend_EarlyResponseKeepsPooledBytes(t *testing.T) {
	const payload = `{"text":"inline"}`
	body, err := Prepare(t.Context(), []byte(payload), Fragments{})
	if err != nil {
		t.Fatal(err)
	}
	storage := body.inline.Bytes()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	var upload io.ReadCloser
	resp, err := body.Send(req, func(r *http.Request) (*http.Response, error) {
		upload = r.Body
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = upload.Close()
		_ = resp.Body.Close()
	}()
	clear(storage)
	body.Close()
	got, err := io.ReadAll(upload)
	if err != nil || string(got) != payload {
		t.Fatalf("upload after buffer reuse = %q, %v", got, err)
	}
}

func TestFragmentsMiddleware_EarlyResponseKeepsSpillSkeleton(t *testing.T) {
	payload, err := aipapi.NewContentBlob(boundedSource(strings.Repeat("x", 128<<10)))
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: payload, length: payload.Len()}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test", strings.NewReader(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	var upload io.ReadCloser
	var length int64
	resp, err := fragments.Middleware(req, func(r *http.Request) (*http.Response, error) {
		upload, length = r.Body, r.ContentLength
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	want := `{"text":"` + strings.Repeat("x", 128<<10) + `"}`
	got, err := io.ReadAll(upload)
	if err != nil || length != int64(len(want)) || string(got) != want {
		t.Fatalf("upload after Middleware returned: read %d bytes, advertised %d, want %d exact bytes, error %v",
			len(got), length, len(want), err)
	}
}

type middlewareResult struct {
	sent       []byte
	replay     []byte
	length     int64
	inline     bool
	nextCalled bool
}

func runFragmentsMiddleware(ctx context.Context, t *testing.T, fragments Fragments, skeleton string) (middlewareResult, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.test", strings.NewReader(skeleton))
	if err != nil {
		t.Fatal(err)
	}
	var res middlewareResult
	resp, err := fragments.Middleware(req, func(r *http.Request) (*http.Response, error) {
		res.nextCalled = true
		res.length = r.ContentLength
		sent, readErr := io.ReadAll(r.Body)
		_ = r.Body.Close()
		res.sent = sent
		if readErr != nil {
			return nil, readErr
		}
		second, getErr := r.GetBody()
		if getErr != nil {
			return nil, getErr
		}
		_, res.inline = second.(*inlineBody)
		replay, readErr := io.ReadAll(second)
		_ = second.Close()
		res.replay = replay
		if readErr != nil {
			return nil, readErr
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	if resp != nil {
		_ = resp.Body.Close()
	}
	return res, err
}

func inlineSlot(marker, text string, verbatim bool) fragment {
	return fragment{marker: marker, text: text, length: int64(len(text)), verbatim: verbatim}
}

func TestFragmentsMiddleware_AllInlineSmallBodyMatchesPrepareAndReplays(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("a\"b\\c\n", 100)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, false)}}
	want := `{"t":"` + string(marshalStringTB(t, text, false)[1:len(marshalStringTB(t, text, false))-1]) + `"}`
	res, err := runFragmentsMiddleware(t.Context(), t, fragments, `{"t":"slot"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !res.inline {
		t.Fatal("small all-inline body did not take the inline encode-once path")
	}
	if res.length != int64(len(want)) || string(res.sent) != want || string(res.replay) != want {
		t.Fatalf("sent %d bytes, replay %d bytes, advertised %d, want %d exact bytes", len(res.sent), len(res.replay), res.length, len(want))
	}
}

func TestFragmentsMiddleware_AllInlineLargeBodyStreamsThroughPrepare(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("x", 2<<20)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, true)}}
	want := `{"t":"` + text + `"}`
	res, err := runFragmentsMiddleware(t.Context(), t, fragments, `{"t":"slot"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.inline {
		t.Fatal("large all-inline body was retained in one inline buffer; want streaming Prepare path")
	}
	if res.length != int64(len(want)) || string(res.sent) != want || string(res.replay) != want {
		t.Fatalf("sent %d bytes, replay %d bytes, advertised %d, want %d exact bytes", len(res.sent), len(res.replay), res.length, len(want))
	}
}

func TestFragmentsMiddleware_AllInlineMarkersAbsentSendsSkeletonUnchanged(t *testing.T) {
	t.Parallel()
	fragments := Fragments{slots: []fragment{inlineSlot("slot", "hello", true)}}
	const skeleton = `{"t":"other"}`
	res, err := runFragmentsMiddleware(t.Context(), t, fragments, skeleton)
	if err != nil {
		t.Fatal(err)
	}
	if res.length != int64(len(skeleton)) || string(res.sent) != skeleton {
		t.Fatalf("sent %q (len %d), want unchanged skeleton %q", res.sent, res.length, skeleton)
	}
}

func TestFragmentsMiddleware_MixedInlineAndBlobUsesPrepare(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(boundedSource("blobby"))
	if err != nil {
		t.Fatal(err)
	}
	text := "in\"line"
	fragments := Fragments{slots: []fragment{
		inlineSlot("ia", text, false),
		{marker: "ib", blob: blob, length: blob.Len()},
	}}
	want := `{"a":"` + string(marshalStringTB(t, text, false)[1:len(marshalStringTB(t, text, false))-1]) + `","b":"blobby"}`
	res, err := runFragmentsMiddleware(t.Context(), t, fragments, `{"a":"ia","b":"ib"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.inline {
		t.Fatal("mixed inline+blob body took the all-inline path")
	}
	if res.length != int64(len(want)) || string(res.sent) != want || string(res.replay) != want {
		t.Fatalf("sent %q, replay %q, advertised %d, want %q", res.sent, res.replay, res.length, want)
	}
}

func TestFragmentsMiddleware_AllInlineCancelledContextFailsBeforeSend(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	text := strings.Repeat("a\"b\n", 16<<10)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, false)}}
	res, err := runFragmentsMiddleware(ctx, t, fragments, `{"t":"slot"}`)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if res.nextCalled {
		t.Fatal("next handler was called with a cancelled context")
	}
}

type measuredSource struct {
	boundedSource
	opens int
}

func (s *measuredSource) Open() (io.ReadCloser, error) {
	s.opens++
	return s.boundedSource.Open()
}

func TestLengthMeasureReusesEscapedItemLengths(t *testing.T) {
	source := &measuredSource{boundedSource: boundedSource(strings.Repeat("α <>& \\n", 20<<10))}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}, escapeHTML: true}
	measure := fragments.Measure()
	item := []byte(`{"text":"slot"}`)
	wantItem, err := json.Marshal(map[string]string{"text": string(source.boundedSource)})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := measure.EncodedLen(t.Context(), item); err != nil || got != len(wantItem) {
		t.Fatalf("item length=%d, want %d: %v", got, len(wantItem), err)
	}
	skeleton := []byte(`{"input":[{"text":"slot"},{"text":"slot"}]}`)
	body, err := measure.Prepare(t.Context(), skeleton)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	want := `{"input":[` + string(wantItem) + `,` + string(wantItem) + `]}`
	if body.Len() != int64(len(want)) || source.opens != 1 {
		t.Fatalf("length=%d, want %d, opens=%d", body.Len(), len(want), source.opens)
	}
	var wire bytes.Buffer
	if err := body.write(t.Context(), &wire); err != nil || wire.String() != want {
		t.Fatalf("actual replay differs: %v", err)
	}
}

func BenchmarkEncodedLen_UnrelatedInlineItems(b *testing.B) {
	blob, err := aipapi.NewContentBlob(boundedSource("spilled payload"))
	if err != nil {
		b.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}}
	raw := []byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":"Hello"}]}`)
	ctx := b.Context()
	measure := fragments.Measure()
	b.ReportAllocs()
	for b.Loop() {
		for range 256 {
			n, err := measure.EncodedLen(ctx, raw)
			if err != nil || n != len(raw) {
				b.Fatalf("encoded length = %d, %v, want %d", n, err, len(raw))
			}
		}
	}
}

func TestEncodedBodyReplaysOnRedirect(t *testing.T) {
	text := strings.Repeat("α <>& ", 1<<18)
	b, err := aipapi.NewContentBlob(boundedSource(text))
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: b, length: b.Len()}}, escapeHTML: true}
	body, expectedDigest, err := PrepareDigested(t.Context(), []byte(`{"text":"slot"}`), fragments)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	want, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	if body.Len() != int64(len(want)) || expectedDigest != sha256.Sum256(want) {
		t.Fatal("count and digest must cover exactly the endpoint's JSON")
	}
	seen := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		digest := sha256.New()
		n, err := io.Copy(digest, r.Body)
		if err != nil || n != body.Len() || r.ContentLength != n || !bytes.Equal(digest.Sum(nil), expectedDigest[:]) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seen <- r.URL.Path
		if r.URL.Path == "/original" {
			w.Header().Set("Location", "/target")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/original", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := body.Send(req, srv.Client().Do)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent || len(seen) != 2 || <-seen != "/original" || <-seen != "/target" {
		t.Fatal("redirect did not receive an independent, complete body")
	}
}

func TestPipeCloseJoinsProducer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelFirst bool
		want        error
	}{
		{name: "close", want: io.ErrClosedPipe},
		{name: "cancel", cancelFirst: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				writeResult := make(chan error, 1)
				finish := make(chan struct{})
				defer close(finish)
				body := newPipeBody(ctx, func(_ context.Context, w io.Writer) error {
					if _, err := io.WriteString(w, "x"); err != nil {
						return err
					}
					_, err := io.WriteString(w, "unread")
					writeResult <- err
					<-finish
					return err
				})
				if _, err := io.ReadFull(body, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case err := <-writeResult:
					t.Fatalf("unread write finished early: %v", err)
				default:
				}
				if tc.cancelFirst {
					cancel()
					synctest.Wait()
					assertPipeWriteError(t, writeResult, tc.want)
				}
				closed := make(chan error, 1)
				go func() { closed <- body.Close() }()
				synctest.Wait()
				if !tc.cancelFirst {
					assertPipeWriteError(t, writeResult, tc.want)
				}
				select {
				case err := <-closed:
					t.Fatalf("body closed before producer was released: %v", err)
				default:
				}
				finish <- struct{}{}
				if err := <-closed; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func assertPipeWriteError(t *testing.T, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("unread write returned %v, want %v", err, want)
		}
	default:
		t.Fatal("unread write did not unblock")
	}
}

func TestPipeProducerPanicIsIsolated(t *testing.T) {
	const child = "AIP_TEST_STREAMJSON_PRODUCER_PANIC"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=5s")
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("producer subprocess: %v\n%s", err, output)
		}
		return
	}

	const payload = "private request bytes"
	body := newPipeBody(t.Context(), func(context.Context, io.Writer) error {
		panic(payload)
	})
	t.Cleanup(func() { _ = body.Close() })

	got, err := io.ReadAll(body)
	var isolated *safety.PanicError
	if len(got) != 0 || !errors.As(err, &isolated) || strings.Contains(err.Error(), payload) {
		t.Fatalf("read %d bytes; want only a sanitized panic error, got %v", len(got), err)
	}
}

func TestRawToolResultStringParity(t *testing.T) {
	for _, raw := range []string{`"a\u003cb\ud83d\ude00\uD800\n"`, `  "escaped\""  `, `{"field":"value"}`, `null`, `null extra`, `"invalid\x"`, `"valid" true`} {
		for _, format := range []ToolResultFormat{ChatToolResult, ResponsesToolResult, MessagesToolResult, OpenResponsesToolResult} {
			want := raw
			var decoded *string
			if (format != ResponsesToolResult || strings.HasPrefix(raw, `"`)) && json.Unmarshal([]byte(raw), &decoded) == nil {
				if decoded != nil {
					want = *decoded
				} else if format == ChatToolResult || format == OpenResponsesToolResult {
					want = ""
				}
			}
			b, err := aipapi.NewContentBlob(boundedSource(raw))
			if err != nil {
				t.Fatal(err)
			}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "r1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "fn", RawOutput: true, OutputBlob: b}}}}
			projected, fragments, err := Project(t.Context(), call, format)
			if err != nil {
				t.Fatal(err)
			}
			marker := projected.Items[0].ToolResult.Output
			skeleton, err := json.Marshal(marker)
			if err != nil {
				t.Fatal(err)
			}
			out, err := fragments.Capture(t.Context(), skeleton, 32<<10)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			if err := json.Unmarshal(out, &got); err != nil || got != want || fragments.TextLen(marker) != int64(len(want)) {
				t.Fatalf("format %d raw %q: got %q (%v), want %q", format, raw, got, err, want)
			}
		}
	}
}

func FuzzEscapedFragmentMatchesJSON(f *testing.F) {
	f.Add("\n\\\"α <>& \u2028\u2029\ufffd\xff\x00", true)
	f.Add(strings.Repeat("x", (32<<10)-1)+"α\n", false)
	f.Fuzz(func(t *testing.T, text string, escapeHTML bool) {
		b, err := aipapi.NewContentBlob(boundedSource(text))
		if err != nil {
			t.Fatal(err)
		}
		var got, want bytes.Buffer
		w := bufio.NewWriterSize(&got, 32<<10)
		if err := (fragment{blob: b}).encode(t.Context(), w, escapeHTML); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		e := json.NewEncoder(&want)
		e.SetEscapeHTML(escapeHTML)
		if err := e.Encode(text); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()[1:want.Len()-2]) {
			t.Fatal("escape differed from encoding/json")
		}
	})
}
