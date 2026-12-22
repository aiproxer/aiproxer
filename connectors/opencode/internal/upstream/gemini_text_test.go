package upstream

import "testing"

func TestGeminiTextFromJSON(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{
			name: "all text parts concatenated",
			raw:  `{"candidates":[{"content":{"parts":[{"text":"Hello, "},{"functionCall":{"name":"lookup","args":{"q":"x"}}},{"text":"world"}]}}]}`,
			want: "Hello, world",
		},
		{
			name: "single text part",
			raw:  `{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`,
			want: "hello",
		},
		{
			name: "first candidate without text falls back to next",
			raw:  `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}},{"content":{"parts":[{"text":"fallback"}]}}]}`,
			want: "fallback",
		},
		{
			name:    "no text anywhere errors",
			raw:     `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}}]}`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text, err := geminiTextFromJSON([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("text=%q, want error", text)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if text != tc.want {
				t.Fatalf("text=%q, want %q", text, tc.want)
			}
		})
	}
}
