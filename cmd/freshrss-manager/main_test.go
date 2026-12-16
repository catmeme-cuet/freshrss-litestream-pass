package main

import (
	"context"
	"testing"
	"time"
)

func TestProcessStopIsIdempotentAfterWait(t *testing.T) {
	p, err := startProcess("exited", "/bin/sh", []string{"-c", "exit 7"}, []string{"PATH=/bin:/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		t.Fatal("child did not exit")
	}
	if err := p.stop(context.Background()); err == nil {
		t.Fatal("expected non-zero child status")
	}
	if err := p.stop(context.Background()); err == nil {
		t.Fatal("second stop should return the same result")
	}
}

func TestProcessStopTerminatesProcessGroup(t *testing.T) {
	p, err := startProcess("sleep", "/bin/sh", []string{"-c", "sleep 30"}, []string{"PATH=/bin:/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.stop(ctx)
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Fatal("child was not reaped after process-group termination")
	}
}

func TestProcessResultAfterNaturalExit(t *testing.T) {
	p, err := startProcess("success", "/bin/sh", []string{"-c", "exit 0"}, []string{"PATH=/bin:/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		t.Fatal("child did not exit")
	}
	if err := p.result(); err != nil {
		t.Fatalf("unexpected exit error: %v", err)
	}
}
