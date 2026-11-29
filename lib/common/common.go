package common

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/golang/protobuf/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Client wraps a common GetClient and its underlying gRPC connection.
type Client struct {
	GetClient
	conn *grpc.ClientConn
}

// Dial connects to a common gRPC server at serverAddress using insecure transport.
func Dial(ctx context.Context, serverAddress string, opts ...grpc.DialOption) (*Client, error) {
	if serverAddress == "" {
		return nil, errors.New("server address must not be empty")
	}
	dialOpts := make([]grpc.DialOption, 0, len(opts)+1)
	dialOpts = append(dialOpts, grpc.WithInsecure())
	dialOpts = append(dialOpts, opts...)

	conn, err := grpc.DialContext(ctx, serverAddress, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("dial common server %q: %w", serverAddress, err)
	}
	return &Client{
		GetClient: NewGetClient(conn),
		conn:      conn,
	}, nil
}

// Close closes the underlying gRPC client connection.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// NewGRPCServer creates a gRPC server with the common Get service registered.
func NewGRPCServer(opts ...grpc.ServerOption) *grpc.Server {
	srv := grpc.NewServer(opts...)
	RegisterGetServer(srv, &Server{})
	return srv
}

// GRPCServer manages the lifecycle of a running common gRPC server.
type GRPCServer struct {
	srv          *grpc.Server
	lis          net.Listener
	errCh        chan error
	serveDone    chan struct{}
	gracefulDone chan struct{}
	stopOnce     sync.Once
}

// Start binds a TCP listener on address and starts serving the common gRPC service.
// The listener is bound before Start returns, so callers can dial Addr() immediately.
func Start(address string, opts ...grpc.ServerOption) (*GRPCServer, error) {
	lis, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen common server on %q: %w", address, err)
	}
	srv, err := StartWithListener(lis, opts...)
	if err != nil {
		_ = lis.Close()
		return nil, err
	}
	return srv, nil
}

// StartWithListener starts serving the common gRPC service on lis.
func StartWithListener(lis net.Listener, opts ...grpc.ServerOption) (*GRPCServer, error) {
	if lis == nil {
		return nil, errors.New("listener must not be nil")
	}
	srv := NewGRPCServer(opts...)
	s := &GRPCServer{
		srv:          srv,
		lis:          lis,
		errCh:        make(chan error, 1),
		serveDone:    make(chan struct{}),
		gracefulDone: make(chan struct{}),
	}
	go func() {
		defer close(s.serveDone)
		defer close(s.errCh)
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			s.errCh <- err
		}
	}()
	return s, nil
}

// Addr returns the listener's network address.
func (s *GRPCServer) Addr() net.Addr {
	if s == nil || s.lis == nil {
		return nil
	}
	return s.lis.Addr()
}

// Err returns a channel that receives an unexpected serving error, or closes
// when the server stops cleanly.
func (s *GRPCServer) Err() <-chan error {
	return s.errCh
}

// Shutdown gracefully stops the server, waiting for in-flight RPCs until ctx
// expires, and falls back to an immediate stop if ctx is canceled.
func (s *GRPCServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		go func() {
			s.srv.GracefulStop()
			close(s.gracefulDone)
		}()
	})

	select {
	case <-s.gracefulDone:
		<-s.serveDone
		return nil
	default:
	}

	select {
	case <-s.gracefulDone:
		<-s.serveDone
		return nil
	case <-ctx.Done():
		s.srv.Stop()
		<-s.gracefulDone
		<-s.serveDone
		return ctx.Err()
	}
}

// Stop immediately stops the server and waits for Serve to exit.
func (s *GRPCServer) Stop() {
	if s == nil {
		return
	}
	s.srv.Stop()
	<-s.serveDone
}

// Server implements the common Get gRPC service.
type Server struct{}

// Get parses the request payload and returns its value.
func (s *Server) Get(ctx context.Context, req *Request) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request must not be nil")
	}

	var in Payload
	if err := proto.Unmarshal(req.GetPayload(), &in); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "unmarshal common payload: %v", err)
	}
	return &Response{Value: in.GetValue()}, nil
}
