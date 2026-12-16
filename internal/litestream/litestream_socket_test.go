package litestream

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitForSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "litestream.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForSocket(ctx, path); err != nil {
		t.Fatalf("waitForSocket: %v", err)
	}
}

func TestWaitForSocketRespectsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := waitForSocket(ctx, filepath.Join(t.TempDir(), "missing.sock")); err == nil {
		t.Fatal("expected context timeout")
	}
}
