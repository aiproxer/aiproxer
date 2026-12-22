package backendplugin_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type gatedConfigureService struct {
	stubService
	calls         atomic.Int32
	firstStarted  chan struct{}
	secondStarted chan struct{}
	release       <-chan struct{}
}

func (s *gatedConfigureService) Configure(_ context.Context, req backendplugin.ConfigureRequest) (backendplugin.ConfiguredInstance, error) {
	switch s.calls.Add(1) {
	case 1:
		close(s.firstStarted)
	default:
		close(s.secondStarted)
	}
	<-s.release
	return &stubInstance{id: req.InstanceID}, nil
}

func TestGRPCServer_ConcurrentConfigureDistinctTokensSameInstanceCallsServiceOnce(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	svc := &gatedConfigureService{
		firstStarted:  make(chan struct{}),
		secondStarted: make(chan struct{}),
		release:       release,
	}
	client, stop := startBufServerV2(t, svc)
	t.Cleanup(stop)
	t1 := negotiateV2OK(t, client)
	t2 := negotiateV2OK(t, client)
	req := func(token string) *backendpluginv1.ConfigureRequest {
		return &backendpluginv1.ConfigureRequest{
			InstanceId: "same-instance", FactoryKind: "stub", NegotiationToken: token,
			RuntimePolicy: &backendpluginv1.RuntimePolicy{DisableTransportRetries: true},
		}
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := client.Configure(context.Background(), req(t1))
		firstDone <- err
	}()
	select {
	case <-svc.firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first Configure did not enter service")
	}

	secondDone := make(chan error, 1)
	go func() {
		_, err := client.Configure(context.Background(), req(t2))
		secondDone <- err
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-svc.secondStarted:
		unblock()
		<-firstDone
		<-secondDone
		t.Fatal("second Configure entered Service.Configure while first was in flight")
	case err := <-secondDone:
		if status.Code(err) != codes.AlreadyExists {
			t.Fatalf("second Configure code=%v err=%v, want AlreadyExists", status.Code(err), err)
		}
		unblock()
		if err := <-firstDone; err != nil {
			t.Fatalf("first Configure: %v", err)
		}
	case <-timer.C:
		t.Fatal("second Configure neither entered service nor returned")
	}
	if got := svc.calls.Load(); got != 1 {
		t.Fatalf("Service.Configure calls = %d, want 1", got)
	}
}
