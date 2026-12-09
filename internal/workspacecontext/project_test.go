package workspacecontext

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestInfer_SpillMatchesInline(t *testing.T) {
	const path = "/workspace/é"
	// Large CRLF text also catches full-size replacements and concatenation.
	long := strings.Repeat("long prose line\r\n", 1<<17)
	for _, tt := range []struct {
		name, text, want string
		role             aipapi.Role
		region           string
	}{
		{"legacy instruction", long + "Working directory: " + path, path, aipapi.RoleSystem, "instructions"},
		{"legacy developer", strings.Repeat("x", (96<<10)-7) + "\nWorking directory: " + path, path, aipapi.RoleDeveloper, "messages"},
		{"ordered Claude facts", "\u2003# Environment\r\nYou have been invoked in the following environment:\r\n" + long + "- Primary working directory: " + path, path, aipapi.RoleDeveloper, "items"},
		{"ordered trailing CWD", long + "<cwd>\r\n" + path + "\r\n</cwd>\r\n<agent_memory>\r\n" + long, path, aipapi.RoleSystem, "items"},
		{"ordered Codex context", "\u2003<environment_context>\n" + long + "<cwd>" + path + "</cwd>", path, aipapi.RoleUser, "items"},
		{"unanchored Codex context", long + "<environment_context>\n<cwd>" + path + "</cwd>", "", aipapi.RoleUser, "messages"},
		{"unanchored Claude facts", long + "- Primary working directory: " + path, "", aipapi.RoleSystem, "instructions"},
		{"embedded trailing CWD", long + "<cwd>\n" + path + "\n</cwd>\nprose", "", aipapi.RoleSystem, "items"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			construct := func(text string, blob *aipapi.ContentBlob) *aipapi.Call {
				msg := aipapi.Message{Role: tt.role, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text, TextBlob: blob}}}
				switch tt.region {
				case "instructions":
					return &aipapi.Call{Instructions: []aipapi.Message{msg}}
				case "messages":
					return &aipapi.Call{Messages: []aipapi.Message{msg}}
				default:
					return &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: tt.role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text, TextBlob: blob}}}}}
				}
			}
			inline, ok, err := Infer(construct(tt.text, nil))
			require.NoError(t, err)
			require.Equal(t, tt.want, inline)
			require.Equal(t, tt.want != "", ok)

			// Spill borrows a single-slab view, so inference does not copy the
			// payload. A fragment spanning slabs falls back to one bounded buffer
			// per scan (documented in docs/operations-limits.md), which this limit
			// still bounds.
			for _, tc := range []struct {
				name   string
				ledger *spill.Ledger
				limit  uint64
			}{
				{name: "slab_backed", ledger: spill.NewLedger(), limit: uint64(len(tt.text)) + (512 << 10)},
			} {
				session := spill.NewSession(tc.ledger, nil)
				t.Cleanup(session.Close)
				src, err := session.Store(strings.NewReader(tt.text), int64(len(tt.text)))
				require.NoError(t, err)
				blob, err := aipapi.NewContentBlob(src)
				require.NoError(t, err)
				call := construct("", blob)
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				got, ok, err := Infer(call)
				runtime.ReadMemStats(&after)
				require.NoError(t, err, tc.name)
				require.Equal(t, tt.want, got, tc.name)
				require.Equal(t, tt.want != "", ok, tc.name)
				require.Less(t, after.TotalAlloc-before.TotalAlloc, tc.limit, tc.name)
			}
		})
	}
}

func TestDerive_UnreadablePreferredContextIsNotAbsence(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	text := strings.Repeat("x", spill.Threshold)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	session.Close()
	call := &aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}},
		Messages:     []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("<environment_context><cwd>/fallback</cwd>")}}},
	}
	got, ok, err := Derive(call)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.False(t, ok)
	require.Empty(t, got)
	call.Extensions = map[string]json.RawMessage{"cwd": json.RawMessage(`"/explicit"`)}
	got, ok, err = Derive(call)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "/explicit", got)
}
