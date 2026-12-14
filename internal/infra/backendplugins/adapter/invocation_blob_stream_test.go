package adapter_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	pkgbackendplugin "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/host"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

func streamedBlobItemCall(blob *aipapi.ContentBlob) aipapi.Call {
	return aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
	}
}

//nolint:paralleltest // TotalAlloc measures the whole process, including parallel sibling tests.
func TestInvocationForExecute_StreamedBlobHostHeapIsBounded(t *testing.T) {
	payload := strings.Repeat("s", 6<<20)
	blob, withdraw := blobfixture.New(t, payload)
	defer withdraw()
	call := streamedBlobItemCall(blob)

	measure := func(neg pkgbackendplugin.Negotiation) uint64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		inv, err := adapter.InvocationForExecute(call, testCand(), neg)
		require.NoError(t, err)
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(inv)
		return after.TotalAlloc - before.TotalAlloc
	}
	materialized := measure(orderedNegotiation())
	streamed := measure(pkgbackendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMajor: pkgbackendplugin.ProtocolMajorV2,
		PluginMajor:     pkgbackendplugin.ProtocolMajorV2,
		NegotiatedMinor: pkgbackendplugin.ProtocolMinorStreamingBlobs,
		EnabledFeatures: []string{pkgbackendplugin.FeatureStreamingBlobs, pkgbackendplugin.FeatureOrderedItems},
	})
	t.Logf("start-invocation allocation: materialized=%d streamed=%d payload=%d", materialized, streamed, len(payload))
	require.Greater(t, materialized, uint64(len(payload)))
	require.Less(t, streamed, uint64(len(payload)/2))
}

func TestBufconn_StreamedBlobRoundTripMatchesMaterializedBaseline(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("streamed-", 700_000)
	blob, withdraw := blobfixture.New(t, payload)
	defer withdraw()
	call := streamedBlobItemCall(blob)

	fake := &backendplugin.FakeService{
		Mode:          backendplugin.ModeValid,
		ProtocolMinor: pkgbackendplugin.ProtocolMinorStreamingBlobs,
		ExtraFeatures: []pkgbackendplugin.Feature{{Name: pkgbackendplugin.FeatureStreamingBlobs}},
	}
	sess, profile, closeFn := startStreamingSession(t, fake)
	defer closeFn()
	require.Equal(t, pkgbackendplugin.ProtocolMinorStreamingBlobs, sess.Negotiation().NegotiatedMinor)
	require.True(t, pkgbackendplugin.BlobStreamingNegotiated(sess.Negotiation()))

	br := adapter.Build(sess, profile, adapter.Options{
		InstanceID:  "streamed",
		Negotiation: sess.Negotiation(),
	})
	stream, err := br.Backend.Open(context.Background(), call, testCand())
	require.NoError(t, err)
	drainStream(t, stream)
	_ = stream.Close()

	require.EqualValues(t, 1, fake.ExecuteCount.Load())
	require.NotNil(t, fake.LastStartCall)
	require.Equal(t, payload, fake.LastStartCall.Items[0].Content[0].Text)
	require.Equal(t, [32]byte(blob.SHA256()), [32]byte(fake.LastStartCall.Items[0].Content[0].TextSHA256()))
	require.Empty(t, fake.LastStartInvocation.Blobs, "resolved invocation must clear descriptors")
	require.Equal(t, payload, *fake.LastStartInvocation.Items[0].Content[0].Text)

	baseline, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	require.NoError(t, err)
	require.Empty(t, baseline.Blobs)
	require.Equal(t, *baseline.Items[0].Content[0].Text, *fake.LastStartInvocation.Items[0].Content[0].Text)
}

func TestBufconn_NonNegotiatingConnectorKeepsMaterializedPath(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("materialized-", 20_000)
	blob, withdraw := blobfixture.New(t, payload)
	defer withdraw()
	call := streamedBlobItemCall(blob)

	fake := &backendplugin.FakeService{Mode: backendplugin.ModeValid}
	sess, profile, closeFn := startStreamingSession(t, fake)
	defer closeFn()
	require.Equal(t, pkgbackendplugin.ProtocolMinorRawToolResult, sess.Negotiation().NegotiatedMinor)
	require.False(t, pkgbackendplugin.BlobStreamingNegotiated(sess.Negotiation()))

	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "streamed", Negotiation: sess.Negotiation()})
	stream, err := br.Backend.Open(context.Background(), call, testCand())
	require.NoError(t, err)
	drainStream(t, stream)
	_ = stream.Close()

	require.EqualValues(t, 1, fake.ExecuteCount.Load())
	require.Equal(t, payload, fake.LastStartCall.Items[0].Content[0].Text)
	require.Empty(t, fake.LastStartInvocation.Blobs)
}

func TestBufconn_StreamedBlobReadFailureAbortsBeforeUpstream(t *testing.T) {
	t.Parallel()
	blob, withdraw := blobfixture.New(t, "withdrawn")
	withdraw()
	assertBlobTransferFailure(t, blob)
}

func TestBufconn_StreamedBlobCloseFailureAbortsBeforeUpstream(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(closeFailureBlobSource{data: []byte("complete bytes but failed close")})
	require.NoError(t, err)
	assertBlobTransferFailure(t, blob)
}

type closeFailureBlobSource struct{ data []byte }

func (s closeFailureBlobSource) Len() int64       { return int64(len(s.data)) }
func (s closeFailureBlobSource) SHA256() [32]byte { return sha256.Sum256(s.data) }
func (s closeFailureBlobSource) Open() (io.ReadCloser, error) {
	return closeFailureReader{bytes.NewReader(s.data)}, nil
}

type closeFailureReader struct{ *bytes.Reader }

func (closeFailureReader) Close() error { return errors.New("close failed") }

func assertBlobTransferFailure(t *testing.T, blob *aipapi.ContentBlob) {
	t.Helper()
	call := streamedBlobItemCall(blob)

	fake := &backendplugin.FakeService{
		Mode:          backendplugin.ModeValid,
		ProtocolMinor: pkgbackendplugin.ProtocolMinorStreamingBlobs,
		ExtraFeatures: []pkgbackendplugin.Feature{{Name: pkgbackendplugin.FeatureStreamingBlobs}},
	}
	sess, profile, closeFn := startStreamingSession(t, fake)
	defer closeFn()
	var invalidated atomic.Bool
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "streamed", Negotiation: sess.Negotiation(), InvalidateGeneration: func() { invalidated.Store(true) }})
	stream, err := br.Backend.Open(t.Context(), call, testCand())
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()

	_, recvErr := stream.Recv(t.Context())
	var classified *adapter.ClassifiedError
	require.ErrorAs(t, recvErr, &classified)
	require.Equal(t, string(pkgbackendplugin.ErrorCodeInternal), classified.Code)
	require.False(t, classified.Retryable)
	require.NoError(t, stream.Close())
	require.False(t, invalidated.Load(), "local storage failures must preserve a healthy connector")
	require.Zero(t, fake.ExecuteCount.Load(), "no connector execution may start after a blob read failure")
}

func startStreamingSession(t *testing.T, fake *backendplugin.FakeService) (*host.Session, pkgbackendplugin.ResolvedProfile, func()) {
	t.Helper()
	desc, err := fake.Describe(context.Background())
	require.NoError(t, err)
	offer := pkgbackendplugin.ProtocolOffer{
		Major:                   desc.ProtocolMajor,
		Minor:                   desc.ProtocolMinor,
		Features:                desc.Features,
		DisableTransportRetries: true,
	}
	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	backendpluginv1.RegisterBackendPluginServer(server, pkgbackendplugin.NewGRPCServer(offer, fake))
	go func() { _ = server.Serve(lis) }()
	conn, err := lis.Dial()
	require.NoError(t, err)
	sess, profile, err := host.DialConfiguredSession(
		context.Background(), conn, "streamed", "fake", []byte("k: v\n"),
		pkgbackendplugin.SecretBundle{}, pkgbackendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 16},
	)
	require.NoError(t, err)
	return sess, profile, func() {
		_ = sess.Close(context.Background())
		server.Stop()
		_ = lis.Close()
	}
}

func drainStream(t *testing.T, stream aipapi.ManagedEventStream) {
	t.Helper()
	for {
		_, err := stream.Recv(context.Background())
		if errors.Is(err, io.EOF) {
			return
		}
		require.NoError(t, err)
	}
}

// TestInvocationForExecute_NegotiatedStreamingDoesNotMaterializeItemBlob is the
// Characterization for the streaming connector boundary: a peer
// that negotiates the streaming blob feature must receive a descriptor and
// chunk frames, not a fully materialized text field in the start invocation.
func TestInvocationForExecute_NegotiatedStreamingDoesNotMaterializeItemBlob(t *testing.T) {
	t.Parallel()
	const text = "streamed legacy payload"
	blob, withdraw := blobfixture.New(t, text)
	defer withdraw()
	call := aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
	}

	neg := pkgbackendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMinor: 12,
		EnabledFeatures: []string{"streaming_blobs_v1", pkgbackendplugin.FeatureOrderedItems},
	}
	inv, err := adapter.InvocationForExecute(call, testCand(), neg)
	require.NoError(t, err)
	require.Len(t, inv.Blobs, 1)
	require.NotNil(t, inv.Items[0].Content[0].Text)
	require.Empty(t, *inv.Items[0].Content[0].Text,
		"negotiated streaming peer must not receive a materialized %d-byte payload", len(text))
}
