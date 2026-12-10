package codexclientcompat

import (
	"math"
	"strings"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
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

func hasStructuredToolTranscript(msgs []aipapi.Message) bool {
	for _, m := range msgs {
		if m.Role == aipapi.RoleTool {
			for _, p := range m.Parts {
				if p.Kind == aipapi.PartToolResult {
					return true
				}
			}
		}
		if m.Role != aipapi.RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind != aipapi.PartJSON {
				continue
			}
			if isFunctionCallPart(p) {
				return true
			}
		}
	}
	return false
}

// parseFunctionCallID extracts the call id and tool name from an assistant
// function-call part. It accepts both Responses-style ("function_call") and
// Chat Completions-style ("function") type tags so the accepted variants stay
// in sync across callers. ok is true when the part is a recognized function-call
// part; id and name are trimmed and may be empty.
func parseFunctionCallID(p aipapi.Part) (id, name string, ok bool) {
	if p.Kind != aipapi.PartJSON {
		return "", "", false
	}
	// Canonical parts carry the tool identity at the top level and Content is
	// the argument document.
	if id = strings.TrimSpace(p.ToolCallID); id != "" {
		return id, strings.TrimSpace(p.ToolName), true
	}
	if name = strings.TrimSpace(p.ToolName); name != "" {
		return "", name, true
	}
	// Legacy envelope continuation: an older frontend kept the Responses
	// function_call object inside Content and left the top-level identity empty.
	if len(p.Content) == 0 {
		return "", "", false
	}
	var fc struct {
		Type     string `json:"type"`
		CallID   string `json:"call_id"`
		ID       string `json:"id"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if jsoncodec.Unmarshal(p.Content, &fc) != nil {
		return "", "", false
	}
	if !strings.EqualFold(fc.Type, "function_call") && !strings.EqualFold(fc.Type, "function") {
		return "", "", false
	}
	id = strings.TrimSpace(firstNonEmpty(fc.CallID, fc.ID))
	name = strings.TrimSpace(fc.Name)
	if name == "" && fc.Function != nil {
		name = strings.TrimSpace(fc.Function.Name)
	}
	return id, name, true
}

func isFunctionCallPart(p aipapi.Part) bool {
	id, name, ok := parseFunctionCallID(p)
	return ok && id != "" && name != ""
}

func convertOrphanedToolResults(call *aipapi.Call) error {
	known := collectKnownToolCallIDs(call.Messages)
	out := make([]aipapi.Message, 0, len(call.Messages))
	for _, m := range call.Messages {
		if m.Role != aipapi.RoleTool {
			out = append(out, m)
			continue
		}
		// Flush kept tool parts in place so converted orphaned results are emitted
		// in the same relative order they appear in the original message. Buffering
		// kept parts until the loop ends would move orphaned (now System) results
		// ahead of earlier known results and misrepresent tool/result ordering.
		var kept []aipapi.Part
		flushKept := func() {
			if len(kept) > 0 {
				out = append(out, aipapi.Message{Role: aipapi.RoleTool, Parts: kept})
				kept = nil
			}
		}
		for _, p := range m.Parts {
			if p.Kind != aipapi.PartToolResult {
				kept = append(kept, p)
				continue
			}
			callID := strings.TrimSpace(p.ToolCallID)
			if callID != "" {
				if _, ok := known[callID]; ok {
					kept = append(kept, p)
					continue
				}
			}
			converted, err := convertOrphanedToolResult(p)
			if err != nil {
				return err
			}
			flushKept()
			out = append(out, converted)
		}
		flushKept()
	}
	call.Messages = out
	return nil
}

func collectKnownToolCallIDs(msgs []aipapi.Message) map[string]struct{} {
	known := make(map[string]struct{})
	for _, m := range msgs {
		if m.Role != aipapi.RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind != aipapi.PartJSON {
				continue
			}
			// Accept Responses-style ("function_call") and Chat Completions-style
			// ("function") assistant tool calls so matching tool results are preserved.
			id, _, ok := parseFunctionCallID(p)
			if !ok {
				continue
			}
			if id != "" {
				known[id] = struct{}{}
			}
		}
	}
	return known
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

func convertOrphanedToolResult(p aipapi.Part) (aipapi.Message, error) {
	rendered, blob := p.Text, p.TextBlob
	if p.ContentLen() > 0 {
		rendered, blob = string(p.Content), p.ContentBlob
	}
	if blob != nil {
		var err error
		rendered, err = blobread.ReadText(blob, math.MaxInt)
		if err != nil {
			return aipapi.Message{}, err
		}
	}
	header := "Prior tool output (original tool call reference unavailable)."
	if id := strings.TrimSpace(p.ToolCallID); id != "" {
		header += " call_id=" + id + "."
	}
	return aipapi.Message{
		Role:  aipapi.RoleSystem,
		Parts: []aipapi.Part{aipapi.TextPart(header + "\n" + rendered)},
	}, nil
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
