package host

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc"
)

type closeAdmissionClient struct {
	backendpluginv1.BackendPluginClient
	execute       func(context.Context) (backendpluginv1.BackendPlugin_ExecuteClient, error)
	closeInstance func(context.Context) (*backendpluginv1.CloseInstanceResponse, error)
}

func (c *closeAdmissionClient) Execute(ctx context.Context, _ ...grpc.CallOption) (backendpluginv1.BackendPlugin_ExecuteClient, error) {
	return c.execute(ctx)
}

func (c *closeAdmissionClient) CloseInstance(ctx context.Context, _ *backendpluginv1.CloseInstanceRequest, _ ...grpc.CallOption) (*backendpluginv1.CloseInstanceResponse, error) {
	return c.closeInstance(ctx)
}

type closeAdmissionStream struct {
	ctx   context.Context
	onCtx func()
}

func (s closeAdmissionStream) Context() context.Context {
	if s.onCtx != nil {
		s.onCtx()
	}
	return s.ctx
}

func (s closeAdmissionStream) Recv() (backendplugin.ClientFrame, error) {
	<-s.ctx.Done()
	return backendplugin.ClientFrame{}, s.ctx.Err()
}
func (s closeAdmissionStream) Send(backendplugin.ServerFrame) error { return nil }

func TestSession_FailedCloseStillRejectsExecute(t *testing.T) {
	closeErr := errors.New("close instance failed")
	closeCalls := 0
	executeCalled := false
	client := &closeAdmissionClient{}
	client.closeInstance = func(context.Context) (*backendpluginv1.CloseInstanceResponse, error) {
		closeCalls++
		if closeCalls == 1 {
			return nil, closeErr
		}
		return &backendpluginv1.CloseInstanceResponse{}, nil
	}
	client.execute = func(context.Context) (backendpluginv1.BackendPlugin_ExecuteClient, error) {
		executeCalled = true
		return nil, errors.New("execute entered after Close began")
	}
	s := &Session{client: client, lifecycle: newSessionLifecycle()}

	if err := s.Close(context.Background()); !errors.Is(err, closeErr) {
		t.Fatalf("first Close error = %v, want %v", err, closeErr)
	}

	err := s.Execute(closeAdmissionStream{ctx: context.Background()})
	if err == nil || err.Error() != "host: session is closed" {
		t.Fatalf("Execute after failed Close error = %v, want closed-session error", err)
	}
	if executeCalled {
		t.Fatal("Execute entered the configured instance after Close began")
	}

	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("retry Close error = %v", err)
	}
	if closeCalls != 2 {
		t.Fatalf("CloseInstance calls = %d, want 2", closeCalls)
	}
}

func TestSession_CloseAdmissionRejectsExecuteDuringClose(t *testing.T) {
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseClose) }) }
	defer release()

	atAdmission := make(chan struct{})
	releaseAdmissionCh := make(chan struct{})
	var releaseAdmissionOnce sync.Once
	releaseAdmission := func() { releaseAdmissionOnce.Do(func() { close(releaseAdmissionCh) }) }
	defer releaseAdmission()

	executeCalled := make(chan struct{}, 1)
	client := &closeAdmissionClient{}
	client.closeInstance = func(context.Context) (*backendpluginv1.CloseInstanceResponse, error) {
		close(closeEntered)
		<-releaseClose
		return &backendpluginv1.CloseInstanceResponse{}, nil
	}
	client.execute = func(context.Context) (backendpluginv1.BackendPlugin_ExecuteClient, error) {
		select {
		case executeCalled <- struct{}{}:
		default:
		}
		return nil, errors.New("execute entered while close was in flight")
	}
	s := &Session{client: client, lifecycle: newSessionLifecycle()}

	// Pause Execute inside stream.Context(), which runs after execMu is
	// acquired and before the admission gate, then let Close enter the
	// instance RPC before the gate is evaluated.
	executeDone := make(chan error, 1)
	go func() {
		executeDone <- s.Execute(closeAdmissionStream{
			ctx: context.Background(),
			onCtx: func() {
				close(atAdmission)
				<-releaseAdmissionCh
			},
		})
	}()
	select {
	case <-atAdmission:
	case err := <-executeDone:
		t.Fatalf("Execute returned before admission gate: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not reach the admission gate")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- s.Close(context.Background()) }()
	select {
	case <-closeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not enter CloseInstance")
	}
	releaseAdmission()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-executeCalled:
		t.Fatal("Execute entered the configured instance while CloseInstance was in flight")
	case err := <-executeDone:
		select {
		case <-executeCalled:
			t.Fatal("Execute entered the configured instance while CloseInstance was in flight")
		default:
		}
		if err == nil {
			t.Fatal("Execute succeeded while Close was in flight")
		}
	case <-timer.C:
		t.Fatal("Execute did not finish while Close was in flight")
	}

	release()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish")
	}
}
