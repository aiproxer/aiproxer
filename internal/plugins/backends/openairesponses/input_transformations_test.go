package openairesponses

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type transformationTransport func(*http.Request) (*http.Response, error)

func (f transformationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type transformationFixture struct {
	streaming bool
	status    string
	eventType string
}

func TestInputTransformationsAreAdvisory(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const report = `,"input_transformations":[
		{"type":"reasoning","action":"removed","id":"opaque-1","reason":"prefix_mismatch"},
		{"type":"reasoning","action":"removed","id":"opaque-2","reason":"end_user_mismatch"},
		{"type":"reasoning","action":"removed","id":"opaque-3","reason":"model_mismatch"},
		{"type":"reasoning","action":"removed","id":"opaque-4","reason":"opaque-future-reason"},
		{"type":"reasoning","action":"updated","id":"opaque-5","reason":"prefix_mismatch"}
	]`

	for _, tc := range []transformationFixture{
		{streaming: true, status: "completed", eventType: "response.completed"},
		{status: "completed"},
		{streaming: true, status: "incomplete", eventType: "response.incomplete"},
		{status: "incomplete"},
	} {
		name := fmt.Sprintf("%s/streaming=%v", tc.status, tc.streaming)
		t.Run(name, func(t *testing.T) {
			absentEvents := runTransformationsFixture(t, tc, "")
			require.Contains(t, logs.String(), `"status":"absent"`)
			logs.Reset()
			emptyEvents := runTransformationsFixture(t, tc, `,"input_transformations":[]`)
			require.Contains(t, logs.String(), `"status":"empty"`)
			logs.Reset()

			reportEvents := runTransformationsFixture(t, tc, report)
			require.Equal(t, absentEvents, emptyEvents)
			require.Equal(t, absentEvents, reportEvents)
			got := logs.String()
			require.Equal(t, 1, strings.Count(got, "openai_responses_input_transformations"))
			require.Contains(t, got, `"status":"removed"`)
			for _, reason := range []string{"prefix_mismatch", "end_user_mismatch", "model_mismatch", "other"} {
				require.Contains(t, got, `"`+reason+`":1`)
			}
			require.NotContains(t, got, "opaque-")
			require.NotContains(t, got, "resp_private")
			logs.Reset()

			if tc.status == "incomplete" {
				require.NotEmpty(t, absentEvents)
				last := absentEvents[len(absentEvents)-1]
				require.Equal(t, aipapi.EventResponseFinished, last.Kind)
				require.Equal(t, "incomplete", last.ResponseStatus)
			}
		})
	}
}

func runTransformationsFixture(t *testing.T, tc transformationFixture, extra string) []aipapi.Event {
	t.Helper()
	incomplete := ""
	if tc.status == "incomplete" {
		incomplete = `,"incomplete_details":{"reason":"max_output_tokens"}`
	}
	body := `{"id":"resp_private","status":"` + tc.status + `","output":[]` + incomplete + extra + "}"
	contentType := "application/json"
	mode := aipapi.TransportModeNonStreaming
	if tc.streaming {
		mode = aipapi.TransportModeStreaming
		body = "event: " + tc.eventType + "\ndata: {\"type\":\"" + tc.eventType + "\",\"response\":" + strings.ReplaceAll(body, "\n", "") + "}\n\n"
		contentType = "text/event-stream"
	}
	be := New(Config{BaseURL: DefaultBaseURL, APIKey: "fixture", HTTPClient: &http.Client{
		Transport: transformationTransport(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": {contentType}},
			}, nil
		}),
	}})
	ctx := context.Background()
	stream, err := be.Open(ctx, aipapi.Call{Invocation: aipapi.Invocation{TransportMode: mode}},
		routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-6.2-astra"}})
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	var events []aipapi.Event
	for {
		event, err := stream.Recv(ctx)
		if err == io.EOF {
			return events
		}
		require.NoError(t, err)
		events = append(events, event)
	}
}
