package codexclientcompat

import (
	"math"
	"strings"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func openCodeAgentMatch(in compatInput) bool {
	if matchesAgentFamily(in.agents, agentfacts.FamilyOpenCode) {
		return true
	}
	// Preserve this bridge's historical broad substring match. The classifier
	// uses only agentfacts' bounded token rules.
	for _, candidate := range in.agents {
		if strings.Contains(strings.ToLower(candidate), "opencode") {
			return true
		}
	}
	return false
}

func openCodePromptMatch(in compatInput) bool {
	found := in.prompt.folded
	return found["opencode"] && (found["compatibility"] || found["harness"] || found["tool"])
}

func isOpenCodeHarnessText(text compatText) bool {
	return text.folded["opencode"] && text.folded["tool"]
}

func hasStructuredToolTranscriptItems(items []aipapi.Item) bool {
	for _, item := range items {
		switch item.Kind {
		case aipapi.ItemKindToolResult:
			if item.ToolResult != nil {
				return true
			}
		case aipapi.ItemKindToolCall:
			if item.ToolCall != nil && strings.TrimSpace(item.ToolCall.CallID) != "" && strings.TrimSpace(item.ToolCall.Name) != "" {
				return true
			}
		}
	}
	return false
}

func collectKnownToolCallIDsItems(items []aipapi.Item) map[string]struct{} {
	known := make(map[string]struct{})
	for _, item := range items {
		if item.Kind != aipapi.ItemKindToolCall || item.ToolCall == nil {
			continue
		}
		if id := strings.TrimSpace(item.ToolCall.CallID); id != "" {
			known[id] = struct{}{}
		}
	}
	return known
}

// convertOrphanedToolResultsItems replaces orphaned tool-result items with
// system message items in place, mirroring convertOrphanedToolResults on the
// legacy authority: converted results stay at their original relative
// position and known results are kept untouched.
func convertOrphanedToolResultsItems(call *aipapi.Call) error {
	known := collectKnownToolCallIDsItems(call.Items)
	orphan := func(item aipapi.Item) bool {
		if item.Kind != aipapi.ItemKindToolResult || item.ToolResult == nil {
			return false
		}
		id := strings.TrimSpace(item.ToolResult.CallID)
		if id == "" {
			return true
		}
		_, found := known[id]
		return !found
	}
	// A converted item drops its envelope; siblings sharing a multi-item
	// envelope group would be left inconsistent, so they drop theirs too and
	// stand as bare items (kinds and roles already carry their meaning).
	strippedGroups := make(map[string]struct{})
	for _, item := range call.Items {
		if orphan(item) && item.MessageEnvelope != nil && item.MessageEnvelope.Count > 1 {
			strippedGroups[item.MessageEnvelope.GroupID] = struct{}{}
		}
	}
	out := make([]aipapi.Item, 0, len(call.Items))
	for _, item := range call.Items {
		if orphan(item) {
			converted, err := convertOrphanedToolResultItem(item)
			if err != nil {
				return err
			}
			out = append(out, converted)
			continue
		}
		if item.MessageEnvelope != nil {
			if _, stripped := strippedGroups[item.MessageEnvelope.GroupID]; stripped {
				item.MessageEnvelope = nil
			}
		}
		out = append(out, item)
	}
	call.Items = out
	return nil
}

func convertOrphanedToolResultItem(item aipapi.Item) (aipapi.Item, error) {
	rendered, err := toolResultItemText(item.ToolResult)
	if err != nil {
		return aipapi.Item{}, err
	}
	header := "Prior tool output (original tool call reference unavailable)."
	if id := strings.TrimSpace(item.ToolResult.CallID); id != "" {
		header += " call_id=" + id + "."
	}
	return aipapi.Item{
		Kind:   aipapi.ItemKindMessage,
		Role:   aipapi.RoleSystem,
		Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{
			Kind: aipapi.ContentPartText,
			Text: header + "\n" + rendered,
		}},
	}, nil
}

func toolResultItemText(tr *aipapi.ToolResultItem) (string, error) {
	if tr == nil {
		return "", nil
	}
	if tr.CustomOutputLen() > 0 {
		if tr.CustomOutputBlob != nil {
			return blobread.ReadText(tr.CustomOutputBlob, math.MaxInt)
		}
		return string(tr.CustomOutput), nil
	}
	if tr.OutputLen() > 0 {
		if tr.OutputBlob != nil {
			return blobread.ReadText(tr.OutputBlob, math.MaxInt)
		}
		return tr.Output, nil
	}
	var rendered strings.Builder
	for _, p := range tr.Parts {
		if p.Kind != aipapi.ContentPartText && p.Kind != aipapi.ContentPartToolResult {
			continue
		}
		text := p.Text
		if p.TextBlob != nil {
			var err error
			text, err = blobread.ReadText(p.TextBlob, math.MaxInt)
			if err != nil {
				return "", err
			}
		}
		rendered.WriteString(text)
	}
	return rendered.String(), nil
}

func buildOpenCodeBridge(hasTools bool) string {
	var b strings.Builder
	b.WriteString(openCodeBridgeMarker)
	b.WriteString(":\n")
	if hasTools {
		// Keep this guidance generic. OpenCode tool names and schemas vary by
		// installation, plugin, and session; the structured tool list is the only
		// authoritative source of callable names. Duplicating names in prose makes
		// random session-specific tools look universal and can bias the model toward
		// tools the current request did not actually expose.
		b.WriteString("- Prefer the available client shell tool when command execution is needed.\n")
	} else {
		b.WriteString("- No callable client tools are available in this request. Do not attempt tool calls; respond in plain text or ask the user/client to provide tools.\n")
	}
	b.WriteString("- Never emit textual tool-call syntax such as `to=functions.<name>` or JSON tool calls in assistant content; use structured tool calls only when tools are available.\n")
	if !hasTools {
		// No tools are exposed, so do not append criticalInstruction("OpenCode"):
		// it tells the model to use agent-provided tools, contradicting the
		// "no callable client tools" guidance above and risking spurious tool calls.
		return b.String()
	}
	b.WriteString(
		"- For bash-style tools, arguments MUST be a JSON object with string " +
			"`command` and string `description`.\n" +
			"- Bash-style tools MAY include numeric `timeout` in milliseconds " +
			"and string `workdir` when the client schema exposes them.\n" +
			"- Never emit array-valued `command` arguments for shell execution.\n" +
			"- Do not use `apply_patch`; use the client's native file editing tools instead.\n" +
			"- Do not use `update_plan` or `read_plan`; use the client's task tools instead.\n" +
			"- If you need a working directory, prefer `workdir` over `cd` commands " +
			"or embedding cwd text in `description`.\n" +
			"\n" +
			criticalInstruction("OpenCode"),
	)
	return b.String()
}
