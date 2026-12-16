package litestream

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"freshrss-litestream-pass/internal/config"
	"freshrss-litestream-pass/internal/supervisor"
	"gopkg.in/yaml.v3"
)

type Replica struct {
	Type            string        `yaml:"type"`
	Bucket          string        `yaml:"bucket"`
	Path            string        `yaml:"path"`
	Endpoint        string        `yaml:"endpoint,omitempty"`
	Region          string        `yaml:"region"`
	ForcePathStyle  bool          `yaml:"force-path-style"`
	SyncInterval    time.Duration `yaml:"sync-interval"`
	MaxSyncLTXFiles int           `yaml:"max-sync-ltx-files"`
}
type DB struct {
	Path    string  `yaml:"path"`
	Replica Replica `yaml:"replica"`
}
type File struct {
	Snapshot Snapshot `yaml:"snapshot"`
	Socket   Socket   `yaml:"socket"`
	DBs      []DB     `yaml:"dbs"`
}
type Snapshot struct {
	Interval  time.Duration `yaml:"interval"`
	Retention time.Duration `yaml:"retention"`
}
type Socket struct {
	Enabled     bool   `yaml:"enabled"`
	Path        string `yaml:"path"`
	Permissions uint32 `yaml:"permissions"`
}

func NewFile(c config.Config, dbPath string) File {
	return File{Snapshot: Snapshot{c.SnapshotInterval, c.Retention}, Socket: Socket{true, "/var/run/litestream.sock", 0600}, DBs: []DB{{dbPath, Replica{Type: "s3", Bucket: c.Bucket, Path: c.Prefix + "/litestream", Endpoint: c.Endpoint, Region: c.Region, ForcePathStyle: c.PathStyle, SyncInterval: c.SyncInterval, MaxSyncLTXFiles: 0}}}}
}
func Render(c config.Config, dbPath string) ([]byte, error) {
	if !filepath.IsAbs(dbPath) || strings.Contains(dbPath, "\x00") {
		return nil, fmt.Errorf("invalid database path")
	}
	return yaml.Marshal(NewFile(c, dbPath))
}
func Write(c config.Config, dbPath, path string) error {
	b, e := Render(c, dbPath)
	if e != nil {
		return e
	}
	if filepath.Clean(path) != path || !filepath.IsAbs(path) {
		return fmt.Errorf("invalid config destination")
	}
	return os.WriteFile(path, b, 0600)
}

type Runner struct {
	Binary, ConfigPath, DBPath string
	SocketPath                 string
	Env                        []string
	Child                      *supervisor.Child
	supervisor                 supervisor.Supervisor
}

func (r *Runner) start(args ...string) error {
	if r.Binary == "" {
		r.Binary = "litestream"
	}
	c, e := r.supervisor.Start("litestream", r.Binary, args, r.Env)
	if e == nil {
		r.Child = c
	}
	return e
}
func (r *Runner) Replicate() error { return r.start("replicate", "-config", r.ConfigPath) }
func (r *Runner) Sync(ctx context.Context) error {
	if r.Binary == "" {
		r.Binary = "litestream"
	}
	socketPath := r.SocketPath
	if socketPath == "" {
		socketPath = "/var/run/litestream.sock"
	}
	if err := waitForSocket(ctx, socketPath); err != nil {
		return fmt.Errorf("wait for Litestream control socket: %w", err)
	}
	cmd := exec.CommandContext(ctx, r.Binary, "sync", "-socket", socketPath, "-wait", r.DBPath)
	cmd.Env = append([]string{}, r.Env...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail != "" {
			return fmt.Errorf("litestream sync: %w: %s", err, detail)
		}
		return fmt.Errorf("litestream sync: %w", err)
	}
	return nil
}
func waitForSocket(ctx context.Context, path string) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *Runner) Restore(ctx context.Context, out string) error {
	if r.Binary == "" {
		r.Binary = "litestream"
	}
	if out == "" || filepath.Clean(out) != out || !filepath.IsAbs(out) {
		return fmt.Errorf("invalid restore output")
	}
	if _, e := os.Lstat(out); !os.IsNotExist(e) {
		return fmt.Errorf("restore target not provably absent; refusing overwrite")
	}
	cmd := exec.CommandContext(ctx, r.Binary, "restore", "-config", r.ConfigPath, "-integrity-check", "full", "-o", out, r.DBPath)
	cmd.Env = append([]string{}, r.Env...)
	return cmd.Run()
}
func (r *Runner) Stop(ctx context.Context) error {
	if r.Child == nil {
		return nil
	}
	return r.Child.Stop(ctx, syscall.SIGINT)
}
func MarshalJSON(f File) []byte { b, _ := json.Marshal(f); return b }
