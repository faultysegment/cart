package rpc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
)

func TestAttachPTYInteractiveStreamsOutputAndExitCode(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "pty-helper.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN,
		Harness: "mock",
		Rows:    24,
		Cols:    80,
	})
	if err != nil {
		t.Fatalf("StartPTY: %v", err)
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = wPipe.Close()
	defer rPipe.Close()

	var out bytes.Buffer
	code, err := AttachPTYInteractive(ctx, client, startResp.SessionId, rPipe, &out)
	if err != nil {
		t.Fatalf("AttachPTYInteractive: %v", err)
	}
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d", code)
	}
	if !strings.Contains(out.String(), "mock harness requires no login") {
		t.Fatalf("expected mock login output, got %q", out.String())
	}
}
