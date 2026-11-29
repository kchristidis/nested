package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"time"

	"github.com/kchristidis/nested/lib/extended"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

const (
	defaultValue   = 42
	defaultExtra   = "hello world"
	defaultTimeout = 5 * time.Second
)

func main() {
	plainLogger, err := zap.NewDevelopment()
	if err != nil {
		log.Fatalf("failed to set up logging: %v", err)
	}
	defer func() {
		_ = plainLogger.Sync()
	}()
	logger := plainLogger.Sugar()

	if _, err := run(context.Background(), os.Args[1:], logger); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		logger.Errorf("extended-client failed: %v", err)
		_ = plainLogger.Sync()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, logger *zap.SugaredLogger, dialOpts ...grpc.DialOption) (*extended.Response, error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	fs := flag.NewFlagSet("extended-client", flag.ContinueOnError)
	value := fs.Int("value", defaultValue, "int32 value for common.Payload.Value")
	extra := fs.String("extra", "", fmt.Sprintf("extra string for extended mode (default %q)", defaultExtra))
	timeout := fs.Duration("timeout", defaultTimeout, "timeout for the RPC request")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: extended-client [flags] <server-addr> <common|extended>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return nil, fmt.Errorf("expected 2 arguments (<server-addr> <common|extended>), got %d", fs.NArg())
	}
	if *timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if *value < math.MinInt32 || *value > math.MaxInt32 {
		return nil, fmt.Errorf("value %d is out of int32 range", *value)
	}

	serverAddr := fs.Arg(0)
	mode := fs.Arg(1)

	extraSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "extra" {
			extraSet = true
		}
	})

	var extraVal string
	switch mode {
	case "common":
		if extraSet && *extra != "" {
			return nil, errors.New("-extra cannot be non-empty in common mode")
		}
	case "extended":
		if extraSet {
			extraVal = *extra
		} else {
			extraVal = defaultExtra
		}
	default:
		fs.Usage()
		return nil, fmt.Errorf("invalid mode %q: expected \"common\" or \"extended\"", mode)
	}

	req, err := extended.NewRequest(int32(*value), extraVal)
	if err != nil {
		return nil, err
	}

	rpcCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	client, err := extended.Dial(rpcCtx, serverAddr, dialOpts...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := client.Close(); closeErr != nil {
			logger.Warnf("Failed to close client connection: %v", closeErr)
		}
	}()

	logger.Infof("Invoking %s GET with 'common.value' set to '%d' and 'extra' set to '%s'", mode, *value, extraVal)
	resp, err := client.Get(rpcCtx, req)
	if err != nil {
		return nil, fmt.Errorf("GET failed: %w", err)
	}

	logger.Infof("GET response: %s", resp.String())
	return resp, nil
}
