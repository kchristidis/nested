package extended

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/kchristidis/nested/lib/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type stubCommonClient struct {
	fn func(ctx context.Context, in *common.Request, opts ...grpc.CallOption) (*common.Response, error)
}

func (s *stubCommonClient) Get(ctx context.Context, in *common.Request, opts ...grpc.CallOption) (*common.Response, error) {
	return s.fn(ctx, in, opts...)
}

func startBufconnEmbedded(t *testing.T, extraCfg ...func(*EmbeddedConfig)) (*EmbeddedServer, *Client) {
	t.Helper()

	commonLis := bufconn.Listen(1024 * 1024)
	extLis := bufconn.Listen(1024 * 1024)

	cfg := EmbeddedConfig{
		CommonListener:   commonLis,
		ExtendedListener: extLis,
		CommonDialOpts: []grpc.DialOption{
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return commonLis.Dial()
			}),
		},
	}
	for _, fn := range extraCfg {
		fn(&cfg)
	}

	srv, err := StartEmbedded(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartEmbedded: %v", err)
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
			return extLis.Dial()
		}),
	)
	if err != nil {
		t.Fatalf("Dial extended: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
	})

	return srv, client
}

func TestNewServerValidation(t *testing.T) {
	if _, err := NewServer(nil, nil); err == nil {
		t.Fatal("expected error when commonClient is nil")
	}
	if _, err := Dial(context.Background(), ""); err == nil {
		t.Fatal("expected error when serverAddress is empty")
	}
}

func TestServerGet(t *testing.T) {
	realCommon := &common.Server{}
	echoClient := &stubCommonClient{
		fn: func(ctx context.Context, in *common.Request, _ ...grpc.CallOption) (*common.Response, error) {
			return realCommon.Get(ctx, in)
		},
	}

	srv, err := NewServer(echoClient, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	t.Run("common response when extra is empty", func(t *testing.T) {
		req, err := NewRequest(42, "")
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := srv.Get(context.Background(), req)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if _, ok := resp.GetType().(*Response_Common); !ok {
			t.Fatalf("expected Response_Common, got %T", resp.GetType())
		}
		if resp.GetCommon().GetValue() != 42 {
			t.Fatalf("got value %d, want 42", resp.GetCommon().GetValue())
		}
	})

	t.Run("extended response when extra is set", func(t *testing.T) {
		req, err := NewRequest(42, "hello world")
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := srv.Get(context.Background(), req)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if _, ok := resp.GetType().(*Response_Extra); !ok {
			t.Fatalf("expected Response_Extra, got %T", resp.GetType())
		}
		if got, want := resp.GetExtra(), "42 and hello world"; got != want {
			t.Fatalf("got extra %q, want %q", got, want)
		}
	})

	t.Run("nil common payload handled without ErrNil", func(t *testing.T) {
		raw, err := proto.Marshal(&Payload{Extra: "only extra"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		resp, err := srv.Get(context.Background(), &common.Request{Payload: raw})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got, want := resp.GetExtra(), "0 and only extra"; got != want {
			t.Fatalf("got extra %q, want %q", got, want)
		}
	})

	t.Run("empty request payload decodes cleanly", func(t *testing.T) {
		resp, err := srv.Get(context.Background(), &common.Request{})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if resp.GetCommon().GetValue() != 0 {
			t.Fatalf("got value %d, want 0", resp.GetCommon().GetValue())
		}
	})

	t.Run("nil request rejected", func(t *testing.T) {
		_, err := srv.Get(context.Background(), nil)
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Fatalf("got code %v, want %v", got, codes.InvalidArgument)
		}
	})

	t.Run("corrupt payload rejected", func(t *testing.T) {
		_, err := srv.Get(context.Background(), &common.Request{Payload: []byte{0xff, 0xff, 0xff}})
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Fatalf("got code %v, want %v", got, codes.InvalidArgument)
		}
	})

	t.Run("canceled context rejected before calling common", func(t *testing.T) {
		called := false
		s, err := NewServer(&stubCommonClient{
			fn: func(ctx context.Context, in *common.Request, _ ...grpc.CallOption) (*common.Response, error) {
				called = true
				return &common.Response{}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req, _ := NewRequest(1, "")
		_, err = s.Get(ctx, req)
		if got := status.Code(err); got != codes.Canceled {
			t.Fatalf("got code %v, want %v", got, codes.Canceled)
		}
		if called {
			t.Fatal("expected common client not to be called on canceled context")
		}
	})

	t.Run("context and gRPC status codes propagate to and from common", func(t *testing.T) {
		type ctxKey string
		const key ctxKey = "trace-id"

		var gotVal interface{}
		var gotHasDeadline bool
		s, err := NewServer(&stubCommonClient{
			fn: func(ctx context.Context, in *common.Request, _ ...grpc.CallOption) (*common.Response, error) {
				gotVal = ctx.Value(key)
				_, gotHasDeadline = ctx.Deadline()
				return nil, status.Error(codes.Unavailable, "backend down")
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), key, "abc-123"), time.Second)
		defer cancel()

		req, _ := NewRequest(7, "x")
		_, err = s.Get(ctx, req)
		if gotVal != "abc-123" {
			t.Fatalf("context value not propagated: got %v", gotVal)
		}
		if !gotHasDeadline {
			t.Fatal("context deadline not propagated")
		}
		if got := status.Code(err); got != codes.Unavailable {
			t.Fatalf("got code %v, want %v (err=%v)", got, codes.Unavailable, err)
		}
	})
}

func TestEmbeddedServerEndToEnd(t *testing.T) {
	srv, client := startBufconnEmbedded(t)

	const workers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := int32(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			if i%2 == 0 {
				req, err := NewRequest(i, "")
				if err != nil {
					errCh <- err
					return
				}
				resp, err := client.Get(ctx, req)
				if err != nil {
					errCh <- err
					return
				}
				if resp.GetCommon() == nil || resp.GetCommon().GetValue() != i {
					errCh <- fmt.Errorf("common mismatch for %d: %v", i, resp)
				}
				return
			}

			extra := fmt.Sprintf("item-%d", i)
			req, err := NewRequest(i, extra)
			if err != nil {
				errCh <- err
				return
			}
			resp, err := client.Get(ctx, req)
			if err != nil {
				errCh <- err
				return
			}
			want := fmt.Sprintf("%d and %s", i, extra)
			if resp.GetExtra() != want {
				errCh <- fmt.Errorf("extended mismatch: got %q, want %q", resp.GetExtra(), want)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent request failed: %v", err)
	}

	// Corrupt payload over the wire returns InvalidArgument.
	rpcCtx, cancelRPC := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRPC()
	_, err := client.Get(rpcCtx, &common.Request{Payload: []byte{0xff, 0xff, 0xff}})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("corrupt wire payload: got %v, want %v", got, codes.InvalidArgument)
	}

	// Graceful shutdown is clean and idempotent.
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

func TestEmbeddedServerOrderedGracefulShutdown(t *testing.T) {
	inCommon := make(chan struct{})
	releaseCommon := make(chan struct{})

	srv, client := startBufconnEmbedded(t, func(cfg *EmbeddedConfig) {
		cfg.CommonServerOpts = []grpc.ServerOption{
			grpc.UnaryInterceptor(func(
				ctx context.Context,
				req interface{},
				info *grpc.UnaryServerInfo,
				handler grpc.UnaryHandler,
			) (interface{}, error) {
				close(inCommon)
				<-releaseCommon
				return handler(ctx, req)
			}),
		}
	})

	type rpcResult struct {
		resp *Response
		err  error
	}
	resCh := make(chan rpcResult, 1)
	go func() {
		req, err := NewRequest(123, "in-flight")
		if err != nil {
			resCh <- rpcResult{err: err}
			return
		}
		resp, err := client.Get(context.Background(), req)
		resCh <- rpcResult{resp: resp, err: err}
	}()

	<-inCommon

	// Initiate graceful shutdown while the RPC is inside the embedded common server.
	shutDone := make(chan error, 1)
	go func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutDone <- srv.Shutdown(shutCtx)
	}()

	// Give GracefulStop a moment to begin draining extended before unblocking common.
	time.Sleep(50 * time.Millisecond)
	close(releaseCommon)

	res := <-resCh
	if res.err != nil {
		t.Fatalf("in-flight RPC should complete during graceful shutdown, got error: %v", res.err)
	}
	if got, want := res.resp.GetExtra(), "123 and in-flight"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestEmbeddedServerStartupCleanup(t *testing.T) {
	t.Run("dial failure cleans up embedded common server", func(t *testing.T) {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen probe: %v", err)
		}
		commonAddr := probe.Addr().String()
		_ = probe.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = StartEmbedded(ctx, EmbeddedConfig{
			CommonAddr:   commonAddr,
			ExtendedAddr: "127.0.0.1:0",
			DialTimeout:  100 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("expected StartEmbedded to fail with canceled context")
		}

		// Verify the common server port was released cleanly.
		rebind, err := net.Listen("tcp", commonAddr)
		if err != nil {
			t.Fatalf("common port %s was leaked after dial failure: %v", commonAddr, err)
		}
		_ = rebind.Close()
	})

	t.Run("extended bind failure cleans up common client and server", func(t *testing.T) {
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen occupied: %v", err)
		}
		defer func() { _ = occupied.Close() }()

		commonLis := bufconn.Listen(1024 * 1024)
		_, err = StartEmbedded(context.Background(), EmbeddedConfig{
			CommonListener: commonLis,
			ExtendedAddr:   occupied.Addr().String(),
			CommonDialOpts: []grpc.DialOption{
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return commonLis.Dial()
				}),
			},
		})
		if err == nil {
			t.Fatal("expected StartEmbedded to fail when ExtendedAddr is already in use")
		}

		// Verify the embedded common listener was stopped cleanly.
		if _, err := commonLis.Dial(); err == nil {
			t.Fatal("expected common bufconn listener to be closed after startup failure")
		}
	})
}

func TestEmbeddedServerTCP(t *testing.T) {
	probeLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	probeAddr := probeLis.Addr().String()
	go func() {
		conn, err := probeLis.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()
	probeConn, err := net.DialTimeout("tcp", probeAddr, 250*time.Millisecond)
	_ = probeLis.Close()
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("loopback TCP connect blocked by sandbox: %v", err)
		}
		t.Fatalf("probe loopback TCP: %v", err)
	}
	_ = probeConn.Close()

	srv, err := StartEmbedded(context.Background(), EmbeddedConfig{
		CommonAddr:   "127.0.0.1:0",
		ExtendedAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("StartEmbedded TCP: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client, err := Dial(ctx, srv.Addr().String(), grpc.WithBlock())
	if err != nil {
		t.Fatalf("Dial TCP: %v", err)
	}
	defer func() { _ = client.Close() }()

	req, err := NewRequest(42, "tcp")
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Get(ctx, req)
	if err != nil {
		t.Fatalf("Get TCP: %v", err)
	}
	if got, want := resp.GetExtra(), "42 and tcp"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

type stubAddr struct {
	network string
	value   string
}

func (a stubAddr) Network() string { return a.network }
func (a stubAddr) String() string  { return a.value }

func TestDialAddr(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want string
	}{
		{
			name: "nil address",
			addr: nil,
			want: "",
		},
		{
			name: "ipv6 wildcard",
			addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 5051},
			want: "[::1]:5051",
		},
		{
			name: "nil ip wildcard",
			addr: &net.TCPAddr{IP: nil, Port: 5051},
			want: "[::1]:5051",
		},
		{
			name: "ipv4 wildcard",
			addr: &net.TCPAddr{IP: net.IPv4zero, Port: 5051},
			want: "127.0.0.1:5051",
		},
		{
			name: "explicit ipv4 loopback",
			addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5051},
			want: "127.0.0.1:5051",
		},
		{
			name: "explicit ipv6 loopback",
			addr: &net.TCPAddr{IP: net.IPv6loopback, Port: 5051},
			want: "[::1]:5051",
		},
		{
			name: "non-tcp address preserved",
			addr: stubAddr{network: "bufconn", value: "bufconn"},
			want: "bufconn",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialAddr(tc.addr); got != tc.want {
				t.Fatalf("dialAddr(%v) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}
