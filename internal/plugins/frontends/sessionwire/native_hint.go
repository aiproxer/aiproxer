package sessionwire

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func PromptCacheKeyHint(ctx context.Context, body []byte) affinity.NativeHint {
	key := nativeHintString(ctx, body, "prompt_cache_key")
	return affinity.NewNativeHint("prompt_cache_key", key)
}

func CodexSessionHint(header http.Header, names aipsdk.HTTPHeaders) affinity.NativeHint {
	const name = "session_id"
	names = names.OrDefault()
	for _, group := range [][]string{names.SessionID, names.ResumeToken, names.ALegID, names.SessionHint, names.APIKey} {
		for _, configured := range group {
			if strings.EqualFold(configured, name) {
				return affinity.NativeHint{}
			}
		}
	}
	values := header.Values(name)
	if len(values) != 1 || strings.Contains(values[0], ",") {
		return affinity.NativeHint{}
	}
	return affinity.NewNativeHint("codex_session_id", values[0])
}

func ClaudeSessionHint(ctx context.Context, body []byte) affinity.NativeHint {
	metadata := nativeHintField(ctx, body, "metadata", 4096)
	user := nativeHintString(ctx, metadata, "user_id")
	if len(user) > affinity.MaxNativeHintBytes {
		return affinity.NativeHint{}
	}
	session := claudeSessionUUID(ctx, user)
	if !validSessionUUID(session) {
		return affinity.NativeHint{}
	}
	return affinity.NewNativeHint("claude_metadata_session", strings.ToLower(session))
}

func claudeSessionUUID(ctx context.Context, user string) string {
	if strings.HasPrefix(user, "{") {
		body := []byte(user)
		if nativeHintString(ctx, body, "device_id") == "" || nativeHintField(ctx, body, "account_uuid", affinity.MaxNativeHintBytes) == nil {
			return ""
		}
		return nativeHintString(ctx, body, "session_id")
	}
	name, session, ok := strings.Cut(user, "_session_")
	if !ok || !strings.HasPrefix(name, "user_") || !strings.Contains(name, "_account_") {
		return ""
	}
	return session
}

func validSessionUUID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	raw := strings.ReplaceAll(id, "-", "")
	if len(raw) != 32 {
		return false
	}
	var decoded [16]byte
	_, err := hex.Decode(decoded[:], []byte(raw))
	return err == nil && decoded != [16]byte{}
}

func nativeHintString(ctx context.Context, body []byte, key string) string {
	var result string
	raw := nativeHintField(ctx, body, key, 6*affinity.MaxNativeHintBytes+2)
	if err := jsoncodec.Unmarshal(raw, &result); err != nil {
		return ""
	}
	return result
}

func nativeHintField(ctx context.Context, body []byte, key string, maxBytes int64) []byte {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return nil
	}
	tracker := jsonshape.NewTopLevelSpanTracker(key)
	matches := 0
	handler := jsonshape.EventHandlerFunc(func(event jsonshape.Event) error {
		if event.TopLevel && event.Type == jsonshape.EventKey && strings.EqualFold(event.Key, key) {
			matches++
		}
		return tracker.OnEvent(event)
	})
	limits := jsonshape.RequestEnvelopeLimits()
	limits.MaxBytes = int64(len(body))
	scanner := jsonshape.NewScanner(ctx, limits, jsonshape.WithEventHandler(handler))
	if err := scanner.Feed(body); err != nil {
		return nil
	}
	if _, err := scanner.Finish(); err != nil || matches != 1 {
		return nil
	}
	span, ok := tracker.Span(key)
	if !ok || span.Length > maxBytes {
		return nil
	}
	return body[span.Offset : span.Offset+span.Length]
}
