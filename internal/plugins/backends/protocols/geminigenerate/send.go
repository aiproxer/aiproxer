package geminigenerate

import (
	"context"
	"iter"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"google.golang.org/genai"
)

func generateContentStream(ctx context.Context, cfg Config, key string, sp StreamParams, fragments streamjson.Fragments) (iter.Seq2[*genai.GenerateContentResponse, error], error) {
	cfg.HTTPClient = httpclient.StreamingClient(cfg.HTTPClient)
	if fragments.Present() {
		cfg.HTTPClient = clientWithFragments(cfg.HTTPClient, fragments)
	}
	client, err := newGenaiClient(ctx, cfg, key)
	if err != nil {
		return nil, err
	}
	observePreparedInput(ctx, sp, fragments)
	return client.Models.GenerateContentStream(ctx, sp.Model, sp.Contents, sp.Config), nil
}

func clientWithFragments(base *http.Client, fragments streamjson.Fragments) *http.Client {
	client := &http.Client{}
	if base != nil {
		*client = *base
	}
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	client.Transport = fragmentTransport{next: next, fragments: fragments}
	return client
}

type fragmentTransport struct {
	next      http.RoundTripper
	fragments streamjson.Fragments
}

func (t fragmentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.fragments.Middleware(req, t.next.RoundTrip)
}
