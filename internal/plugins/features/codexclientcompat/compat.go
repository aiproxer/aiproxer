package codexclientcompat

import (
	"context"
	"maps"
	"strings"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	openCodeBridgeMarker = "OpenCode compatibility mode"
	piBridgeMarker       = "Pi compatibility mode"
	droidBridgeMarker    = "Factory Droid compatibility mode"
	hermesBridgeMarker   = "Hermes Agent compatibility mode"

	extAgentKey           = "agent"
	extUserAgentKey       = "user_agent"
	extCodexAgentKey      = "openai_codex.agent"
	extHeadersKey         = "headers"
	extCodexToolStrictKey = "openai_codex.tool_strict"

	codexDefaultInstruction = "You are Codex, based on GPT-5. You are running as a coding agent in the Codex CLI on a user's computer."
)

// CodexIgnoreUnsupportedGenParamsExt is the canonical-call extension key (bool).
// When true, temperature, top_p, and max_output_tokens are dropped instead of
// failing payload build; used by codex-client-compat for OpenCode and similar clients.
// It belongs to this feature rather than to core: backend adapters that support
// the flag decode it here and install the result as their own authority-clamp
// callback, while core keeps only the provider-neutral callback seam.
const CodexIgnoreUnsupportedGenParamsExt = "openai_codex.ignore_unsupported_gen_params"

type compatInput struct {
	agents []string
	prompt compatText
}

type compatBridge struct {
	marker        string
	matchesAgent  func(compatInput) bool
	matchesPrompt func(compatInput) bool
	filter        func(compatText) bool
	build         func(*aipapi.Call) string
	beforeApply   func(*aipapi.Call) error
}

var compatBridges = []compatBridge{
	{
		marker:        openCodeBridgeMarker,
		matchesAgent:  openCodeAgentMatch,
		matchesPrompt: openCodePromptMatch,
		filter:        isOpenCodeHarnessText,
		build:         func(call *aipapi.Call) string { return buildOpenCodeBridge(len(call.Tools) > 0) },
		beforeApply:   convertOrphanedToolResults,
	},
	{
		marker:        piBridgeMarker,
		matchesAgent:  piAgentMatch,
		matchesPrompt: piPromptMatch,
		filter:        isPiHarnessText,
		build:         func(*aipapi.Call) string { return buildPiBridge() },
	},
	{
		marker:        droidBridgeMarker,
		matchesAgent:  droidAgentMatch,
		matchesPrompt: droidPromptMatch,
		filter:        isDroidHarnessText,
		build:         func(call *aipapi.Call) string { return buildDroidBridge(collectCallToolNames(call)) },
	},
	{
		marker:        hermesBridgeMarker,
		matchesAgent:  hermesAgentMatch,
		matchesPrompt: hermesPromptMatch,
		filter:        isHermesBridgeText,
		build:         func(*aipapi.Call) string { return buildHermesBridge() },
		beforeApply:   applyHermesToolStrict,
	},
}

func ApplyCompat(call *aipapi.Call) {
	_ = applyCompat(call)
}

func applyCompat(call *aipapi.Call) error { return applyCompatWithContext(context.Background(), call) }

func applyCompatWithContext(ctx context.Context, call *aipapi.Call) (err error) {
	receipt := policydecision.DirectiveMutation{PreservesExisting: true, PreservesSourceMapping: true}
	defer func() {
		if err == nil {
			policydecision.ReportDirectiveMutation(ctx, receipt)
		}
	}()
	if call == nil {
		return nil
	}
	itemsPath := compatItemsEnabled(call)
	if call.HasItemAuthority() && !itemsPath {
		// Ordered-items calls outside the Chat gate are left untouched: the
		// items port is deliberately not activated for other origins, and the
		// legacy mutation below is Messages-shaped, so running it on item
		// authority would corrupt the call instead of repairing it.
		return nil
	}
	in := compatInput{agents: collectAgentCandidates(call)}
	bridge := selectAgentBridge(in)
	if bridge == nil {
		prompt, err := readCompatText(call.Instructions, call.Messages)
		if err != nil {
			return err
		}
		if itemsPath {
			itemPrompt, err := readCompatTextItems(call.Items)
			if err != nil {
				return err
			}
			prompt.merge(itemPrompt)
		}
		in.prompt = prompt
		bridge = selectPromptBridge(in)
		if bridge == nil {
			if itemsPath {
				bridge = fallbackCompatBridgeItems(call)
			} else {
				bridge = fallbackCompatBridge(call)
			}
			if bridge == nil {
				return nil
			}
		}
	}
	out := *call
	out.Extensions = maps.Clone(call.Extensions)
	applyIgnoreUnsupportedGenParams(&out)
	if itemsPath {
		if err := applyCompatItems(&out, bridge, &receipt); err != nil {
			return err
		}
		*call = out
		return nil
	}
	out.Messages, err = filterHarnessMessages(call.Messages, bridge.filter)
	if err != nil {
		return err
	}
	out.Instructions, err = filterHarnessMessages(call.Instructions, bridge.filter)
	if err != nil {
		return err
	}
	if len(out.Messages) != len(call.Messages) || len(out.Instructions) != len(call.Instructions) {
		receipt.PreservesExisting = false
		receipt.PreservesSourceMapping = false
	}
	if bridge.beforeApply != nil {
		receipt.PreservesExisting = false
		receipt.PreservesSourceMapping = false
		if err := bridge.beforeApply(&out); err != nil {
			return err
		}
	}
	if len(out.Tools) > 0 || bridge.marker == openCodeBridgeMarker {
		block := bridge.build(&out)
		instructions, err := readCompatText(out.Instructions)
		if err != nil {
			return err
		}
		messages, err := readCompatText(out.Messages)
		if err != nil {
			return err
		}
		if !instructions.exact[bridge.marker] {
			if !instructions.nonBlank && len(out.Instructions) > 0 {
				receipt.PreservesExisting = false
				receipt.PreservesSourceMapping = false
			}
			appendBridgeInstructions(&out, instructions, bridge.marker, block)
			receipt.Emitted = append(receipt.Emitted, policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: len(out.Instructions) - 1})
		}
		if !messages.exact[bridge.marker] {
			for i, m := range out.Messages {
				if m.Role == aipapi.RoleSystem || m.Role == aipapi.RoleDeveloper {
					receipt.Moved = append(receipt.Moved, policydecision.DirectiveMove{From: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionMessages, Index: i}, To: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionMessages, Index: i + 1}})
				}
			}
			receipt.Emitted = append(receipt.Emitted, policydecision.DirectivePosition{Region: policydecision.DirectiveRegionMessages, Index: 0})
			out.Messages = append([]aipapi.Message{{
				Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(block)},
			}}, out.Messages...)
		}
	}
	*call = out
	return nil
}

func selectAgentBridge(in compatInput) *compatBridge {
	for i := range compatBridges {
		if compatBridges[i].matchesAgent(in) {
			return &compatBridges[i]
		}
	}
	return nil
}

func selectPromptBridge(in compatInput) *compatBridge {
	for i := range compatBridges {
		if compatBridges[i].matchesPrompt(in) {
			return &compatBridges[i]
		}
	}
	return nil
}

func fallbackCompatBridge(call *aipapi.Call) *compatBridge {
	if call == nil || len(call.Tools) > 0 || !hasStructuredToolTranscript(call.Messages) {
		return nil
	}
	for i := range compatBridges {
		if compatBridges[i].marker == openCodeBridgeMarker {
			return &compatBridges[i]
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func matchesAgentFamily(candidates []string, family agentfacts.Family) bool {
	for _, candidate := range candidates {
		if matchesSingleAgentFamily(candidate, family) {
			return true
		}
	}
	return false
}

func matchesSingleAgentFamily(candidate string, family agentfacts.Family) bool {
	match, ok := agentfacts.MatchIdentity(candidate)
	return ok && match.Family == family
}

func collectAgentCandidates(call *aipapi.Call) []string {
	out := make([]string, 0, 4)
	for _, key := range []string{extAgentKey, extUserAgentKey, extCodexAgentKey} {
		if raw, ok := call.Extensions[key]; ok {
			var agent string
			if jsoncodec.Unmarshal(raw, &agent) == nil && strings.TrimSpace(agent) != "" {
				out = append(out, agent)
			}
		}
	}
	if raw, ok := call.Extensions[extHeadersKey]; ok {
		var headers map[string]string
		if jsoncodec.Unmarshal(raw, &headers) == nil {
			for _, key := range []string{"user-agent", "User-Agent"} {
				if ua := strings.TrimSpace(headers[key]); ua != "" {
					out = append(out, ua)
				}
			}
		}
	}
	return out
}

func collectCallToolNames(call *aipapi.Call) []string {
	out := make([]string, 0, len(call.Tools))
	for _, t := range call.Tools {
		if name := strings.TrimSpace(t.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func filterHarnessMessages(msgs []aipapi.Message, isHarness func(compatText) bool) ([]aipapi.Message, error) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	out := make([]aipapi.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == aipapi.RoleSystem {
			text, err := readCompatText([]aipapi.Message{m})
			if err != nil {
				return nil, err
			}
			if isHarness(text) {
				continue
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func appendBridgeInstructions(call *aipapi.Call, instructions compatText, marker, block string) {
	if instructions.exact[marker] {
		return
	}
	if !instructions.nonBlank {
		call.Instructions = []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart(codexDefaultInstruction + "\n\n" + block)},
		}}
		return
	}
	call.Instructions = append(call.Instructions, aipapi.Message{
		Role:  aipapi.RoleSystem,
		Parts: []aipapi.Part{aipapi.TextPart("\n\n" + block)},
	})
}

func criticalInstruction(agentName string) string {
	return "CRITICAL INSTRUCTION:\n" +
		"(a) NEVER run cat inside a bash command to create a file or append to an " +
		"existing file. Use respective tools provided by the " + agentName + " agent instead.\n" +
		"(b) DO NOT use bash commands like ls for listing, cat for viewing, grep for " +
		"string matching. Use respective tools provided by the " + agentName + " agent instead."
}

func applyIgnoreUnsupportedGenParams(call *aipapi.Call) {
	if call.Extensions == nil {
		call.Extensions = map[string]jsoncodec.RawMessage{}
	}
	if _, ok := call.Extensions[CodexIgnoreUnsupportedGenParamsExt]; ok {
		return
	}
	call.Extensions[CodexIgnoreUnsupportedGenParamsExt] = jsoncodec.RawMessage("true")
}

// IgnoresClampViaCodexUnsupportedGenParams returns true when the codex-client-compat
// extension requests dropping unsupported generation parameters including max output.
// Backend adapters install it as execbackend.Backend.IgnoresAuthorityMaxOutputTokensClamp,
// which core invokes through its provider-neutral callback seam.
func IgnoresClampViaCodexUnsupportedGenParams(call aipapi.Call) bool {
	raw, ok := call.Extensions[CodexIgnoreUnsupportedGenParamsExt]
	if !ok {
		return false
	}
	var ignore bool
	if err := jsoncodec.Unmarshal(raw, &ignore); err != nil {
		return false
	}
	return ignore
}
