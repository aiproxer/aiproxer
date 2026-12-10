package bedrock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
)

// SigV4Service is the AWS service name the Bedrock control plane signs for.
const SigV4Service = "bedrock"

// S3SigV4Service is the AWS service name an S3 evidence read signs for. S3 has
// its own canonicalization rules: the payload hash travels as a required
// `x-amz-content-sha256` header, and the canonical path is the request line's
// own escaping rather than a re-escaped form.
const S3SigV4Service = "s3"

// emptyPayloadHash is the SHA-256 of an empty body. AWS requires a payload hash
// even when there is no body, so a GET must sign this exact value.
const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// maxSignedBodyBytes bounds the body this signer will read to hash. A native
// control-plane payload is a job definition, so this is far above any real
// request and refuses a body that would make signing read unbounded memory.
const maxSignedBodyBytes = 8 << 20

// nativeSigner owns the backend's static AWS identity and signs one request at
// a time. It is constructed beside the backend that owns the credentials, and
// its credential never leaves this package: the returned closure is the only
// way to use it.
type nativeSigner struct {
	credentials aws.Credentials
	region      string
	now         func() time.Time
	signer      *v4.Signer
	// s3Signer is the same algorithm with S3's canonicalization: no extra
	// path escaping. It is one signer value, because S3 keys are already
	// percent-encoded by the request that addresses them.
	s3Signer *v4.Signer
}

// newNativeSigner builds a signer for the backend's configured static pair.
// A backend without a complete static pair publishes no signer, because the
// AWS SDK default chain is not a credential this proxy can prove it owns.
func newNativeSigner(cfg Config) (execbackend.NativeSignerFn, string, bool) {
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.SecretAccessKey) == "" {
		return nil, "", false
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	s := &nativeSigner{
		credentials: aws.Credentials{
			AccessKeyID:     cfg.AccessKeyID,
			SecretAccessKey: cfg.SecretAccessKey,
			SessionToken:    cfg.SessionToken,
		},
		region:   region,
		now:      time.Now,
		signer:   v4.NewSigner(),
		s3Signer: v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }),
	}
	return s.sign, region, true
}

// sign applies SigV4 to one outbound request. The request body is read once and
// restored, so the transport still sends the exact bytes that were hashed: a
// signature over a body the receiver never sees would be refused upstream.
func (s *nativeSigner) sign(ctx context.Context, req *http.Request, service, region string) error {
	if ctx == nil || req == nil || req.URL == nil {
		return fmt.Errorf("bedrock: native signer: %w", errNilSignRequest)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(service) == "" {
		service = SigV4Service
	}
	if strings.TrimSpace(region) == "" {
		region = s.region
	}
	payloadHash, err := s.payloadHash(req)
	if err != nil {
		return err
	}
	// AWS signs the `host` header, and Go keeps the authority in Request.Host
	// rather than Header. Setting Host here makes the canonical headers the
	// signer derives identical to the ones the transport sends.
	if req.Host == "" {
		req.Host = req.URL.Host
	}
	// A bodiless request must declare length zero explicitly: otherwise the
	// SDK infers `-1` at signing time and omits content-length, while the
	// sender's own transport then adds `Content-Length: 0` to the wire. The
	// signature would then cover a header the receiver never sees.
	if req.Body == nil || req.Body == http.NoBody {
		req.ContentLength = 0
	}
	signer := s.signer
	if strings.EqualFold(service, S3SigV4Service) {
		// S3 authenticates the payload through a required header rather than
		// only through the string to sign, so it must be set before signing.
		// The two services' canonical paths also differ: S3 does not re-escape
		// the request line, which is already escaped by the caller.
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
		signer = s.s3Signer
	}
	// The SDK signer rewrites the request in place, including Authorization and
	// X-Amz-Date, so a caller can never observe a partially signed request.
	if err := signer.SignHTTP(ctx, s.credentials, req, payloadHash, service, region, s.now().UTC()); err != nil {
		return fmt.Errorf("bedrock: native signer: %w", err)
	}
	return nil
}

// payloadHash hashes the request body and restores it for the transport. A nil
// body signs the empty-body hash, which is what a GET must carry.
func (s *nativeSigner) payloadHash(req *http.Request) (string, error) {
	if req.Body == nil {
		return emptyPayloadHash, nil
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxSignedBodyBytes+1))
	if err != nil {
		return "", fmt.Errorf("bedrock: native signer: unreadable body")
	}
	if len(body) > maxSignedBodyBytes {
		return "", fmt.Errorf("bedrock: native signer: request body exceeds the signing bound")
	}
	// Ownership transfers to the replacement body only after a successful read.
	if err := req.Body.Close(); err != nil {
		req.Body = http.NoBody
		return "", fmt.Errorf("bedrock: native signer: closing request body: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

var errNilSignRequest = fmt.Errorf("nil request or context")

// NativeCredentialRef is the durable, non-secret identity of the cloud
// credential scope this backend signs for. It hashes the region, the
// control-plane origin, and the whole static pair, so a rotated secret retires
// the recorded binding even when the access-key ID is unchanged. The result
// is a one-way digest: it never discloses key material.
func NativeCredentialRef(cfg Config) string {
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.SecretAccessKey) == "" {
		return ""
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	sum := sha256.Sum256([]byte("bedrock:native-cloud\x00" + region + "\x00" + cfg.BaseEndpoint + "\x00" +
		cfg.AccessKeyID + "\x00" + cfg.SecretAccessKey + "\x00" + cfg.SessionToken))
	return "bedrock-sigv4-" + hex.EncodeToString(sum[:16])
}

// ControlPlanePaths are the native control-plane collections relative to the
// backend's control-plane origin. The AWS SDK addresses a job as one
// percent-encoded label, so an identifier is never split into segments.
const (
	// NativeBatchProtocol certifies Bedrock native model-invocation planning.
	NativeBatchProtocol = "bedrock"
	// NativeBatchEndpoint is the native job submission surface.
	NativeBatchEndpoint = "/" + ControlPlaneJobsPath
	// ControlPlaneJobsPath is the create collection.
	ControlPlaneJobsPath = "model-invocation-job"
	// ControlPlaneJobsListPath is the list collection.
	ControlPlaneJobsListPath = "model-invocation-jobs"
	// ControlPlaneStopSuffix is appended to one job's encoded identifier.
	ControlPlaneStopSuffix = "/stop"
)

// AllowsControlPlaneOperation is the bounded operation allowlist for a Bedrock
// cloud binding: the four model-invocation job operations and nothing else.
// Paths are relative to the pinned control-plane origin, without a leading
// slash. A job identifier travels as one percent-encoded label, which is the
// wire form the AWS SDK uses, so it is admitted only when the whole identifier
// is that one label and its decoded value cannot traverse.
func AllowsControlPlaneOperation(method, path string) bool {
	switch path {
	case ControlPlaneJobsPath:
		return method == http.MethodPost
	case ControlPlaneJobsListPath:
		return method == http.MethodGet
	}
	rest, ok := strings.CutPrefix(path, ControlPlaneJobsPath+"/")
	if !ok || rest == "" {
		return false
	}
	if id, stopped := strings.CutSuffix(rest, ControlPlaneStopSuffix); stopped {
		return method == http.MethodPost && opaqueIdentifierChildLabel(id)
	}
	return method == http.MethodGet && opaqueIdentifierChildLabel(rest)
}

// opaqueIdentifierChildLabel reports whether an identifier is one path label
// whose decoded value stays inside it. The transport already rejects a decoded
// dot segment; this is the allowlist's own proof that the operation addresses
// one job instead of a child path an operator never allowed.
func opaqueIdentifierChildLabel(label string) bool {
	if label == "" || label == "." || label == ".." || strings.ContainsAny(label, "\\\x00") {
		return false
	}
	decoded, err := url.PathUnescape(label)
	if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "\\\x00") {
		return false
	}
	for _, segment := range strings.Split(decoded, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// ControlPlaneOriginFor returns the origin the native control plane addresses
// for this backend: the configured base endpoint when set, otherwise the
// regional Bedrock endpoint. It is the origin the backend itself would use.
func ControlPlaneOriginFor(region, baseEndpoint string) string {
	if endpoint := strings.TrimSpace(baseEndpoint); endpoint != "" {
		return endpoint
	}
	trimmed := strings.TrimSpace(region)
	if trimmed == "" {
		trimmed = "us-east-1"
	}
	return "https://bedrock." + trimmed + ".amazonaws.com"
}
