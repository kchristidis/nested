package common

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func mustMarshalPayload(t *testing.T, v int32) []byte {
	t.Helper()
	b, err := proto.Marshal(&Payload{Value: v})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

func skipIfLoopbackConnectDenied(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("loopback TCP connect blocked by sandbox: %v", err)
		}
		t.Fatalf("probe loopback dial to %s: %v", addr, err)
	}
	_ = conn.Close()
}

func TestServerGet(t *testing.T) {
	srv := &Server{}

	tests := []struct {
		name     string
		ctx      func() context.Context
		req      *Request
		wantVal  int32
		wantCode codes.Code
	}{
		{
			name:    "positive value",
			ctx:     context.Background,
			req:     &Request{Payload: mustMarshalPayload(t, 42)},
			wantVal: 42,
		},
		{
			name:    "negative value",
			ctx:     context.Background,
			req:     &Request{Payload: mustMarshalPayload(t, -17)},
			wantVal: -17,
		},
		{
			name:    "zero value",
			ctx:     context.Background,
			req:     &Request{Payload: mustMarshalPayload(t, 0)},
			wantVal: 0,
		},
		{
			name:    "empty payload decodes to zero",
			ctx:     context.Background,
			req:     &Request{},
			wantVal: 0,
		},
		{
			name:     "nil request rejected",
			ctx:      context.Background,
			req:      nil,
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "corrupt payload rejected",
			ctx:      context.Background,
			req:      &Request{Payload: []byte{0xff, 0xff, 0xff}},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "canceled context",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			req:      &Request{Payload: mustMarshalPayload(t, 1)},
			wantCode: codes.Canceled,
		},
		{
			name: "deadline exceeded context",
			ctx: func() context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				return ctx
			},
			req:      &Request{Payload: mustMarshalPayload(t, 1)},
			wantCode: codes.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.Get(tc.ctx(), tc.req)
			if tc.wantCode != codes.OK {
				if err == nil {
					t.Fatalf("expected error with code %v, got nil (resp=%v)", tc.wantCode, resp)
				}
				if got := status.Code(err); got != tc.wantCode {
					t.Fatalf("got status code %v, want %v (err=%v)", got, tc.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.GetValue() != tc.wantVal {
				t.Fatalf("got value %d, want %d", resp.GetValue(), tc.wantVal)
			}
		})
	}
}

func TestStartWithBufconnConcurrentAndShutdown(t *testing.T) {
	lis := bufconn.Listen(1024 * 1024)
	srv, err := StartWithListener(lis)
	if err != nil {
		t.Fatalf("StartWithListener: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDial()
	client, err := Dial(dialCtx, "bufconn",
		grpc.WithBlock(),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
	)
	if err != nil {
		t.Fatalf("Dial bufconn: %v", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
	}()

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := int32(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			resp, err := client.Get(ctx, &Request{Payload: mustMarshalPayload(t, i)})
			if err != nil {
				errCh <- err
				return
			}
			if resp.GetValue() != i {
				errCh <- status.Errorf(codes.Internal, "got %d, want %d", resp.GetValue(), i)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent Get failed: %v", err)
	}

	// Verify graceful shutdown is clean and idempotent.
	shutCtx, cancelShut := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShut()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err, ok := <-srv.Err(); ok && err != nil {
		t.Fatalf("unexpected server error: %v", err)
	}
}

func TestStartAndDialTCP(t *testing.T) {
	srv, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	skipIfLoopbackConnectDenied(t, srv.Addr().String())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client, err := Dial(ctx, srv.Addr().String(), grpc.WithBlock())
	if err != nil {
		t.Fatalf("Dial TCP: %v", err)
	}
	defer func() { _ = client.Close() }()

	resp, err := client.Get(ctx, &Request{Payload: mustMarshalPayload(t, 42)})
	if err != nil {
		t.Fatalf("Get TCP: %v", err)
	}
	if resp.GetValue() != 42 {
		t.Fatalf("got %d, want 42", resp.GetValue())
	}
}

func TestValidationAndForceStop(t *testing.T) {
	if _, err := Dial(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty address in Dial")
	}
	if _, err := StartWithListener(nil); err == nil {
		t.Fatal("expected error for nil listener in StartWithListener")
	}
	if _, err := Start("127.0.0.1:-1"); err == nil {
		t.Fatal("expected error for invalid port in Start")
	}

	// Verify Shutdown falls back to Stop when an RPC blocks past the shutdown deadline.
	inHandler := make(chan struct{})
	release := make(chan struct{})
	lis := bufconn.Listen(1024 * 1024)
	srv, err := StartWithListener(lis, grpc.UnaryInterceptor(func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		close(inHandler)
		<-release
		return handler(ctx, req)
	}))
	if err != nil {
		t.Fatalf("StartWithListener: %v", err)
	}

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDial()
	client, err := Dial(dialCtx, "bufconn",
		grpc.WithBlock(),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
	)
	if err != nil {
		srv.Stop()
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	rpcDone := make(chan error, 1)
	go func() {
		_, err := client.Get(context.Background(), &Request{Payload: mustMarshalPayload(t, 1)})
		rpcDone <- err
	}()

	<-inHandler

	shutCtx, cancelShut := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShut()
	err = srv.Shutdown(shutCtx)
	close(release)
	if err != context.DeadlineExceeded {
		t.Fatalf("expected context.DeadlineExceeded on forced stop, got %v", err)
	}
	if rpcErr := <-rpcDone; rpcErr == nil {
		t.Fatal("expected blocked RPC to fail after forced stop")
	}
}
