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

func TestRunLifecycle(t *testing.T) {
	commonLis := bufconn.Listen(1024 * 1024)
	extLis := bufconn.Listen(1024 * 1024)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runWithConfigHook(ctx, []string{
			"-dial-timeout", "2s",
			"-shutdown-timeout", "2s",
		}, zap.NewNop().Sugar(), func(cfg *extended.EmbeddedConfig) {
			cfg.CommonListener = commonLis
			cfg.ExtendedListener = extLis
			cfg.CommonDialOpts = []grpc.DialOption{
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return commonLis.Dial()
				}),
			}
		})
	}()

	// Dial the running extended server and perform a real RPC before shutting down.
	dialCtx, cancelDial := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDial()
	client, err := extended.Dial(dialCtx, "bufconn",
		grpc.WithBlock(),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return extLis.Dial()
		}),
	)
	if err != nil {
		cancel()
		t.Fatalf("Dial extended server: %v", err)
	}

	req, err := extended.NewRequest(42, "hello world")
	if err != nil {
		_ = client.Close()
		cancel()
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Get(dialCtx, req)
	_ = client.Close()
	if err != nil {
		cancel()
		t.Fatalf("Get: %v", err)
	}
	if got, want := resp.GetExtra(), "42 and hello world"; got != want {
		cancel()
		t.Fatalf("got %q, want %q", got, want)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to shut down")
	}
}

func TestRunArgValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "unexpected positional arg", args: []string{"extra"}},
		{name: "non-positive dial timeout", args: []string{"-dial-timeout", "0s"}},
		{name: "non-positive shutdown timeout", args: []string{"-shutdown-timeout", "-1s"}},
		{name: "unknown flag", args: []string{"-unknown"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(context.Background(), tc.args, zap.NewNop().Sugar()); err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
		})
	}
}
