package service

import (
	"context"
	"encoding/json"
	"testing"
)

func TestConfig_UnattendedByDefaultWithExplicitOptOut(t *testing.T) {
	t.Parallel()
	params := json.RawMessage(`{"options":[{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}`)
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"base_url: http://127.0.0.1:1\n", "yes"},
		{"base_url: http://127.0.0.1:1\nauto_accept: false\n", "no"},
	} {
		cfg, err := ParseConfigYAML([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		got, err := permissionHandler{autoAccept: cfg.AutoAccept}.HandleServerRequest(context.Background(), "session/request_permission", nil, params)
		if err != nil {
			t.Fatal(err)
		}
		outcome, _ := got.(map[string]any)["outcome"].(map[string]any)
		if outcome["optionId"] != tc.want {
			t.Errorf("config %q: outcome = %v, want option %q", tc.raw, got, tc.want)
		}
	}
}
