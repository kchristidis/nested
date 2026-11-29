package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kchristidis/nested/lib/extended"
	"go.uber.org/zap"
)

const defaultShutdownTimeout = 5 * time.Second

func main() {
	plainLogger, err := zap.NewDevelopment()
	if err != nil {
		log.Fatalf("failed to set up logging: %v", err)
	}
	defer func() {
		_ = plainLogger.Sync()
	}()
	logger := plainLogger.Sugar()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go func() {
		select {
		case sig := <-sigCh:
			logger.Infof("Received %s, shutting down", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	if err := run(ctx, os.Args[1:], logger); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		logger.Errorf("extended-server exited with error: %v", err)
		_ = plainLogger.Sync()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, logger *zap.SugaredLogger) error {
	return runWithConfigHook(ctx, args, logger, nil)
}

func runWithConfigHook(ctx context.Context, args []string, logger *zap.SugaredLogger, hook func(*extended.EmbeddedConfig)) error {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}

	fs := flag.NewFlagSet("extended-server", flag.ContinueOnError)
	commonAddr := fs.String("common-addr", extended.DefaultCommonAddr, "TCP address for the embedded common gRPC server")
	extendedAddr := fs.String("extended-addr", extended.DefaultExtendedAddr, "TCP address for the extended gRPC server")
	dialTimeout := fs.Duration("dial-timeout", extended.DefaultDialTimeout, "timeout for connecting to the embedded common server")
	shutdownTimeout := fs.Duration("shutdown-timeout", defaultShutdownTimeout, "timeout for graceful shutdown")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if *dialTimeout <= 0 {
		return errors.New("dial-timeout must be positive")
	}
	if *shutdownTimeout <= 0 {
		return errors.New("shutdown-timeout must be positive")
	}

	cfg := extended.EmbeddedConfig{
		CommonAddr:   *commonAddr,
		ExtendedAddr: *extendedAddr,
		DialTimeout:  *dialTimeout,
		Logger:       logger,
	}
	if hook != nil {
		hook(&cfg)
	}

	srv, err := extended.StartEmbedded(ctx, cfg)
	if err != nil {
		return err
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case err, ok := <-srv.Err():
		if ok && err != nil {
			serveErr = err
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), *shutdownTimeout)
	defer cancelShutdown()

	shutdownErr := srv.Shutdown(shutdownCtx)
	if serveErr != nil {
		return serveErr
	}
	if shutdownErr != nil {
		return fmt.Errorf("graceful shutdown: %w", shutdownErr)
	}
	return nil
}
