package toolprovenance_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
)

func BenchmarkDecodeWithoutTools(b *testing.B) {
	text := strings.Repeat("x", 256<<10)
	for _, protocol := range []string{"chat", "responses", "messages"} {
		b.Run(protocol, func(b *testing.B) {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + text + `"}],"max_tokens":32}`)
			if protocol == "responses" {
				body = []byte(`{"model":"m","input":"` + text + `"}`)
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				var err error
				switch protocol {
				case "chat":
					_, err = openailegacy.DecodeChatRequest(body, openailegacy.DecodeOptions{RouteSelector: "stub:m"})
				case "responses":
					_, err = openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
				case "messages":
					_, err = anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: "stub:m"})
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
