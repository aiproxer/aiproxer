package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestContextWorkspace_UsesExistingHarnessContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		system string
		user   string
		want   bool
	}{
		{name: "Pi", system: "tool instructions\n\n<cwd>\n" + dir + "\n</cwd>", want: true},
		{name: "Pi with extension context", system: "tool instructions\n\n<cwd>\n" + dir + "\n</cwd>\n\n<agent_memory>\ncontent\n</agent_memory>\n\n<mcp_servers>\n</mcp_servers>", want: true},
		{name: "Claude", system: "CWD: " + dir, want: true},
		{name: "Codex", user: "<environment_context>\n<cwd>" + dir + "</cwd>\n</environment_context>", want: true},
		{name: "plain user prose", user: "CWD: " + dir},
		{name: "missing host directory", system: "Working directory: " + filepath.Join(dir, "absent")},
		{name: "file not directory", system: "Working directory: " + filepath.Join(dir, "file")},
		{name: "empty tagged data", system: "<cwd>\n</cwd>"},
		{name: "embedded transcript", system: "<cwd>\n" + dir + "\n</cwd>\nEnd of a transcript."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			call := aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(tt.system)}}},
				Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: tt.user}}}},
			}
			attempt := aipapi.CloneCall(call)
			if got, err := applyContextWorkspace(&attempt, &call); err != nil || got != tt.want {
				t.Fatalf("workspace inferred = %v, want %v", got, tt.want)
			}
			if tt.want {
				var got string
				if err := json.Unmarshal(attempt.Extensions["workspace_path"], &got); err != nil || got != dir {
					t.Fatalf("workspace = %q, %v", got, err)
				}
				attempt.Extensions["workspace_path"] = json.RawMessage(`"/operator-workspace"`)
				if got, err := applyContextWorkspace(&attempt, &call); got || err != nil {
					t.Fatal("workspace context must not override an explicit workspace")
				}
			}
			if len(call.Extensions) != 0 {
				t.Fatal("candidate detection changed original call")
			}
		})
	}
}

func TestContextWorkspace_UnreadableContextDoesNotSelectFallback(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	text := strings.Repeat("x", spill.Threshold)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	session.Close()
	call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	attempt := aipapi.Call{}
	got, err := applyContextWorkspace(&attempt, &call)
	if got || !errors.Is(err, aipapi.ErrContentBlobRead) || len(attempt.Extensions) != 0 {
		t.Fatalf("unreadable workspace: inferred=%v err=%v", got, err)
	}
	attempt.Extensions = map[string]json.RawMessage{"workspace_path": json.RawMessage(`"/explicit"`)}
	got, err = applyContextWorkspace(&attempt, &call)
	if got || err != nil {
		t.Fatalf("explicit workspace: inferred=%v err=%v", got, err)
	}
}
