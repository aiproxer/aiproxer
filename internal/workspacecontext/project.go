package workspacecontext

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	// maxProjectLabelBytes bounds one raw project candidate (design §3).
	maxProjectLabelBytes = 4096

	// environmentContextPrefix opens a Codex environment context block.
	environmentContextPrefix = "<environment_context>"
)

// workspaceExtensionKeys is the canonical workspace hint priority. The order
// is the same as sessionwire.existingWorkspaceExtensionKeys and
// connector-support/acp/workspace.go.
var workspaceExtensionKeys = []string{"project_dir", "workspace_path", "cwd", "project"}

// claudeCWDPrefix is the working-directory line of Claude Code's bare-mode
// system context: "CWD: <absolute path>".
const claudeCWDPrefix = "CWD:"

// instructionPrefix is one recognized working-directory line prefix.
type instructionPrefix struct {
	prefix string
	// absolute requires absolute-path syntax before the value is accepted.
	absolute bool
	// bulleted allows one leading list bullet inside a Claude environment
	// block's fact run.
	bulleted bool
}

// instructionPrefixes are the working-directory line prefixes. The first two
// are the design §3 sources; claudeCWDPrefix adds the bare-mode Claude Code
// context observed in native traffic. A CWD value must be absolute because the
// line is machine-generated for a process working directory, so prose such as
// "CWD: unknown" never names a project. Only the two environment facts may be
// bulleted, and only inside the anchored block that writes them that way; a
// bulleted "CWD:" line is not a shape any harness was observed to send.
var instructionPrefixes = []instructionPrefix{
	{prefix: "Working directory:", bulleted: true},
	{prefix: "Primary working directory:", bulleted: true},
	{prefix: claudeCWDPrefix, absolute: true},
}

// claudeEnvironmentAnchor opens the environment preamble that Claude Code
// 2.1.322 sends in its default (non-bare) mode. It renders each environment
// fact as a Markdown list item (" - Primary working directory: …"), so the
// bullet is presentation of the preamble, not a general line form. Only a
// text part that begins with this exact anchor may have one bullet ignored;
// arbitrary prose that happens to contain the same words stays prose. The
// anchor mirrors the Codex environment-context rule for the same reason:
// rendered transcripts are frequently embedded in a request and must not be
// mistaken for the live environment.
const claudeEnvironmentAnchor = "# Environment\nYou have been invoked in the following environment:"

// listBulletPrefix is the one Markdown bullet marker the anchored Claude
// environment block puts in front of every fact.
const listBulletPrefix = "- "

// claudeEnvironmentFacts returns the text following the lead line of the
// start-anchored Claude environment block, and reports whether the
// part is such a block. The anchor must end its own line: only spaces or tabs
// may follow the lead line's colon, then exactly one line break starts the fact
// run. The scanner stops at the first blank line, so a blank line directly after the
// lead line means the block has no facts — a transcript below it is prose, and
// a bulleted line there never names a project.
func claudeEnvironmentFacts(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	first, rest, newline := strings.Cut(trimmed, "\n")
	anchorFirst, anchorRest, _ := strings.Cut(claudeEnvironmentAnchor, "\n")
	if !newline || strings.TrimSuffix(first, "\r") != anchorFirst {
		return "", false
	}
	lead, after, newline := strings.Cut(rest, "\n")
	if !newline || strings.TrimRight(strings.TrimSuffix(lead, "\r"), " \t") != anchorRest {
		return "", false
	}
	return after, true
}

// Derive identifies a request workspace from its structured harness context.
func Derive(call *aipapi.Call) (path string, ok bool, err error) {
	if call == nil {
		return "", false, nil
	}
	if path, ok = projectFromExtensions(call.Extensions); ok {
		return path, true, nil
	}
	return Infer(call)
}

// Infer reads harness context without interpreting explicit workspace hints.
func Infer(call *aipapi.Call) (string, bool, error) {
	if call == nil {
		return "", false, nil
	}
	if path, ok, err := projectFromInstructions(call); ok || err != nil {
		return path, ok, err
	}
	return projectFromEnvironmentContext(call)
}

// projectFromExtensions scans the canonical workspace hint keys in priority
// order. Keys that are absent, empty, non-string or unusable are skipped so
// that the next candidate, and finally the next source, is tried.
func projectFromExtensions(ext map[string]jsoncodec.RawMessage) (string, bool) {
	for _, key := range workspaceExtensionKeys {
		raw, ok := ext[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var value string
		if err := jsoncodec.Unmarshal(raw, &value); err != nil {
			continue
		}
		if strings.TrimSpace(value) == "" {
			continue
		}
		if label, ok := normalizeLabel(value); ok {
			return label, true
		}
	}
	return "", false
}

// projectFromInstructions scans the instruction line sources in order:
// call.Instructions, then system/developer messages, then system/developer
// message items.
func projectFromInstructions(call *aipapi.Call) (string, bool, error) {
	for _, message := range call.Instructions {
		if label, ok, err := instructionLabelFromMessage(message); ok || err != nil {
			return label, ok, err
		}
	}
	for _, message := range call.Messages {
		if !isInstructionRole(message.Role) {
			continue
		}
		if label, ok, err := instructionLabelFromMessage(message); ok || err != nil {
			return label, ok, err
		}
	}
	for _, item := range call.Items {
		if item.Kind != aipapi.ItemKindMessage || !isInstructionRole(item.Role) {
			continue
		}
		if label, ok, err := instructionLabelFromContent(item.Content); ok || err != nil {
			return label, ok, err
		}
	}
	return "", false, nil
}

// isInstructionRole reports whether a role may supply a working-directory line.
func isInstructionRole(role aipapi.Role) bool {
	return role == aipapi.RoleSystem || role == aipapi.RoleDeveloper
}

// instructionLabelFromMessage scans one message's text parts.
func instructionLabelFromMessage(message aipapi.Message) (string, bool, error) {
	for _, part := range message.Parts {
		if part.Kind != aipapi.PartText {
			continue
		}
		if label, ok, err := labelFromPart(part.Text, part.TextBlob, instructionLabelFromText); ok || err != nil {
			return label, ok, err
		}
	}
	return "", false, nil
}

// instructionLabelFromContent scans one message item's text content parts.
func instructionLabelFromContent(content []aipapi.ContentPart) (string, bool, error) {
	for _, part := range content {
		if part.Kind != aipapi.ContentPartText {
			continue
		}
		if label, ok, err := labelFromPart(part.Text, part.TextBlob, instructionLabelFromText); ok || err != nil {
			return label, ok, err
		}
	}
	return "", false, nil
}

// labelFromPart uses the spill reader's borrowed view during synchronous
// scanning. Other sources use the canonical text-size-bounded buffered fallback.
func labelFromPart(text string, blob *aipapi.ContentBlob, parse func(string) (string, bool)) (label string, ok bool, err error) {
	if blob == nil {
		label, ok = parse(text)
		return label, ok, nil
	}
	err = blobread.WithText(blob, aipapi.MaxPartTextBytes, func(view string, _ []byte) error {
		label, ok = parse(view)
		label = strings.Clone(label)
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return label, ok, nil
}

// instructionLabelFromText scans one text part line by line and returns the
// first usable value after a working-directory prefix. A leading list bullet
// is ignored only inside the fact run of a start-anchored Claude environment
// block, which renders its environment facts as list items. Everywhere else the
// line must start with the prefix itself, so unanchored bulleted prose — which
// any client or model can write — never names a project.
func instructionLabelFromText(text string) (string, bool) {
	if facts, anchored := claudeEnvironmentFacts(text); anchored {
		if label, ok := scanInstructionLines(facts, true); ok {
			return label, true
		}
	}
	if path, ok := scanInstructionLines(text, false); ok {
		return path, true
	}
	return trailingCWD(text)
}

func trailingCWD(text string) (string, bool) {
	text = strings.TrimSpace(text)
	body, ok := cutLineOpening(text, "<cwd>", true)
	if !ok {
		return "", false
	}
	if _, duplicate := cutLineOpening(body, "<cwd>", false); duplicate {
		return "", false
	}
	path, suffix, ok := strings.Cut(body, "\n</cwd>")
	if !ok {
		return "", false
	}
	// Pi appends its workspace block after the built-in prompt, but system
	// extensions can append their own sections afterwards.
	remaining := strings.TrimSpace(suffix)
	if remaining != "" && !startsLineOpening(remaining, "<agent_memory>") && !startsLineOpening(remaining, "<mcp_servers>") {
		return "", false
	}
	path = strings.TrimSpace(path)
	if !isAbsolutePathSyntax(path) {
		return "", false
	}
	return normalizeLabel(path)
}

// cutLineOpening finds the same whole opening line under LF and CRLF.
func cutLineOpening(text, tag string, includeStart bool) (string, bool) {
	if includeStart && startsLineOpening(text, tag) {
		_, after, _ := strings.Cut(text, "\n")
		return after, true
	}
	needle := "\n" + tag
	for {
		_, rest, ok := strings.Cut(text, needle)
		if !ok {
			return "", false
		}
		if strings.HasPrefix(rest, "\n") {
			return rest[1:], true
		}
		if strings.HasPrefix(rest, "\r\n") {
			return rest[2:], true
		}
		text = rest
	}
}

func startsLineOpening(text, tag string) bool {
	rest, ok := strings.CutPrefix(text, tag)
	return ok && (strings.HasPrefix(rest, "\n") || strings.HasPrefix(rest, "\r\n"))
}

// scanInstructionLines scans one line set for a working-directory prefix,
// optionally accepting the one list bullet that the Claude environment block
// renders its facts with. The plain, unbulleted form is always accepted, so the
// pre-existing design §3 rule is unchanged everywhere.
func scanInstructionLines(text string, allowBullet bool) (string, bool) {
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if allowBullet && trimmed == "" {
			break
		}
		for _, candidate := range instructionPrefixes {
			value, matched := cutInstructionPrefix(trimmed, candidate.prefix)
			if !matched && allowBullet && candidate.bulleted {
				value, matched = cutBulletedPrefix(trimmed, candidate.prefix)
			}
			if !matched {
				continue
			}
			if candidate.absolute && !isAbsolutePathSyntax(value) {
				continue
			}
			if label, ok := normalizeLabel(value); ok {
				return label, true
			}
		}
	}
	return "", false
}

// cutInstructionPrefix returns the value after the prefix when the trimmed line
// starts with it.
func cutInstructionPrefix(trimmed, prefix string) (string, bool) {
	if !strings.HasPrefix(trimmed, prefix) {
		return "", false
	}
	return strings.TrimSpace(trimmed[len(prefix):]), true
}

// cutBulletedPrefix returns the value after the prefix when the trimmed line is
// exactly one list bullet followed by it. A double bullet, or a bullet before
// an unrelated word, does not match.
func cutBulletedPrefix(trimmed, prefix string) (string, bool) {
	if !strings.HasPrefix(trimmed, listBulletPrefix) {
		return "", false
	}
	return cutInstructionPrefix(strings.TrimSpace(trimmed[len(listBulletPrefix):]), prefix)
}

// isAbsolutePathSyntax accepts POSIX rooted paths, rooted drive paths and UNC
// paths with a server and share. It is the syntax rule the explicit workspace
// header uses; it performs no filesystem access or resolution.
func isAbsolutePathSyntax(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "/") {
		return true
	}
	if len(p) >= 3 {
		c := p[0]
		if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
			return true
		}
	}
	if !strings.HasPrefix(p, `\\`) {
		return false
	}
	rest := p[2:]
	if rest == "" || rest[0] == '\\' {
		return false
	}
	_, share, ok := strings.Cut(rest, `\`)
	return ok && share != "" && share[0] != '\\'
}

// projectFromEnvironmentContext scans user-role text parts: messages first,
// then user message items. Only a part whose trimmed text starts with the
// Codex environment-context tag is considered, so rendered transcripts that
// merely embed the tag are not mistaken for a live environment block.
func projectFromEnvironmentContext(call *aipapi.Call) (string, bool, error) {
	for _, message := range call.Messages {
		if message.Role != aipapi.RoleUser {
			continue
		}
		for _, part := range message.Parts {
			if part.Kind != aipapi.PartText {
				continue
			}
			if label, ok, err := labelFromPart(part.Text, part.TextBlob, environmentContextLabel); ok || err != nil {
				return label, ok, err
			}
		}
	}
	for _, item := range call.Items {
		if item.Kind != aipapi.ItemKindMessage || item.Role != aipapi.RoleUser {
			continue
		}
		for _, part := range item.Content {
			if part.Kind != aipapi.ContentPartText {
				continue
			}
			if label, ok, err := labelFromPart(part.Text, part.TextBlob, environmentContextLabel); ok || err != nil {
				return label, ok, err
			}
		}
	}
	return "", false, nil
}

// environmentContextLabel extracts the first <cwd>…</cwd> value inside a
// start-anchored environment context block.
func environmentContextLabel(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, environmentContextPrefix) {
		return "", false
	}
	_, rest, ok := strings.Cut(trimmed, "<cwd>")
	if !ok {
		return "", false
	}
	before, _, ok := strings.Cut(rest, "</cwd>")
	if !ok {
		return "", false
	}
	return normalizeLabel(strings.TrimSpace(before))
}

// normalizeLabel validates and normalizes one candidate label per design §3.
// It reports false when the candidate is unusable, so the caller tries the
// next candidate or source.
func normalizeLabel(raw string) (string, bool) {
	if len(raw) > maxProjectLabelBytes {
		return "", false
	}
	if !utf8.ValidString(raw) {
		return "", false
	}
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", false
	}
	label := strings.TrimSpace(raw)
	if label == "" {
		return "", false
	}
	return label, true
}
