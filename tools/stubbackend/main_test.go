package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestStubBackend_ServesSequenceAndLogsBodies(t *testing.T) {
	t.Parallel()
	log, err := os.CreateTemp(t.TempDir(), "requests-*.log")
	if err != nil {
		t.Fatal(err)
	}
	responses := [][]byte{
		[]byte("data: {\"tool\":\"invented_tool\"}\n\ndata: [DONE]\n\n"),
		[]byte("data: {\"tool\":\"get_weather\"}\n\ndata: [DONE]\n\n"),
	}
	srv := httptest.NewServer(newStubServer(responses, log))
	t.Cleanup(srv.Close)

	if code := getStatus(t, srv); code != http.StatusOK {
		t.Fatalf("readiness GET status = %d, want 200", code)
	}
	bodies := []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}
	for i, body := range bodies {
		want := responses[0]
		if i > 0 {
			want = responses[1]
		}
		got, contentType := postBody(t, srv, body)
		if string(got) != string(want) {
			t.Fatalf("POST %d body = %q, want %q", i+1, got, want)
		}
		if contentType != sseContentType {
			t.Fatalf("POST %d content type = %q, want %q", i+1, contentType, sseContentType)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	var wantLines []string
	for i, body := range bodies {
		wantLines = append(wantLines, "REQ"+strconv.Itoa(i+1)+" "+body)
	}
	if string(raw) != strings.Join(wantLines, "\n")+"\n" {
		t.Fatalf("request log = %q, want %q", raw, wantLines)
	}
}

func TestStubBackend_LoadsDirectoryInNameOrder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "02-second.sse"), []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01-first.sse"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := loadResponses(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got[0]) != "first" || string(got[1]) != "second" {
		t.Fatalf("directory responses = %q, want [first second]", got)
	}
	if _, err := loadResponses(t.TempDir()); err == nil {
		t.Fatal("empty directory must be an error")
	}
}

func TestStubBackend_SplitsResponseFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	split := filepath.Join(dir, "two.sse")
	if err := os.WriteFile(split, []byte("first\n"+responseSeparator+"\nsecond\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadResponses(split)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got[0]) != "first" || string(got[1]) != "second\n" {
		t.Fatalf("split responses = %q, want [first \"second\\n\"]", got)
	}
	single := filepath.Join(dir, "one.sse")
	if err := os.WriteFile(single, []byte("only"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = loadResponses(single)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || string(got[0]) != "only" {
		t.Fatalf("single responses = %q, want [only]", got)
	}
	if _, err := loadResponses(filepath.Join(dir, "missing.sse")); err == nil {
		t.Fatal("missing path must be an error")
	}
}

func TestStubBackend_PrintFreePorts(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("go", "run", ".", "-print-free-ports", "2")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("print-free-ports: %v", err)
	}
	fields := strings.Fields(strings.TrimSpace(string(output)))
	if len(fields) != 2 {
		t.Fatalf("print-free-ports output = %q, want two ports on one line", output)
	}
	seen := make(map[string]bool)
	for _, field := range fields {
		port, err := strconv.Atoi(field)
		if err != nil || port < 1 || port > 65535 {
			t.Fatalf("print-free-ports output = %q, want numeric ports", output)
		}
		if seen[field] {
			t.Fatalf("print-free-ports output = %q, want distinct ports", output)
		}
		seen[field] = true
		listener, err := net.Listen("tcp", "127.0.0.1:"+field)
		if err != nil {
			t.Fatalf("printed port %s is not free: %v", field, err)
		}
		_ = listener.Close()
	}
}

func TestStubBackend_LogFailureReturnsError(t *testing.T) {
	t.Parallel()
	log, err := os.CreateTemp(t.TempDir(), "requests-*.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newStubServer([][]byte{[]byte("scripted response")}, log))
	t.Cleanup(server.Close)

	resp, err := server.Client().Post(server.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusInternalServerError || string(body) != "write request log failed\n" {
		t.Fatalf("log failure: status = %d, body = %q", resp.StatusCode, body)
	}
}

func getStatus(t *testing.T, server *httptest.Server) int {
	t.Helper()
	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func postBody(t *testing.T, server *httptest.Server, body string) ([]byte, string) {
	t.Helper()
	resp, err := server.Client().Post(server.URL, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, body = %s", resp.StatusCode, raw)
	}
	return raw, resp.Header.Get("Content-Type")
}
