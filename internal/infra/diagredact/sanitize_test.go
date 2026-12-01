package diagredact_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/infra/diagredact"
	"github.com/aiproxer/aiproxer/internal/testkit/credentialfixture"
)

func TestSanitize_RedactsRecognizedCredentialsBeforeTruncate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		bad  []string
	}{
		{name: "sk-or", in: "upstream rejected sk-or-v1-abcDEF1234567890xyz", bad: []string{"sk-or-v1-abcDEF1234567890xyz"}},
		{name: "sk-ant", in: "err sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUV", bad: []string{"sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUV"}},
		{name: "sk-live", in: "key sk-live-secret-value-here-123456", bad: []string{"sk-live-secret-value-here-123456"}},
		{name: "akia", in: "aws AKIAIOSFODNN7EXAMPLE", bad: []string{"AKIAIOSFODNN7EXAMPLE"}},
		{name: "asia", in: "tmp ASIAY34FZKBOKMUT86SW", bad: []string{"ASIAY34FZKBOKMUT86SW"}},
		{name: "bearer", in: "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc", bad: []string{"Bearer eyJhbGciOiJIUzI1NiJ9", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc"}},
		{name: "jwt", in: "jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.signaturepart", bad: []string{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.signaturepart"}},
		{name: "pem", in: "-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----", bad: []string{"BEGIN PRIVATE KEY", "MIIE"}},
		{name: "api_key_eq", in: "failed api_key=super-secret-value-99", bad: []string{"super-secret-value-99"}},
		{name: "password_eq", in: "login password: hunter2secret", bad: []string{"hunter2secret"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := diagredact.Sanitize(tc.in, 256)
			if !strings.Contains(out, diagredact.Marker) {
				t.Fatalf("expected %q in %q", diagredact.Marker, out)
			}
			for _, b := range tc.bad {
				if strings.Contains(out, b) {
					t.Fatalf("leaked %q via %q", b, out)
				}
			}
		})
	}
}

func TestSanitize_RedactsGitHubTokensAcrossTruncationBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range credentialfixture.GitHub() {
		t.Run(tc.Name, func(t *testing.T) {
			const prefix = "denied "
			want := prefix + diagredact.Marker
			if got := diagredact.Sanitize(prefix+tc.Value+" more detail", len(want)); got != want {
				t.Fatal("diagnostic did not redact before truncation")
			}
		})
	}
}

func TestSanitize_RedactsWholeBearerContainingBareKey(t *testing.T) {
	t.Parallel()

	in := "denied Bearer opaquesk-" + "abcdefghijklmnopqrstuvwx" + ".opaque-tail== from upstream"
	if got, want := diagredact.Sanitize(in, 256), "denied "+diagredact.Marker+" from upstream"; got != want {
		t.Fatal("diagnostic failed to replace the entire Bearer value and preserve surrounding text")
	}
}

func TestSanitize_KeepsOrdinaryGitHubText(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"ghostwriter repo https://github.com/example/repo",
		"token family ghp_ prefix only",
	} {
		if out := diagredact.Sanitize(in, 256); out != in {
			t.Fatalf("ordinary GitHub text changed: %q -> %q", in, out)
		}
	}
}

func TestSanitize_LongPaddingPastMaxStillRedacts(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x", 300)
	secret := "sk-or-v1-SHOULD-NOT-SURVIVE-TRUNCATE-BOUNDARY"
	in := pad + secret
	out := diagredact.Sanitize(in, 256)
	if len(out) > 256 {
		t.Fatalf("len=%d", len(out))
	}
	if strings.Contains(out, "SHOULD-NOT-SURVIVE") || strings.Contains(out, "sk-or-v1-") || strings.Contains(out, secret) {
		t.Fatalf("secret survived truncate: %q", out)
	}
}

func TestSanitize_PreservesOrdinaryText(t *testing.T) {
	t.Parallel()
	in := "ask-me about secretary skills and desk-top"
	out := diagredact.Sanitize(in, 256)
	if out != in {
		t.Fatalf("corrupted ordinary text: %q -> %q", in, out)
	}
}

func TestSanitize_StripsControlAndLogInjection(t *testing.T) {
	t.Parallel()
	in := "ok\x00\x1b[31mALERT\x07\nnext"
	out := diagredact.Sanitize(in, 256)
	if strings.ContainsRune(out, 0) || strings.Contains(out, "\x1b") || strings.ContainsRune(out, '\x07') {
		t.Fatalf("control chars remain: %q", out)
	}
	if !utf8.ValidString(out) {
		t.Fatal("invalid utf8")
	}
}
