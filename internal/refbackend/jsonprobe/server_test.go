package jsonprobe

import "testing"

func TestHasJSONKeyChecksObjectProperties(t *testing.T) {
	t.Parallel()
	if !HasJSONKey([]byte(`{"nested":{"tools":[]}}`), "tools") {
		t.Fatal("expected nested tools key")
	}
	if HasJSONKey([]byte(`{"prompt":"tools"}`), "tools") {
		t.Fatal("text content must not match request control")
	}
	if HasJSONKey([]byte(`{"tools":`), "tools") {
		t.Fatal("malformed JSON must not activate a scripted response")
	}
}
