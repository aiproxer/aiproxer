package bedrock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const (
	testSignerAccessKey = "AKIDEXAMPLE"
	testSignerSecret    = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
)

// TestNativeSignerSignsExactlyWhatTheTransportSends proves the signed request
// survives the wire: the receiver verifies the signature over the bytes it
// actually read, so a signer that hashes a body the transport then changes
// would fail here.
func TestNativeSignerSignsExactlyWhatTheTransportSends(t *testing.T) {
	t.Parallel()
	var received *http.Request
	var receivedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		received, receivedBody = r, body
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	payload := []byte(`{"jobName":"exact","clientRequestToken":"token"}`)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/model-invocation-job", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if err := sign(t.Context(), req, SigV4Service, "us-east-1"); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if req.GetBody == nil {
		t.Fatal("signer left no replayable body")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if len(receivedBody) != len(payload) || string(receivedBody) != string(payload) {
		t.Fatalf("transport sent a body the signature does not cover: %q", receivedBody)
	}
	if err := verifyWithSDK(t, received, receivedBody, testSignerSecret, "us-east-1"); err != nil {
		t.Fatalf("the receiver refused our signature: %v", err)
	}
}

// TestNativeSignerSignsAnEmptyBodyGet proves a GET without a body signs the
// empty-payload hash AWS requires rather than an absent hash.
func TestNativeSignerSignsAnEmptyBodyGet(t *testing.T) {
	t.Parallel()
	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	req := httptest.NewRequest(http.MethodGet, "https://bedrock.us-east-1.amazonaws.com/model-invocation-job/abc", nil)
	if err := sign(t.Context(), req, SigV4Service, "us-east-1"); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if got := req.Header.Get("Authorization"); !strings.Contains(got, "Credential="+testSignerAccessKey) {
		t.Fatalf("authorization = %q", got)
	}
	if err := verifyWithSDK(t, req, nil, testSignerSecret, "us-east-1"); err != nil {
		t.Fatalf("the receiver refused the empty-body signature: %v", err)
	}
}

// TestNativeSignerHonoursTheRequestedRegion proves the caller's region decides
// the credential scope, not the backend's configured default.
func TestNativeSignerHonoursTheRequestedRegion(t *testing.T) {
	t.Parallel()
	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	req := httptest.NewRequest(http.MethodGet, "https://bedrock.eu-west-1.amazonaws.com/", nil)
	if err := sign(t.Context(), req, SigV4Service, "eu-west-1"); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := verifyWithSDK(t, req, nil, testSignerSecret, "eu-west-1"); err != nil {
		t.Fatalf("region scope was not the caller's: %v", err)
	}
	if err := verifyWithSDK(t, req, nil, testSignerSecret, "us-east-1"); err == nil {
		t.Fatal("the signature also verified for the backend default region")
	}
}

// TestNativeSignerRefusesOversizedAndUnreadableBodies proves the signing bound
// is enforced rather than skipped: a body too large to hash is refused before
// any request is sent.
func TestNativeSignerRefusesOversizedAndUnreadableBodies(t *testing.T) {
	t.Parallel()
	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	huge := io.NopCloser(io.LimitReader(&endlessReader{}, maxSignedBodyBytes+1024))
	req := httptest.NewRequest(http.MethodPost, "https://bedrock.us-east-1.amazonaws.com/model-invocation-job", huge)
	if err := sign(t.Context(), req, SigV4Service, "us-east-1"); err == nil {
		t.Fatal("an oversized body was signed")
	}

	broken := io.NopCloser(errReader{})
	req = httptest.NewRequest(http.MethodPost, "https://bedrock.us-east-1.amazonaws.com/model-invocation-job", broken)
	if err := sign(t.Context(), req, SigV4Service, "us-east-1"); err == nil {
		t.Fatal("an unreadable body was signed")
	}
}

// TestNativeSignerRefusesACancelledCall proves a cancelled context signs
// nothing, so a request the caller already abandoned never reaches the wire
// with a fresh signature.
func TestNativeSignerRefusesACancelledCall(t *testing.T) {
	t.Parallel()
	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "https://bedrock.us-east-1.amazonaws.com/", nil)
	if err := sign(ctx, req, SigV4Service, "us-east-1"); err == nil {
		t.Fatal("a cancelled call was signed")
	}
}

// TestStaticPairIsTheOnlyProvenSignerIdentity proves a backend without a
// complete static pair publishes no signer. The AWS default chain is an
// identity this proxy cannot prove it owns, so signing with it would hide an
// unverified delegation.
func TestStaticPairIsTheOnlyProvenSignerIdentity(t *testing.T) {
	t.Parallel()
	for _, cfg := range []Config{
		{Region: "us-east-1"},
		{Region: "us-east-1", AccessKeyID: testSignerAccessKey},
		{Region: "us-east-1", SecretAccessKey: testSignerSecret},
		{Region: "us-east-1", AccessKeyID: "  ", SecretAccessKey: testSignerSecret},
	} {
		if fn, region, ok := newNativeSigner(cfg); ok || fn != nil || region != "" {
			t.Fatalf("cfg %+v published a signer without a complete static pair", cfg)
		}
	}
}

// TestControlPlaneOriginFollowsTheBackend proves the origin the client must
// address is the configured endpoint when present, else the regional Bedrock
// endpoint of the backend's own region.
func TestControlPlaneOriginFollowsTheBackend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ region, base, want string }{
		{"us-east-1", "", "https://bedrock.us-east-1.amazonaws.com"},
		{"", "", "https://bedrock.us-east-1.amazonaws.com"},
		{"eu-west-1", "", "https://bedrock.eu-west-1.amazonaws.com"},
		{"eu-west-1", "http://127.0.0.1:9000", "http://127.0.0.1:9000"},
		{"us-east-1", "  https://sim.example.com  ", "https://sim.example.com"},
	} {
		if got := ControlPlaneOriginFor(tc.region, tc.base); got != tc.want {
			t.Fatalf("origin(%q,%q) = %q, want %q", tc.region, tc.base, got, tc.want)
		}
	}
}

// TestNativeCredentialRefChangesWithTheCredentialWithoutDisclosingIt proves
// the recorded binding identity retires when the key, region, or origin
// changes, and that the reference itself carries no secret material.
func TestNativeCredentialRefChangesWithTheCredentialWithoutDisclosingIt(t *testing.T) {
	t.Parallel()
	base := Config{Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret}
	if ref := NativeCredentialRef(base); ref == "" {
		t.Fatal("a complete static pair published no credential reference")
	}
	ref := NativeCredentialRef(base)
	if strings.Contains(ref, testSignerSecret) || strings.Contains(ref, testSignerAccessKey) ||
		strings.Contains(ref, testSignerSecret[:8]) {
		t.Fatalf("credential reference discloses key material: %q", ref)
	}
	for name, changed := range map[string]Config{
		"secret rotated": {Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: "rotatedSecret"},
		"key rotated":    {Region: "us-east-1", AccessKeyID: "AKIDROTATED", SecretAccessKey: testSignerSecret},
		"region moved":   {Region: "eu-west-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret},
		"origin moved":   {Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret, BaseEndpoint: "https://sim.example.com"},
	} {
		if other := NativeCredentialRef(changed); other == ref {
			t.Fatalf("%s did not retire the credential reference", name)
		}
	}
	for _, cfg := range []Config{
		{Region: "us-east-1"},
		{Region: "us-east-1", AccessKeyID: testSignerAccessKey},
		{Region: "us-east-1", SecretAccessKey: testSignerSecret},
	} {
		if NativeCredentialRef(cfg) != "" {
			t.Fatalf("cfg %+v published a reference without a complete static pair", cfg)
		}
	}
}

// TestAllowsControlPlaneOperationIsBounded proves the cloud binding can reach
// only the four native operations, and that an identifier cannot become a path
// the operator never allowed.
func TestAllowsControlPlaneOperationIsBounded(t *testing.T) {
	t.Parallel()
	const label = "arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Amodel-invocation-job%2FAbCdEfGhIjKl"
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, ControlPlaneJobsPath, true},
		{http.MethodGet, ControlPlaneJobsPath, false},
		{http.MethodGet, ControlPlaneJobsListPath, true},
		{http.MethodPost, ControlPlaneJobsListPath, false},
		{http.MethodGet, ControlPlaneJobsPath + "/" + label, true},
		{http.MethodPost, ControlPlaneJobsPath + "/" + label + ControlPlaneStopSuffix, true},
		{http.MethodGet, ControlPlaneJobsPath + "/" + label + ControlPlaneStopSuffix, false},
		{http.MethodDelete, ControlPlaneJobsPath + "/" + label, false},
		// The allowlist is the last line of defence, so it refuses traversal on
		// its own even though the transport also rejects it.
		{http.MethodGet, ControlPlaneJobsPath + "/..", false},
		{http.MethodGet, ControlPlaneJobsPath + "/%2e%2e", false},
		{http.MethodGet, ControlPlaneJobsPath + "/x%2F..%2Fadmin", false},
		// A decoded separator is allowed only when every child is a real
		// segment, which is what an ARN's own slashes are.
		{http.MethodGet, ControlPlaneJobsPath + "/x%2Fchild", true},
		{http.MethodGet, ControlPlaneJobsPath + "/x%2F", false},
		{http.MethodGet, ControlPlaneJobsPath + "/", false},
		{http.MethodPost, "model-customization-job", false},
		{http.MethodGet, ControlPlaneJobsListPath + "/extra", false},
	} {
		if got := AllowsControlPlaneOperation(tc.method, tc.path); got != tc.want {
			t.Fatalf("%s %s = %t, want %t", tc.method, tc.path, got, tc.want)
		}
	}
}

func mustSigner(t *testing.T, cfg Config, at time.Time) func(context.Context, *http.Request, string, string) error {
	t.Helper()
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		t.Fatal("mustSigner needs a complete static pair")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	// Build the signer directly with a pinned clock: production reads the wall
	// clock through the same field, and a signature comparison needs both
	// sides to sign the same instant.
	s := &nativeSigner{
		credentials: aws.Credentials{
			AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey, SessionToken: cfg.SessionToken,
		},
		region:   region,
		now:      func() time.Time { return at },
		signer:   v4.NewSigner(),
		s3Signer: v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }),
	}
	return s.sign
}

// verifyWithSDK recomputes the canonical request the way an AWS receiver does,
// using the official SDK signer over a clone so the assertion never mutates the
// request under test.
func verifyWithSDK(t *testing.T, req *http.Request, body []byte, secret, region string) error {
	t.Helper()
	if req == nil {
		t.Fatal("no request captured")
	}
	clone := req.Clone(req.Context())
	clone.Body = io.NopCloser(bytes.NewReader(body))
	clone.Host = req.Host
	clone.URL.Host = req.URL.Host
	if clone.URL.Host == "" {
		clone.URL.Host = req.Host
	}
	clone.Header.Del("Authorization")
	clone.Header.Del("X-Amz-Date")
	// A real receiver signs only the headers the sender signed, so the ones the
	// Go transport adds on its own must be removed here as well: they are not
	// part of the sender's canonical headers and would change the result.
	clone.Header.Del("Accept-Encoding")
	clone.Header.Del("User-Agent")
	clone.Header.Del("Content-Length")

	hash := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(hash[:])
	if len(body) == 0 {
		payloadHash = emptyPayloadHash
	}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.LogSigning = false })
	if err := signer.SignHTTP(t.Context(), aws.Credentials{
		AccessKeyID: testSignerAccessKey, SecretAccessKey: secret,
	}, clone, payloadHash, SigV4Service, region, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)); err != nil {
		return err
	}
	got := req.Header.Get("Authorization")
	want := clone.Header.Get("Authorization")
	// Compare the signature component only: the credential scope is identical
	// when the region and date agree, and the date header may differ.
	gotSignature := lastAfter(got, "Signature=")
	wantSignature := lastAfter(want, "Signature=")
	if gotSignature == "" || wantSignature == "" {
		return fmt.Errorf("missing signature: got %q want %q", got, want)
	}
	if gotSignature != wantSignature {
		return fmt.Errorf("signature mismatch: got %s want %s", gotSignature, wantSignature)
	}
	return nil
}

func lastAfter(value, marker string) string {
	index := strings.LastIndex(value, marker)
	if index < 0 {
		return ""
	}
	return value[index+len(marker):]
}

type endlessReader struct{}

func (*endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("unreadable") }

// TestNativeSignerUsesS3CanonicalizationForTheS3Service proves the same signer
// switches canonicalization for S3: the payload hash becomes a required signed
// header, and the path is not re-escaped. A receiver re-signs with the SDK's S3
// options, so a signer that reused the Bedrock rules would fail here.
func TestNativeSignerUsesS3CanonicalizationForTheS3Service(t *testing.T) {
	t.Parallel()
	const keyPath = "/acme-batch/in/a%25b.jsonl"
	var received *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Clone(r.Context())
		received.URL = r.URL
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	sign := mustSigner(t, Config{
		Region: "us-east-1", AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	req, err := http.NewRequest(http.MethodGet, server.URL+keyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := sign(t.Context(), req, S3SigV4Service, "us-east-1"); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != emptyPayloadHash {
		t.Fatalf("x-amz-content-sha256 = %q, want the empty payload hash", got)
	}
	if got := req.Header.Get("Authorization"); !strings.Contains(got, "/s3/aws4_request") {
		t.Fatalf("credential scope = %q", got)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if received == nil {
		t.Fatal("no request reached the receiver")
	}
	clone := received.Clone(received.Context())
	clone.Body = http.NoBody
	clone.Host = received.Host
	clone.Header.Del("Authorization")
	clone.Header.Del("X-Amz-Date")
	clone.Header.Del("Accept-Encoding")
	clone.Header.Del("User-Agent")
	clone.Header.Del("Content-Length")
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	if err := signer.SignHTTP(t.Context(), aws.Credentials{
		AccessKeyID: testSignerAccessKey, SecretAccessKey: testSignerSecret,
	}, clone, emptyPayloadHash, S3SigV4Service, "us-east-1", time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("re-sign: %v", err)
	}
	if got, want := received.Header.Get("Authorization"), clone.Header.Get("Authorization"); got != want {
		t.Fatalf("S3 signature mismatch:\n got %q\nwant %q", got, want)
	}
	if got := received.URL.EscapedPath(); got != keyPath {
		t.Fatalf("wire path = %q, want %q", got, keyPath)
	}
}
