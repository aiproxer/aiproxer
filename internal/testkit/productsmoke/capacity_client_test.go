//go:build productsmoke

package productsmoke

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

type capacityClient struct {
	plan     *capacity.CapacityPlan
	baseURL  string
	path     string
	http     *http.Client
	phase    string
	bodies   map[string][]byte
	mix      []string
	sessions []*capacitySession
}

type capacitySample struct {
	Tier                int
	Phase               string
	Worker              int
	Seq                 int
	Shape               string
	Session             string
	Turn                int
	CommonPrefixBytes   int64
	PreviousRequestSize int64
	Reset               bool
	Resumed             bool
	StartedAt           time.Time
	TTFT                time.Duration
	Total               time.Duration
	RequestSize         int64
	ResponseSize        int64
	Events              int
	Status              int
	ErrorClass          string
}

func newCapacityClient(t *testing.T, plan *capacity.CapacityPlan, baseURL string, concurrency int, direct bool, sessionEpoch int) *capacityClient {
	t.Helper()
	path, err := plan.FrontendPath()
	phase := "proxy"
	if direct {
		path, err = plan.UpstreamPath()
		phase = "control"
	}
	if err != nil {
		t.Fatalf("capacity client: %v", err)
	}
	c := &capacityClient{
		plan:    plan,
		baseURL: baseURL,
		path:    path,
		http:    newCapacityHTTPClient(concurrency),
		phase:   phase,
		bodies:  make(map[string][]byte, len(plan.Shapes)),
		mix:     plan.ExpandedMix(),
	}
	if plan.IsSession() {
		shape, ok := plan.SessionStartShape()
		if !ok {
			t.Fatalf("capacity client: session start shape %q is missing", plan.Session.StartShape)
		}
		c.sessions = make([]*capacitySession, concurrency)
		for worker := range concurrency {
			c.sessions[worker] = newCapacitySession(plan, shape, worker, concurrency*2+sessionEpoch)
		}
	} else {
		for _, shape := range plan.Shapes {
			body, err := buildCapacityBody(plan, shape)
			if err != nil {
				t.Fatalf("capacity client: %v", err)
			}
			c.bodies[shape.Name] = body
		}
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

func newCapacityHTTPClient(concurrency int) *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          max(64, concurrency*2),
		MaxIdleConnsPerHost:   max(2, concurrency),
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: 0,
	}
	return &http.Client{Transport: transport}
}

// pick selects a cold shape deterministically per worker and sequence, so a
// direct control run replays the same request bodies without shared cursors.
func (c *capacityClient) pick(worker, seq int) string {
	if len(c.mix) == 0 {
		return ""
	}
	return c.mix[(worker*7919+seq+11)%len(c.mix)]
}

// worker runs one closed-loop client. issueCtx stops new requests; requestCtx
// bounds in-flight work during the drain window.
func (c *capacityClient) worker(issueCtx, requestCtx context.Context, tier, worker int, samples chan<- capacitySample) {
	seq := 0
	var sessionID, resumeToken string
	for c.plan.Load.TurnsPerWorker == 0 || seq < c.plan.Load.TurnsPerWorker {
		select {
		case <-issueCtx.Done():
			return
		default:
		}
		name := ""
		var body []byte
		meta := capacityTurnMeta{}
		if c.plan.IsSession() {
			var err error
			body, meta, err = c.sessions[worker].next()
			if err != nil {
				samples <- capacitySample{Tier: tier, Phase: c.phase, Worker: worker, Seq: seq, ErrorClass: "session_build:" + err.Error()}
				return
			}
			name = meta.Shape
		} else {
			var ok bool
			name = c.pick(worker, seq)
			body, ok = c.bodies[name]
			if !ok {
				return
			}
		}
		baseSample := capacitySample{
			Tier:                tier,
			Phase:               c.phase,
			Worker:              worker,
			Seq:                 seq,
			Shape:               name,
			Session:             meta.SessionID,
			Turn:                meta.Turn,
			CommonPrefixBytes:   meta.CommonPrefixBytes,
			PreviousRequestSize: meta.PreviousRequestSize,
			Reset:               meta.Reset,
			RequestSize:         int64(len(body)),
		}
		seq++
		start := time.Now()
		baseSample.StartedAt = start
		reqCtx := requestCtx
		cancel := func() {}
		if c.plan.Load.RequestTimeoutSeconds > 0 {
			reqCtx, cancel = context.WithTimeout(requestCtx, time.Duration(c.plan.Load.RequestTimeoutSeconds)*time.Second)
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+c.path, bytes.NewReader(body))
		if err != nil {
			cancel()
			failed := baseSample
			failed.ErrorClass = "request_build"
			samples <- failed
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if baseSample.Session != "" {
			if baseSample.Reset {
				sessionID, resumeToken = "", ""
			}
			req.Header.Set(aipsdk.HeaderSessionHint, baseSample.Session)
			if sessionID != "" && resumeToken != "" {
				req.Header.Set(aipsdk.HeaderSessionID, sessionID)
				req.Header.Set(aipsdk.HeaderResumeToken, resumeToken)
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			cancel()
			class := "transport"
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				class = "timeout"
			case errors.Is(err, context.Canceled):
				class = "canceled"
			}
			failed := baseSample
			failed.Total = time.Since(start)
			failed.ErrorClass = class
			samples <- failed
			// A persistent transport failure must not spin at full speed.
			if requestCtx.Err() == nil {
				timer := time.NewTimer(10 * time.Millisecond)
				select {
				case <-requestCtx.Done():
				case <-timer.C:
				}
				timer.Stop()
			}
			continue
		}
		status := resp.StatusCode
		if status != http.StatusOK {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			failed := baseSample
			failed.Total = time.Since(start)
			failed.Status = status
			failed.ErrorClass = fmt.Sprintf("http_%d:%s", status, truncate(strings.TrimSpace(string(raw)), 160))
			samples <- failed
			continue
		}
		identityChanged, resumed := false, false
		if baseSample.Session != "" && c.phase == "proxy" {
			id := resp.Header.Get(aipsdk.HeaderSessionID)
			token := resp.Header.Get(aipsdk.HeaderResumeToken)
			identityChanged = sessionID != "" && resumeToken != "" && id != sessionID
			resumed = sessionID != "" && resumeToken != "" && id == sessionID
			if id != "" && token != "" {
				sessionID, resumeToken = id, token
			}
		}
		ttft, responseSize, events, terminal, readErr := readCapacityStream(resp.Body, c.plan.Frontend, start)
		_ = resp.Body.Close()
		cancel()
		sample := baseSample
		sample.Resumed = resumed
		sample.TTFT = ttft
		sample.Total = time.Since(start)
		sample.ResponseSize = responseSize
		sample.Events = events
		sample.Status = status
		switch {
		case readErr != nil && requestCtx.Err() != nil:
			sample.ErrorClass = "canceled"
		case readErr != nil:
			sample.ErrorClass = "read:" + readErr.Error()
		case !terminal:
			sample.ErrorClass = "incomplete_terminal"
		case ttft <= 0:
			sample.ErrorClass = "missing_output"
		case identityChanged:
			sample.ErrorClass = "session_identity_changed"
		}
		samples <- sample
	}
}

func readCapacityStream(body io.Reader, frontend string, start time.Time) (time.Duration, int64, int, bool, error) {
	reader := bufio.NewReaderSize(body, 64<<10)
	var ttft time.Duration
	var total int64
	var events int
	var sawDone bool
	var sawCompleted bool
	firstOutput := true
	for {
		line, readErr := reader.ReadBytes('\n')
		total += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			if len(payload) > 0 {
				if bytes.Equal(payload, []byte("[DONE]")) {
					sawDone = true
				} else {
					events++
					if bytes.Contains(payload, []byte("response.completed")) {
						sawCompleted = true
					}
					if firstOutput && isCapacityOutputEvent(frontend, payload) {
						ttft = time.Since(start)
						firstOutput = false
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ttft, total, events, false, readErr
		}
	}
	terminal := sawDone
	if frontend != "openai-legacy" {
		terminal = sawDone && sawCompleted
	}
	return ttft, total, events, terminal, nil
}

func isCapacityOutputEvent(frontend string, payload []byte) bool {
	if frontend == "openai-legacy" {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &chunk) != nil {
			return false
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				return true
			}
		}
		return false
	}
	var event struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	return json.Unmarshal(payload, &event) == nil && event.Type == "response.output_text.delta" && event.Delta != ""
}

func TestReadCapacityStreamChat(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"hello"}}]}`,
		"",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	ttft, bytesRead, events, terminal, err := readCapacityStream(strings.NewReader(stream), "openai-legacy", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !terminal || events != 2 || bytesRead != int64(len(stream)) {
		t.Fatalf("terminal=%t events=%d bytes=%d", terminal, events, bytesRead)
	}
	if ttft <= 0 {
		t.Fatalf("ttft=%s", ttft)
	}
}

func TestReadCapacityStreamResponses(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	ttft, _, events, terminal, err := readCapacityStream(strings.NewReader(stream), "openai-responses", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !terminal || events != 3 || ttft <= 0 {
		t.Fatalf("terminal=%t events=%d ttft=%s", terminal, events, ttft)
	}
}

func TestReadCapacityStreamRequiresTerminal(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
	_, _, _, terminal, err := readCapacityStream(strings.NewReader(stream), "openai-legacy", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if terminal {
		t.Fatal("missing [DONE] was reported as terminal")
	}
}

func TestReadCapacityStreamChatIgnoresMetadata(t *testing.T) {
	for _, payload := range []string{
		`{"choices":[{"delta":{"role":"assistant"}}]}`,
		`{"choices":[{"delta":{"content":""}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"completion_tokens":1}}`,
	} {
		ttft, _, _, terminal, err := readCapacityStream(strings.NewReader("data: "+payload+"\n\ndata: [DONE]\n"), "openai-legacy", time.Now())
		if err != nil || !terminal || ttft != 0 {
			t.Fatalf("metadata %s: ttft=%s terminal=%t err=%v", payload, ttft, terminal, err)
		}
	}
}

func TestCapacityWorkerRejectsTerminalWithoutOutput(t *testing.T) {
	for _, tc := range []struct{ frontend, stream string }{
		{"openai-legacy", "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n"},
		{"openai-responses", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"\"}\n\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.frontend, func(t *testing.T) {
			issueCtx, stop := context.WithCancel(t.Context())
			defer stop()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				stop()
				_, _ = w.Write([]byte(tc.stream))
			}))
			defer server.Close()
			plan := capacity.MinimalCapacityPlan()
			plan.Frontend = tc.frontend
			plan.Normalize()
			client := newCapacityClient(t, &plan, server.URL, 1, false, 1)
			defer client.http.CloseIdleConnections()
			samples := make(chan capacitySample, 1)
			client.worker(issueCtx, t.Context(), 1, 0, samples)
			if sample := <-samples; sample.ErrorClass != "missing_output" || sample.TTFT != 0 {
				t.Fatalf("metadata-only response counted as output: %+v", sample)
			}
		})
	}
}

func TestCapacityPickCoversWeightedMix(t *testing.T) {
	for _, weight := range []int{19, 56, 2} {
		mix := append(slices.Repeat([]string{"first"}, 18), slices.Repeat([]string{"second"}, weight)...)
		c := &capacityClient{mix: mix}
		for _, worker := range []int{0, 1, 7} {
			counts := map[string]int{}
			for seq := range len(mix) {
				counts[c.pick(worker, seq)]++
			}
			if counts["first"] != 18 || counts["second"] != weight {
				t.Fatalf("worker=%d weights=18/%d counts=%v", worker, weight, counts)
			}
		}
	}
}
