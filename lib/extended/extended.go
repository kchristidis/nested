package extended

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/kchristidis/nested/lib/common"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DefaultCommonAddr is the default TCP address for the embedded common server.
	DefaultCommonAddr = "127.0.0.1:5051"
	// DefaultExtendedAddr is the default TCP address for the extended server.
	DefaultExtendedAddr = "127.0.0.1:5052"
	// DefaultDialTimeout is the default timeout for connecting to the embedded common server.
	DefaultDialTimeout = 3 * time.Second
)

// Client wraps an extended GetClient and its underlying gRPC connection.
type Client struct {
	GetClient
	conn *grpc.ClientConn
}

// Dial connects to an extended gRPC server at serverAddress using insecure transport.
func Dial(ctx context.Context, serverAddress string, opts ...grpc.DialOption) (*Client, error) {
	if serverAddress == "" {
		return nil, errors.New("server address must not be empty")
	}
	dialOpts := make([]grpc.DialOption, 0, len(opts)+1)
	dialOpts = append(dialOpts, grpc.WithInsecure())
	dialOpts = append(dialOpts, opts...)

	conn, err := grpc.DialContext(ctx, serverAddress, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("dial extended server %q: %w", serverAddress, err)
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

// NewRequest builds a common.Request carrying a marshaled extended.Payload.
func NewRequest(value int32, extra string) (*common.Request, error) {
	pld := &Payload{
		Common: &common.Payload{Value: value},
		Extra:  extra,
	}
	raw, err := proto.Marshal(pld)
	if err != nil {
		return nil, fmt.Errorf("marshal extended payload: %w", err)
	}
	return &common.Request{Payload: raw}, nil
}

// Server implements the extended Get gRPC service by delegating common work
// to an injected common.GetClient.
type Server struct {
	commonClient common.GetClient
	logger       *zap.SugaredLogger
}

// NewServer constructs an extended Server backed by commonClient.
// If logger is nil, a no-op logger is used.
func NewServer(commonClient common.GetClient, logger *zap.SugaredLogger) (*Server, error) {
	if commonClient == nil {
		return nil, errors.New("common client must not be nil")
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &Server{
		commonClient: commonClient,
		logger:       logger,
	}, nil
}

// Get unpacks the extended payload, delegates the common portion to the embedded
// common server, and applies the extended transformation when Extra is non-empty.
func (s *Server) Get(ctx context.Context, req *common.Request) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request must not be nil")
	}

	var ep Payload
	if err := proto.Unmarshal(req.GetPayload(), &ep); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "unpack extended payload: %v", err)
	}
	s.logger.Debugf("Received GET request with 'common.value' set to %d and 'extra' set to '%s'", ep.GetCommon().GetValue(), ep.GetExtra())

	var cpm []byte
	if cp := ep.GetCommon(); cp != nil {
		var err error
		cpm, err = proto.Marshal(cp)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "pack common payload: %v", err)
		}
	}

	cr, err := s.commonClient.Get(ctx, &common.Request{Payload: cpm})
	if err != nil {
		if st, ok := status.FromError(err); ok {
			return nil, status.Errorf(st.Code(), "common get: %s", st.Message())
		}
		return nil, status.Errorf(codes.Internal, "common get: %v", err)
	}

	if ep.GetExtra() == "" {
		return &Response{Type: &Response_Common{Common: cr}}, nil
	}
	return &Response{
		Type: &Response_Extra{
			Extra: fmt.Sprintf("%d and %s", cr.GetValue(), ep.GetExtra()),
		},
	}, nil
}

// NewGRPCServer creates a gRPC server with the extended Get service registered.
func NewGRPCServer(srv GetServer, opts ...grpc.ServerOption) *grpc.Server {
	grpcSrv := grpc.NewServer(opts...)
	RegisterGetServer(grpcSrv, srv)
	return grpcSrv
}

// EmbeddedConfig configures an EmbeddedServer instance.
type EmbeddedConfig struct {
	CommonAddr       string
	ExtendedAddr     string
	DialTimeout      time.Duration
	Logger           *zap.SugaredLogger
	CommonListener   net.Listener
	ExtendedListener net.Listener
	CommonDialOpts   []grpc.DialOption
	CommonServerOpts []grpc.ServerOption
	ServerOpts       []grpc.ServerOption
}

// EmbeddedServer runs an extended gRPC server backed by an embedded common gRPC server
// and coordinates startup and ordered graceful shutdown across both servers.
type EmbeddedServer struct {
	commonSrv    *common.GRPCServer
	commonClient *common.Client
	extSrv       *grpc.Server
	extLis       net.Listener

	errCh        chan error
	extServeDone chan struct{}
	extGraceDone chan struct{}
	closed       chan struct{}
	monitorDone  chan struct{}

	extStopOnce      sync.Once
	clientCloseOnce  sync.Once
	clientCloseErr   error
	monitorCloseOnce sync.Once
}

// StartEmbedded starts the embedded common gRPC server, connects a common client to it,
// and starts the extended gRPC server. Both listeners are bound before StartEmbedded returns.
func StartEmbedded(ctx context.Context, cfg EmbeddedConfig) (*EmbeddedServer, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}

	var (
		commonSrv *common.GRPCServer
		err       error
	)
	if cfg.CommonListener != nil {
		commonSrv, err = common.StartWithListener(cfg.CommonListener, cfg.CommonServerOpts...)
	} else {
		commonAddr := cfg.CommonAddr
		if commonAddr == "" {
			commonAddr = DefaultCommonAddr
		}
		commonSrv, err = common.Start(commonAddr, cfg.CommonServerOpts...)
	}
	if err != nil {
		return nil, fmt.Errorf("start embedded common server: %w", err)
	}
	logger.Infof("Common server listening at %s", commonSrv.Addr())

	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	defer cancelDial()
	dialOpts := make([]grpc.DialOption, 0, len(cfg.CommonDialOpts)+1)
	dialOpts = append(dialOpts, grpc.WithBlock())
	dialOpts = append(dialOpts, cfg.CommonDialOpts...)

	commonDialAddr := dialAddr(commonSrv.Addr())
	commonClient, err := common.Dial(dialCtx, commonDialAddr, dialOpts...)
	if err != nil {
		commonSrv.Stop()
		return nil, fmt.Errorf("connect to embedded common server: %w", err)
	}
	logger.Infof("Common client connected to %s", commonDialAddr)

	extHandler, err := NewServer(commonClient, logger)
	if err != nil {
		_ = commonClient.Close()
		commonSrv.Stop()
		return nil, fmt.Errorf("create extended handler: %w", err)
	}

	extLis := cfg.ExtendedListener
	if extLis == nil {
		extAddr := cfg.ExtendedAddr
		if extAddr == "" {
			extAddr = DefaultExtendedAddr
		}
		extLis, err = net.Listen("tcp", extAddr)
		if err != nil {
			_ = commonClient.Close()
			commonSrv.Stop()
			return nil, fmt.Errorf("listen extended server on %q: %w", extAddr, err)
		}
	}

	extSrv := NewGRPCServer(extHandler, cfg.ServerOpts...)
	extErrCh := make(chan error, 1)
	extServeDone := make(chan struct{})
	go func() {
		defer close(extServeDone)
		defer close(extErrCh)
		if serveErr := extSrv.Serve(extLis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			extErrCh <- serveErr
		}
	}()
	logger.Infof("Extended server listening at %s", extLis.Addr())

	es := &EmbeddedServer{
		commonSrv:    commonSrv,
		commonClient: commonClient,
		extSrv:       extSrv,
		extLis:       extLis,
		errCh:        make(chan error, 1),
		extServeDone: extServeDone,
		extGraceDone: make(chan struct{}),
		closed:       make(chan struct{}),
		monitorDone:  make(chan struct{}),
	}

	go func() {
		defer close(es.monitorDone)
		defer close(es.errCh)
		commonErr := commonSrv.Err()
		extErr := extErrCh
		for commonErr != nil || extErr != nil {
			select {
			case err, ok := <-commonErr:
				if !ok {
					commonErr = nil
					continue
				}
				if err != nil {
					es.errCh <- fmt.Errorf("common server: %w", err)
					return
				}
			case err, ok := <-extErr:
				if !ok {
					extErr = nil
					continue
				}
				if err != nil {
					es.errCh <- fmt.Errorf("extended server: %w", err)
					return
				}
			case <-es.closed:
				return
			}
		}
	}()

	return es, nil
}

// Addr returns the extended server's listener address.
func (s *EmbeddedServer) Addr() net.Addr {
	if s == nil || s.extLis == nil {
		return nil
	}
	return s.extLis.Addr()
}

// CommonAddr returns the embedded common server's listener address.
func (s *EmbeddedServer) CommonAddr() net.Addr {
	if s == nil || s.commonSrv == nil {
		return nil
	}
	return s.commonSrv.Addr()
}

// Err returns a channel that receives an unexpected serving error from either
// the extended or common server, or closes when both servers stop cleanly.
func (s *EmbeddedServer) Err() <-chan error {
	return s.errCh
}

// Shutdown stops the extended server first so in-flight requests can finish calling
// the embedded common server, then closes the common client connection and stops
// the common server.
func (s *EmbeddedServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	s.extStopOnce.Do(func() {
		go func() {
			s.extSrv.GracefulStop()
			close(s.extGraceDone)
		}()
	})

	extAlreadyStopped := false
	select {
	case <-s.extGraceDone:
		<-s.extServeDone
		extAlreadyStopped = true
	default:
	}

	if !extAlreadyStopped {
		select {
		case <-s.extGraceDone:
			<-s.extServeDone
		case <-ctx.Done():
			s.extSrv.Stop()
			<-s.extGraceDone
			<-s.extServeDone
			recordErr(ctx.Err())
		}
	}

	s.clientCloseOnce.Do(func() {
		s.clientCloseErr = s.commonClient.Close()
	})
	recordErr(s.clientCloseErr)

	recordErr(s.commonSrv.Shutdown(ctx))

	s.monitorCloseOnce.Do(func() {
		close(s.closed)
	})
	<-s.monitorDone

	return firstErr
}

// dialAddr translates unspecified TCP listener addresses (0.0.0.0, ::, or nil IP)
// into a dialable loopback address so dialing an embedded server bound with ":0"
// or ":5051" works reliably across macOS, Linux, and Windows.
func dialAddr(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || (tcpAddr.IP != nil && !tcpAddr.IP.IsUnspecified()) {
		return addr.String()
	}
	host := "::1"
	if tcpAddr.IP != nil && tcpAddr.IP.To4() != nil {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port))
}
