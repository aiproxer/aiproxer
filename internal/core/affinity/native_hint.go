package affinity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf8"
)

const ScopeNativeSession Scope = "native_session"

const MaxNativeHintBytes = 256

type NativeHint struct {
	source string
	value  string
}

func NewNativeHint(source, value string) NativeHint {
	if len(value) > MaxNativeHintBytes || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return NativeHint{}
	}
	value = strings.TrimSpace(value)
	if source == "" || value == "" {
		return NativeHint{}
	}
	return NativeHint{source: source, value: value}
}

func (h NativeHint) Valid() bool { return h.value != "" }

type nativeHintContextKey struct{}

func WithNativeHint(ctx context.Context, hint NativeHint) context.Context {
	return context.WithValue(ctx, nativeHintContextKey{}, hint)
}

func TakeNativeHint(ctx context.Context) (context.Context, NativeHint) {
	if ctx == nil {
		return ctx, NativeHint{}
	}
	hint, ok := ctx.Value(nativeHintContextKey{}).(NativeHint)
	if !ok || !hint.Valid() {
		return ctx, NativeHint{}
	}
	return WithNativeHint(ctx, NativeHint{}), hint
}

type NativeHintKey [32]byte

func NewNativeHintKey() NativeHintKey {
	var key NativeHintKey
	_, _ = rand.Read(key[:])
	return key
}

func (k NativeHintKey) Group(hint NativeHint, tenant, issuer, principal string, tenantKnown bool) string {
	if k == (NativeHintKey{}) || !hint.Valid() || principal == "" {
		return ""
	}
	message := []byte("aip.affinity.native-session.v1")
	if tenantKnown {
		message = append(message, 1)
	} else {
		message = append(message, 0)
	}
	for _, value := range []string{tenant, issuer, principal, hint.source, hint.value} {
		message = binary.AppendUvarint(message, uint64(len(value)))
		message = append(message, value...)
	}
	mac := hmac.New(sha256.New, k[:])
	_, _ = mac.Write(message)
	return "nsg_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
