// Package supervisor owns each child's single Wait and process group.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type Child struct {
	Name string
	Cmd  *exec.Cmd
	Env  []string
	done chan struct{}
	err  error // published by closing done
}

func (c *Child) Done() <-chan struct{} { return c.done }
func (c *Child) Wait() error           { <-c.done; return c.err }
func (c *Child) Signal(sig syscall.Signal) error {
	select {
	case <-c.done:
		return nil
	default:
	}
	return syscall.Kill(-c.Cmd.Process.Pid, sig)
}
func (c *Child) Stop(ctx context.Context, sig syscall.Signal) error {
	_ = c.Signal(sig)
	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
		_ = c.Signal(syscall.SIGKILL)
		// The reaper remains the sole owner of Wait, even after a timeout.
		return ctx.Err()
	}
}

type Supervisor struct {
	mu       sync.Mutex
	children map[string]*Child
	stopping bool
}

func (s *Supervisor) Start(name, bin string, args []string, env []string) (*Child, error) {
	return s.StartIn(name, bin, args, env, "")
}
func (s *Supervisor) StartIn(name, bin string, args []string, env []string, dir string) (*Child, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return nil, fmt.Errorf("supervisor stopping")
	}
	if old := s.children[name]; old != nil {
		select {
		case <-old.done:
		default:
			return nil, fmt.Errorf("child %q already running", name)
		}
	}
	cmd := exec.Command(bin, args...)
	// A non-nil empty environment must never inherit manager secrets.
	cmd.Env = append([]string{}, env...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Child output may contain PHP configuration or endpoint errors. Do not send
	// raw output into public logs; the owner logs sanitized lifecycle events.
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Child{Name: name, Cmd: cmd, Env: append([]string{}, env...), done: make(chan struct{})}
	if s.children == nil {
		s.children = make(map[string]*Child)
	}
	s.children[name] = c
	go func() { c.err = cmd.Wait(); close(c.done) }()
	return c, nil
}
func (s *Supervisor) Wait(c *Child) error {
	if c == nil {
		return nil
	}
	return c.Wait()
}
func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	children := make([]*Child, 0, len(s.children))
	for _, c := range s.children {
		children = append(children, c)
	}
	s.mu.Unlock()
	for _, c := range children {
		_ = c.Signal(syscall.SIGTERM)
	}
	var result error
	for _, c := range children {
		result = errors.Join(result, c.Stop(ctx, syscall.SIGTERM))
	}
	return result
}
func Exponential(attempt int, base time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 30 {
		attempt = 30
	}
	const max = time.Duration(1<<63 - 1)
	factor := time.Duration(1 << attempt)
	if base > max/factor {
		return max
	}
	return base * factor
}
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// Keep os.Interrupt callers source-compatible with Child.Stop's SIGINT usage.
var _ os.Signal = syscall.SIGINT
