package streamjson_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openresponsescompat"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type source string

func (s source) Len() int64                   { return int64(len(s)) }
func (s source) SHA256() [32]byte             { return sha256.Sum256([]byte(s)) }
func (s source) Open() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(string(s))), nil }

func blob(t *testing.T, data string) *aipapi.ContentBlob {
	t.Helper()
	b, err := aipapi.NewContentBlob(source(data))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBackendWireAndCredentialReplay(t *testing.T) {
	type makeBackend func(string, []string) execbackend.Backend
	retries := 0
	cases := []struct {
		name       string
		newBackend makeBackend
		path       string
	}{
		{"chat", func(url string, keys []string) execbackend.Backend {
			return openailegacy.New(openailegacy.Config{BaseURL: url, APIKeys: keys, SDKMaxRetries: &retries})
		}, "/v1/chat/completions"},
		{"responses", func(url string, keys []string) execbackend.Backend {
			return openairesponses.New(openairesponses.Config{BaseURL: url, APIKeys: keys, SDKMaxRetries: &retries})
		}, "/v1/responses"},
		{"compatible-chat", func(url string, keys []string) execbackend.Backend {
			return openaicompat.NewBackend(openaicompat.BackendSpec{ID: "compat", BaseURL: url, APIKeys: keys, Flavor: openaicompat.FlavorChat, SDKMaxRetries: &retries})
		}, "/v1/chat/completions"},
		{"compatible-responses", func(url string, keys []string) execbackend.Backend {
			return openaicompat.NewBackend(openaicompat.BackendSpec{
				ID: "compat", BaseURL: url, APIKeys: keys, Flavor: openaicompat.FlavorResponses, SDKMaxRetries: &retries,
				ResolveFlavor: func(aipapi.Call) openaicompat.Flavor { return openaicompat.FlavorResponses },
			})
		}, "/v1/responses"},
		{"openresponses", func(url string, keys []string) execbackend.Backend {
			return openresponsescompat.NewBackend(openresponsescompat.BackendSpec{ID: "compat", BaseURL: url, APIKeys: keys, Caps: aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityDocuments)})
		}, "/v1/responses"},
		{"messages", func(url string, keys []string) execbackend.Backend {
			return anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: strings.TrimSuffix(url, "/v1"), APIKeys: keys, SDKMaxRetries: &retries, SupportsClientOrderedCacheBreakpoints: true})
		}, "/v1/messages"},
	}
	text := strings.Repeat("α <>& ", 12000) + "\u2028\n\"\\"
	file := strings.Repeat("YWJj", 20000)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming} {
				if tc.name == "messages" && mode == aipapi.TransportModeNonStreaming {
					continue
				}
				t.Run(string(mode), func(t *testing.T) {
					call := func(spilled bool) aipapi.Call {
						c := aipapi.Call{Invocation: aipapi.Invocation{TransportMode: mode}}
						if tc.name == "openresponses" {
							c.Invocation.Operation = aipapi.OperationOpenResponsesCreate
							c.Invocation.DeliveryMode = aipapi.DeliveryModeStreaming
							parts := []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}, {Kind: aipapi.ContentPartFileRef, FileName: "payload.txt", FileData: file}}
							if spilled {
								parts[0].Text, parts[0].TextBlob = "", blob(t, text)
								parts[1].FileData, parts[1].FileDataBlob = "", blob(t, file)
							}
							instruction := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "\u2003 " + text + " \u2028"}
							if spilled {
								instruction.Text, instruction.TextBlob = "", blob(t, instruction.Text)
							}
							c.Items = []aipapi.Item{
								{Kind: aipapi.ItemKindMessage, ID: "system_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{instruction}},
								{Kind: aipapi.ItemKindMessage, ID: "msg_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: parts},
							}
						} else {
							part := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
							if spilled {
								part.Text, part.TextBlob = "", blob(t, text)
							}
							c.Items = []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}}
						}
						return c
					}
					assertWireParity(t, tc.newBackend, tc.path, call)
					for _, fixture := range []struct{ name, instruction string }{
						{"leading-only", "\t\u2003 " + text + "end"},
						{"trailing-only", "start" + text + " \u2028\n"},
						{"both", "\t\u2003 " + text + " \u2028\n"},
						{"interior-only", "start" + text + "\t\u2003 end"},
						{"all-whitespace", strings.Repeat("\u2003\t", 20000)},
					} {
						t.Run(fixture.name, func(t *testing.T) {
							if tc.name != "openresponses" {
								assertWireParity(t, tc.newBackend, tc.path, instructionCall(t, mode, []string{fixture.instruction}, []int{0}))
								return
							}
							assertWireParity(t, tc.newBackend, tc.path, func(spilled bool) aipapi.Call {
								c := call(spilled)
								p := &c.Items[0].Content[0]
								p.Text, p.TextBlob = fixture.instruction, nil
								if spilled {
									p.Text, p.TextBlob = "", blob(t, fixture.instruction)
								}
								return c
							})
						})
					}
					if tc.name != "openresponses" {
						t.Run("joined-instructions", func(t *testing.T) {
							for _, fixture := range []struct {
								name   string
								parts  []string
								spills []int
							}{
								{"single", []string{strings.Repeat("\u2003\t ", 7000) + text + strings.Repeat(" \u2028\n", 7000)}, []int{0}},
								{"left-and-interior", []string{" \t", "\u2003 " + text + "\t ", "\u2028 " + text + " \n", "\u00a0 inline \u2003"}, []int{0, 1, 2}},
								{"right", []string{"\t inline \u2003", "\u00a0 " + text + " \u2028\t", " \u2003"}, []int{1, 2}},
								{"blank", []string{strings.Repeat("\u2003\t", 20000)}, []int{0}},
							} {
								t.Run(fixture.name, func(t *testing.T) {
									assertWireParity(t, tc.newBackend, tc.path, instructionCall(t, mode, fixture.parts, fixture.spills))
								})
							}
						})
						if tc.path == "/v1/chat/completions" || tc.name == "messages" {
							t.Run("preserved-instructions", func(t *testing.T) {
								instruction := "\u2003\t " + text + " \u2028\n"
								build := instructionCall(t, mode, []string{instruction, " inline "}, []int{0})
								body := assertWireParity(t, tc.newBackend, tc.path, func(spilled bool) aipapi.Call {
									c := build(spilled)
									if tc.name == "messages" {
										c.SemanticExtensions = []aipapi.SemanticExtension{orderedSystemAnchor(t, instruction)}
									} else {
										name := "named"
										c.Instructions[0].Name = &name
									}
									return c
								})
								if tc.name == "messages" {
									assertOrderedSystemMarker(t, body, instruction)
								}
							})
						}
						if tc.name == "messages" {
							t.Run("leading-system-block", func(t *testing.T) {
								build := instructionCall(t, mode, []string{" \u2003" + text + " \t"}, []int{0})
								assertWireParity(t, tc.newBackend, tc.path, func(spilled bool) aipapi.Call {
									c := build(spilled)
									c.Invocation.Operation = aipapi.OperationOpenAIChatCompletions
									instruction := c.Instructions[0].Parts[0]
									system := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "system_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: instruction.Text, TextBlob: instruction.TextBlob}}}
									c.Items = append([]aipapi.Item{system}, c.Items...)
									c.Instructions = nil
									return c
								})
							})
						}
					}
				})
			}
		})
	}
}

type unopenedSource struct{ source }

func (unopenedSource) Open() (io.ReadCloser, error) {
	return nil, errors.New("test source must not be opened")
}

func TestMessagesRejectSpilledAnchorMismatchBeforeReadOrSend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("mismatched anchor reached the upstream")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	be := anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: srv.URL, APIKeys: []string{"test-key"}, SupportsClientOrderedCacheBreakpoints: true})
	original := strings.Repeat("original ", 8000)
	b, err := aipapi.NewContentBlob(unopenedSource{source(original + "changed")})
	if err != nil {
		t.Fatal(err)
	}
	call := instructionCall(t, aipapi.TransportModeStreaming, []string{original}, nil)(false)
	call.SemanticExtensions = []aipapi.SemanticExtension{orderedSystemAnchor(t, original)}
	part := &call.Instructions[0].Parts[0]
	part.Text, part.TextBlob = "", b
	stream, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "test-model"}})
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "ordered cache breakpoint anchor mismatch") {
		t.Fatalf("expected a local anchor mismatch, got %v", err)
	}
}

func instructionCall(t *testing.T, mode aipapi.TransportMode, texts []string, spills []int) func(bool) aipapi.Call {
	t.Helper()
	return func(spilled bool) aipapi.Call {
		parts := make([]aipapi.Part, len(texts))
		for i, value := range texts {
			parts[i] = aipapi.TextPart(value)
		}
		if spilled {
			for _, i := range spills {
				parts[i].Text, parts[i].TextBlob = "", blob(t, texts[i])
			}
		}
		return aipapi.Call{
			Invocation:   aipapi.Invocation{TransportMode: mode},
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}},
			Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}}},
		}
	}
}

func orderedSystemAnchor(t *testing.T, text string) aipapi.SemanticExtension {
	t.Helper()
	anchor, err := aipapi.NewOrderedCacheAnchor("system", 0, 0, aipapi.AutomaticCacheTTL5m, text)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	return ext
}

func assertOrderedSystemMarker(t *testing.T, body []byte, text string) {
	t.Helper()
	var wire struct {
		System []struct {
			Text         string
			CacheControl *struct{ Type, TTL string } `json:"cache_control"`
		}
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.System) != 2 || wire.System[0].Text != text || wire.System[1].Text != " inline " {
		t.Fatal("ordered system blocks changed")
	}
	first := wire.System[0].CacheControl
	if first == nil || first.Type != "ephemeral" || first.TTL != "5m" || wire.System[1].CacheControl != nil {
		t.Fatal("expected the 5m cache marker on only the first system block")
	}
}

func assertWireParity(t *testing.T, factory func(string, []string) execbackend.Backend, path string, call func(bool) aipapi.Call) []byte {
	t.Helper()
	want := captureSends(t, factory, path, call(false), []string{"second"})[0]
	wantDigest := sha256.Sum256(want)
	for i, send := range captureSends(t, factory, path, call(true), []string{"first", "second"}) {
		if len(send) != len(want) || sha256.Sum256(send) != wantDigest || !bytes.Equal(send, want) {
			t.Fatalf("attempt %d differs from inline: got %d bytes, want %d", i, len(send), len(want))
		}
	}
	return want
}

func captureSends(t *testing.T, factory func(string, []string) execbackend.Backend, path string, call aipapi.Call, keys []string) [][]byte {
	t.Helper()
	type observed struct {
		raw              []byte
		len              int64
		key, contentType string
		path, method     string
		err              error
	}
	seen := make(chan observed, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" {
			key = r.Header.Get("x-api-key")
		}
		seen <- observed{raw, r.ContentLength, key, r.Header.Get("Content-Type"), r.URL.Path, r.Method, err}
		w.Header().Set("Content-Type", "application/json")
		if key == "first" {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"test rejection"}}`)
	}))
	defer srv.Close()
	be := factory(srv.URL+"/v1", keys)
	stream, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "test-model"}})
	if err == nil {
		_, err = aipapi.Collect(t.Context(), stream)
	}
	if err == nil {
		t.Fatal("expected terminal response")
	}
	if len(seen) != len(keys) {
		t.Fatalf("HTTP sends = %d, want %d; open error: %v", len(seen), len(keys), err)
	}
	sends := make([][]byte, 0, len(keys))
	for _, key := range keys {
		o := <-seen
		if o.path != path || o.method != http.MethodPost {
			t.Fatalf("request = %s %s, want POST %s", o.method, o.path, path)
		}
		if o.err != nil || o.len != int64(len(o.raw)) || o.key != key || o.contentType != "application/json" {
			t.Fatalf("send: length=%d/%d key=%q type=%q error=%v", o.len, len(o.raw), o.key, o.contentType, o.err)
		}
		sends = append(sends, o.raw)
	}
	return sends
}

// Wire characterization (2601-01-02): spilled ordered item content must
// reach the Anthropic wire byte-identical to inline ordered content.
// Fragment projection slots the ordered ContentPart blobs per call; the
// marker path must survive the adapter's checked legacy view derivation.
func TestMessagesOrderedSpillWireParity(t *testing.T) {
	retries := 0
	factory := func(url string, keys []string) execbackend.Backend {
		return anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: strings.TrimSuffix(url, "/v1"), APIKeys: keys, SDKMaxRetries: &retries, SupportsClientOrderedCacheBreakpoints: true})
	}
	text := strings.Repeat("α <>& ", 12000) + "\u2028\n\"\\"
	call := func(spilled bool) aipapi.Call {
		instruction := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "\u2003 " + text + " \u2028"}
		user := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
		if spilled {
			instruction.Text, instruction.TextBlob = "", blob(t, instruction.Text)
			user.Text, user.TextBlob = "", blob(t, user.Text)
		}
		return aipapi.Call{
			Invocation: aipapi.Invocation{TransportMode: aipapi.TransportModeStreaming},
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "system_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{instruction}},
				{Kind: aipapi.ItemKindMessage, ID: "msg_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{user}},
			},
		}
	}
	assertWireParity(t, factory, "/v1/messages", call)
}

// Ordered twin of the deleted legacy custom-tool-output leg: spilled
// ordered CustomOutputBlob must reach the chat and responses wires
// byte-identical to inline CustomOutput for structured and quoted
// string payloads.
func TestOrderedCustomToolOutputSpillWireParity(t *testing.T) {
	retries := 0
	text := strings.Repeat("\u03b1 <>& ", 12000) + "\u2028\n\"\\"
	outputs := []struct{ id, raw string }{
		{"array", ` [ { "type": "input_text", "text": "` + strings.Repeat("\u03b1 <>& ", 12000) + `\u2028\n\"\\" }, {"type":"input_text","text":"tail <>&"} ] `},
		{"string", ` "custom <>&\n" `},
	}
	call := func(spilled bool) aipapi.Call {
		user := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
		if spilled {
			user.Text, user.TextBlob = "", blob(t, text)
		}
		c := aipapi.Call{
			Invocation: aipapi.Invocation{TransportMode: aipapi.TransportModeStreaming},
			Tools:      []aipapi.ToolDef{{Name: "custom_tool", Custom: &aipapi.CustomToolFormat{Type: "text"}}},
			Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg_1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{user}}},
		}
		for _, output := range outputs {
			c.Items = append(c.Items,
				aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: "m_call_" + output.id, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: output.id, Name: "custom_tool", Arguments: "do it", CustomArgumentJSON: `"do it"`, CustomTool: true}},
			)
			result := &aipapi.ToolResultItem{CallID: output.id, Name: "custom_tool"}
			if spilled {
				result.CustomOutputBlob = blob(t, output.raw)
			} else {
				result.CustomOutput = json.RawMessage(output.raw)
			}
			c.Items = append(c.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ID: "m_res_" + output.id, Status: aipapi.ItemStatusCompleted, ToolResult: result})
		}
		return c
	}
	chat := func(url string, keys []string) execbackend.Backend {
		return openailegacy.New(openailegacy.Config{BaseURL: url, APIKeys: keys, SDKMaxRetries: &retries})
	}
	assertWireParity(t, chat, "/v1/chat/completions", call)
	responses := func(url string, keys []string) execbackend.Backend {
		return openairesponses.New(openairesponses.Config{BaseURL: url, APIKeys: keys, SDKMaxRetries: &retries})
	}
	assertWireParity(t, responses, "/v1/responses", call)
}
