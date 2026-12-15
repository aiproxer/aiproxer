package frontendpipe

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func bindingCapture(t *testing.T, text string) (*canonicalCapture, *spill.Session, *retainedBody) {
	t.Helper()
	ctx := t.Context()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	retained := &retainedBody{limiter: decodeqos.New(1, 64<<20)}
	t.Cleanup(retained.close)
	history := newHistoryCapture(ctx, retained, historyTestKeys)
	t.Cleanup(history.close)
	body := `{"messages":[{"role":"user","content":"` + text + `"}],"model":"backend:model"}`
	fields := FragmentPaths([][]string{{"messages", "content"}}, nil)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body))
	c, err := captureCanonical(ctx, httptest.NewRecorder(), req, int64(len(body)), session, fields, retained, history)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.blocks) == 0 {
		t.Fatal("fixture did not spill the current capture")
	}
	return c, session, retained
}

func bigTextCall(text string) *Decoded {
	return &Decoded{Call: &aipapi.Call{Items: []aipapi.Item{{
		Kind:    aipapi.ItemKindMessage,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}}}}
}

// A resumed decode binds its large prefix payload into the CURRENT request
// session (spillDecoded over the spliced inline clone). The resulting blob
// carries a digest verified over current-source bytes, readers opened before
// the session's commit-time release stay pinned and readable, and fresh
// opens after release fail exactly like a cold-path stored blob.
func TestResumedBinding_SessionReleaseLifetimeAndDigest(t *testing.T) {
	text := strings.Repeat("x", 106450)
	c, session, retained := bindingCapture(t, text)
	decoded, _, handled, err := decodePrefixCaptured(t.Context(), session, c, retained, true, func(src *prefixDecodeSource) (*Decoded, error) {
		return bigTextCall(text), nil
	})
	if err != nil || !handled || decoded == nil {
		t.Fatalf("resumed-style decode: handled=%t err=%v", handled, err)
	}
	blob := decoded.Call.Items[0].Content[0].TextBlob
	if blob == nil {
		t.Fatal("large payload was not bound to current-request spill")
	}
	if blob.SHA256() != sha256.Sum256([]byte(text)) {
		t.Fatal("bound blob digest was not verified over current-source bytes")
	}
	pinned, err := blob.Open()
	if err != nil {
		t.Fatal(err)
	}
	session.Close()
	got, err := io.ReadAll(pinned)
	if err != nil || string(got) != text {
		t.Fatalf("reader pinned before release lost bytes: len=%d err=%v", len(got), err)
	}
	if err := pinned.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := blob.Open(); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("fresh open after release: err=%v want content-blob read failure", err)
	}
}

// Cold compact decode binds byte-identical fragments through
// BorrowCaptureRange over the same current session arena; its lifetime
// contract after session release must match the resumed binding above.
func TestColdBinding_SessionReleaseLifetimeMatchesResumed(t *testing.T) {
	text := strings.Repeat("x", 106450)
	c, session, retained := bindingCapture(t, text)
	decoded, _, err := decodeCaptured(t.Context(), session, c, retained, true, true, func(payload []byte) (*Decoded, error) {
		return bigTextCall(text), nil
	})
	if err != nil || decoded == nil {
		t.Fatalf("cold decode: err=%v", err)
	}
	blob := decoded.Call.Items[0].Content[0].TextBlob
	if blob == nil {
		t.Fatal("cold large payload was not spill-bound")
	}
	if blob.SHA256() != sha256.Sum256([]byte(text)) {
		t.Fatal("cold bound digest mismatch")
	}
	pinned, err := blob.Open()
	if err != nil {
		t.Fatal(err)
	}
	session.Close()
	got, err := io.ReadAll(pinned)
	if err != nil || string(got) != text {
		t.Fatalf("cold pinned reader lost bytes after release: len=%d err=%v", len(got), err)
	}
	_ = pinned.Close()
	if _, err := blob.Open(); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("cold fresh open after release: err=%v", err)
	}
}

// Early request close (context cancelled as decode returns) must surface the
// same cancellation on the resumed path as on the cold path: no cache-shaped
// post-open error replaces the caller's own.
func TestResumedBinding_EarlyCancelMatchesCold(t *testing.T) {
	text := strings.Repeat("x", 106450)

	resumeCtx, resumeCancel := context.WithCancel(t.Context())
	c1, s1, r1 := bindingCapture(t, text)
	_, _, handled, err := decodePrefixCaptured(resumeCtx, s1, c1, r1, true, func(src *prefixDecodeSource) (*Decoded, error) {
		resumeCancel()
		return bigTextCall(text), nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("resumed early cancel: handled=%t err=%v want context.Canceled", handled, err)
	}

	coldCtx, coldCancel := context.WithCancel(t.Context())
	c2, s2, r2 := bindingCapture(t, text)
	_, _, err = decodeCaptured(coldCtx, s2, c2, r2, true, false, func(payload []byte) (*Decoded, error) {
		coldCancel()
		return bigTextCall(text), nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cold early cancel: err=%v want context.Canceled", err)
	}
}
