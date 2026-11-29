package main

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/kchristidis/nested/lib/extended"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

func TestRunEndToEnd(t *testing.T) {
	commonLis := bufconn.Listen(1024 * 1024)
	extLis := bufconn.Listen(1024 * 1024)

	srv, err := extended.StartEmbedded(context.Background(), extended.EmbeddedConfig{
		CommonListener:   commonLis,
		ExtendedListener: extLis,
		CommonDialOpts: []grpc.DialOption{
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return commonLis.Dial()
			}),
		},
	})
	if err != nil {
		t.Fatalf("StartEmbedded: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	dialOpt := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return extLis.Dial()
	})
	logger := zap.NewNop().Sugar()

	t.Run("default common mode", func(t *testing.T) {
		resp, err := run(context.Background(), []string{"bufconn", "common"}, logger, dialOpt)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if resp.GetCommon() == nil || resp.GetCommon().GetValue() != 42 {
			t.Fatalf("unexpected response: %v", resp)
		}
	})

	t.Run("default extended mode", func(t *testing.T) {
		resp, err := run(context.Background(), []string{"bufconn", "extended"}, logger, dialOpt)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got, want := resp.GetExtra(), "42 and hello world"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("custom value and extra", func(t *testing.T) {
		resp, err := run(context.Background(), []string{"-value", "99", "-extra", "custom", "bufconn", "extended"}, logger, dialOpt)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got, want := resp.GetExtra(), "99 and custom"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("negative value in common mode", func(t *testing.T) {
		resp, err := run(context.Background(), []string{"-value", "-5", "bufconn", "common"}, logger, dialOpt)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if resp.GetCommon() == nil || resp.GetCommon().GetValue() != -5 {
			t.Fatalf("unexpected response: %v", resp)
		}
	})
}

func TestRunValidationAndUnreachable(t *testing.T) {
	logger := zap.NewNop().Sugar()

	tests := []struct {
		name string
		args []string
	}{
		{name: "no args", args: nil},
		{name: "missing mode", args: []string{"127.0.0.1:5052"}},
		{name: "too many args", args: []string{"127.0.0.1:5052", "common", "extra"}},
		{name: "invalid mode", args: []string{"127.0.0.1:5052", "bogus"}},
		{name: "extra flag with common mode", args: []string{"-extra", "nope", "127.0.0.1:5052", "common"}},
		{name: "non-positive timeout", args: []string{"-timeout", "0s", "127.0.0.1:5052", "common"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := run(context.Background(), tc.args, logger); err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
		})
	}

	// Verify an unreachable server returns an error cleanly (no nil response dereference).
	closedLis := bufconn.Listen(1024)
	_ = closedLis.Close()
	dialClosed := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return closedLis.Dial()
	})
	if _, err := run(context.Background(), []string{"-timeout", "1s", "bufconn", "extended"}, logger, dialClosed); err == nil {
		t.Fatal("expected error when dialing unreachable server")
	}
}
