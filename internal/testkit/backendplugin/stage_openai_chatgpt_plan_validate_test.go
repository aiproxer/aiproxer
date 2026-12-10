package backendplugin

import "testing"

func TestValidateLoopbackReferenceBaseURL(t *testing.T) {
	t.Parallel()
	valid := []string{
		"http://127.0.0.1:43117",
		"https://127.0.0.1:43117",
		"http://[::1]:43117",
		"http://127.0.0.1:43117/",
	}
	for _, raw := range valid {
		if got, err := validateLoopbackReferenceBaseURL(raw); err != nil || got != raw {
			t.Errorf("validateLoopbackReferenceBaseURL(%q) = %q, %v; want the trimmed origin and no error", raw, got, err)
		}
	}
	invalid := []string{
		"",
		"   ",
		"https://api.openai.com",
		"http://localhost:43117",
		"http://10.0.0.1:43117",
		"http://127.0.0.1:43117/v1/responses",
		"http://127.0.0.1:43117?query=1",
		"http://user@127.0.0.1:43117",
		"ftp://127.0.0.1:43117",
		"127.0.0.1:43117",
		"http://127.0.0.1:43117 -X main.referenceBaseURL=http://127.0.0.1:9",
	}
	for _, raw := range invalid {
		if got, err := validateLoopbackReferenceBaseURL(raw); err == nil {
			t.Errorf("validateLoopbackReferenceBaseURL(%q) = %q, nil; want a rejection", raw, got)
		}
	}
}
