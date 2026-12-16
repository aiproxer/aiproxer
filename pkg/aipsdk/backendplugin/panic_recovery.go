package backendplugin

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// connectorPanicMessage is the stable, client-safe failure text for a
// connector-local panic. The recovered value and stack never cross the plugin
// wire.
const connectorPanicMessage = "connector: isolated panic"

// unaryPanicRecoveryInterceptor contains a panic from any unary RPC handler so
// one failing request returns codes.Internal instead of terminating the
// connector process (and every concurrent stream it serves).
func unaryPanicRecoveryInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if recover() != nil {
			resp, err = nil, status.Error(codes.Internal, connectorPanicMessage)
		}
	}()
	return handler(ctx, req)
}

// streamPanicRecoveryInterceptor is the streaming counterpart of
// unaryPanicRecoveryInterceptor.
func streamPanicRecoveryInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if recover() != nil {
			err = status.Error(codes.Internal, connectorPanicMessage)
		}
	}()
	return handler(srv, ss)
}

// closeExecuteStreamGuarded runs a connector-owned stream Close, converting a
// panic into a discarded cleanup failure so abort watchers and deferred
// cleanup stay contained.
func closeExecuteStreamGuarded(stream interface{ Close() error }) {
	defer func() { _ = recover() }()
	_ = stream.Close()
}

// closeManagedStreamOnce closes a managed stream at most once with panic
// containment. A panicking Close is discarded, matching cleanup paths that
// ignore the close error.
func closeManagedStreamOnce(once *sync.Once, stream aipapi.ManagedEventStream) {
	once.Do(func() { closeExecuteStreamGuarded(stream) })
}
