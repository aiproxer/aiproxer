package http_test

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
)

type flushSpy struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushSpy) Flush() {
	f.flushes++
}

func TestResponseStatusRecorder_implementsFlusherWhenUnderlyingDoes(t *testing.T) {
	t.Parallel()
	base := httptest.NewRecorder()
	spy := &flushSpy{ResponseRecorder: base}
	var w http.ResponseWriter = &corehttp.ResponseStatusRecorder{ResponseWriter: spy}
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("expected ResponseStatusRecorder to implement http.Flusher")
	}
	fl.Flush()
	if spy.flushes != 1 {
		t.Fatalf("Flush calls = %d want 1", spy.flushes)
	}
}

func TestResponseStatusRecorder_flushNoOpWhenUnderlyingNotFlusher(t *testing.T) {
	t.Parallel()
	base := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	var w http.ResponseWriter = &corehttp.ResponseStatusRecorder{ResponseWriter: base.ResponseWriter}
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("expected wrapper to implement http.Flusher")
	}
	fl.Flush() // must not panic
}

func TestResponseStatusRecorder_ReadFromForwards(t *testing.T) {
	t.Parallel()
	base := httptest.NewRecorder()
	rr := &corehttp.ResponseStatusRecorder{ResponseWriter: base}
	n, err := rr.ReadFrom(bytes.NewBufferString("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("ReadFrom n = %d", n)
	}
	if base.Body.String() != "hello" {
		t.Fatalf("body = %q", base.Body.String())
	}
	if rr.Status != http.StatusOK {
		t.Fatalf("Status after ReadFrom = %d want %d", rr.Status, http.StatusOK)
	}
}

func TestResponseStatusRecorder_ReadFromFallsBackToCopy(t *testing.T) {
	t.Parallel()
	base := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	rr := &corehttp.ResponseStatusRecorder{ResponseWriter: base.ResponseWriter}
	n, err := rr.ReadFrom(bytes.NewBufferString("x"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("n = %d", n)
	}
	if rr.Status != http.StatusOK {
		t.Fatalf("Status after ReadFrom = %d want %d", rr.Status, http.StatusOK)
	}
}

func TestResponseStatusRecorder_Write_setsImplicitOKWithoutWriteHeader(t *testing.T) {
	t.Parallel()
	base := httptest.NewRecorder()
	rr := &corehttp.ResponseStatusRecorder{ResponseWriter: base}
	if _, err := rr.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if rr.Status != http.StatusOK {
		t.Fatalf("Status = %d want %d", rr.Status, http.StatusOK)
	}
}

type hijackSpy struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackSpy) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

func TestResponseStatusRecorder_Hijack_marksOwnerWithoutInventingStatus(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()
	rr := &corehttp.ResponseStatusRecorder{ResponseWriter: &hijackSpy{ResponseRecorder: httptest.NewRecorder(), conn: server}}
	if rr.Hijacked {
		t.Fatal("Hijacked=true before Hijack")
	}
	conn, _, err := rr.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	if conn != server {
		t.Fatal("Hijack returned a different connection")
	}
	if !rr.Hijacked {
		t.Fatal("Hijacked=false after a successful Hijack; recovery could write HTTP bytes to the owned socket")
	}
	if rr.Status != 0 {
		t.Fatalf("Status=%d want 0 (a hijack does not invent an HTTP final status)", rr.Status)
	}
}

var _ io.ReaderFrom = (*corehttp.ResponseStatusRecorder)(nil)
