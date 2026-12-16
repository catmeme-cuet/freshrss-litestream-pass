// Command freshrss-manager owns the FreshRSS container lifecycle. Uncertain
// remote state or failed recovery stops startup rather than creating an empty database.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"freshrss-litestream-pass/internal/backup"
	"freshrss-litestream-pass/internal/bootstrap"
	"freshrss-litestream-pass/internal/config"
	"freshrss-litestream-pass/internal/health"
	"freshrss-litestream-pass/internal/litestream"
	"freshrss-litestream-pass/internal/storage"
)

const (
	appRoot       = "/var/www/FreshRSS"
	apacheAddr    = "127.0.0.1:8081"
	freshRSSVer   = "1.31.0"
	archiveLimit  = 256 << 20
	shutdownLimit = 90 * time.Second
)

type process struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func startProcess(name, bin string, args []string, env []string) (*process, error) {
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append([]string(nil), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &process{name: name, cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

func (p *process) stop(ctx context.Context) error {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	select {
	case <-p.done:
		return p.result()
	default:
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-p.done:
		return stopResult(p)
	case <-ctx.Done():
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
		return ctx.Err()
	}
}

func (p *process) result() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func stopResult(p *process) error {
	err := p.result()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGTERM {
			return nil
		}
	}
	return err
}

func verifyInitialRemote(ctx context.Context, store storage.Store, c config.Config, marker bootstrap.Marker, lsCfg, dbPath string) error {
	keys, err := store.List(ctx, "backups/")
	if err != nil {
		return err
	}
	validManifest := false
	for _, key := range keys {
		if !strings.HasPrefix(key, "backups/") || !strings.HasSuffix(key, ".json") || strings.Count(key, "/") != 1 {
			continue
		}
		data, err := store.Get(ctx, key, 1<<20)
		if err != nil {
			return err
		}
		var manifest backup.Manifest
		if json.Unmarshal(data, &manifest) != nil || manifest.FormatVersion != 1 || manifest.InstanceID != marker.InstanceID || manifest.User != marker.User || manifest.FreshRSSVersion != marker.FreshRSSVersion || key != "backups/"+manifest.BackupID+".json" {
			continue
		}
		archive, err := store.Get(ctx, "backups/"+manifest.BackupID+".tar.gz", archiveLimit)
		if err != nil {
			return err
		}
		if int64(len(archive)) != manifest.ArchiveSize || backup.Hash(archive) != manifest.ArchiveSHA256 {
			return fmt.Errorf("configuration archive readback mismatch")
		}
		validManifest = true
		break
	}
	if !validManifest {
		return fmt.Errorf("no matching configuration manifest is visible")
	}
	keys, err = store.List(ctx, "litestream/")
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		return fmt.Errorf("Litestream replica is not visible")
	}
	work, err := os.MkdirTemp("", "freshrss-verify-replica-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	out := filepath.Join(work, "db.sqlite")
	r := &litestream.Runner{Binary: "litestream", ConfigPath: lsCfg, DBPath: dbPath, Env: c.LitestreamEnv()}
	if err := r.Restore(ctx, out); err != nil {
		return fmt.Errorf("remote Litestream readback restore: %w", err)
	}
	return sqliteIntegrity(out)
}

func privateRanges() []*net.IPNet {
	values := []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "fe80::/10", "fc00::/7"}
	out := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		_, block, err := net.ParseCIDR(value)
		if err == nil {
			out = append(out, block)
		}
	}
	return out
}

func stableInstanceID(c config.Config) string {
	h := sha256.Sum256([]byte(c.Bucket + "\x00" + c.Prefix))
	return "s3-" + hex.EncodeToString(h[:8])
}

func appEnv(c config.Config) []string {
	e := append([]string(nil), c.AppEnv()...)
	e = append(e,
		"LISTEN="+apacheAddr,
		"DISABLE_UPDATE=1",
		"FRESHRSS_ENV=production",
		"ENABLE_ACCESS_LOG=1",
		"COPY_LOG_TO_SYSLOG=On",
		"COPY_SYSLOG_TO_STDERR=On",
	)
	return e
}

func apacheEnv(c config.Config) []string {
	e := appEnv(c)
	// These are the values supplied by Debian's /etc/apache2/envvars. Keeping
	// them explicit avoids passing S3 credentials to Apache/PHP.
	e = append(e,
		"APACHE_RUN_USER=www-data", "APACHE_RUN_GROUP=www-data",
		"APACHE_PID_FILE=/var/run/apache2/apache2.pid",
		"APACHE_RUN_DIR=/var/run/apache2", "APACHE_LOCK_DIR=/var/lock/apache2",
		"APACHE_LOG_DIR=/var/log/apache2", "LANG=C", "LANGUAGE=C",
	)
	return e
}

func prepareFreshRSS(c config.Config) error {
	cmd := exec.Command("/var/www/FreshRSS/Docker/entrypoint.sh", "true")
	cmd.Dir = appRoot
	cmd.Env = apacheEnv(c)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("prepare FreshRSS: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func validateArchive(root, user string) error {
	return validateArchiveAt(root, user)
}

func validateArchiveAt(root, user string) error {
	if !config.SafePath(user) || user == "_" || strings.Contains(user, "/") {
		return fmt.Errorf("invalid FreshRSS user")
	}
	for _, rel := range []string{"data/config.php", "data/users/" + user + "/config.php"} {
		if err := runQuiet("php", "-l", filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			return fmt.Errorf("invalid PHP configuration %s: %w", rel, err)
		}
	}
	migrationPath := filepath.Join(root, "data", "applied_migrations.txt")
	if st, err := os.Lstat(migrationPath); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("FreshRSS installation marker is missing")
	}
	// Include the configuration in PHP and require the exact single-user SQLite
	// shape. No PHP configuration text is emitted into the manager log.
	script := `$c=include $argv[1]; if (!is_array($c) || ($c['default_user']??'')!==$argv[2] || (($c['db']['type']??'')!=='sqlite')) exit(1);`
	if err := runQuiet("php", "-r", script, filepath.Join(root, "data/config.php"), user); err != nil {
		return fmt.Errorf("configuration is not single-user SQLite: %w", err)
	}
	return nil
}

func runQuiet(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func discoverUser() (string, error) {
	return discoverUserFrom(filepath.Join(appRoot, "data", "config.php"))
}

func discoverUserFrom(configPath string) (string, error) {
	out, err := exec.Command("php", "-r", `$c=include $argv[1]; $u=$c['default_user']??''; if (!is_string($u)||$u===''||$u==='_') exit(1); echo $u;`, configPath).Output()
	if err != nil {
		return "", fmt.Errorf("cannot read FreshRSS default user")
	}
	user := strings.TrimSpace(string(out))
	if !config.SafePath(user) || user == "_" || strings.Contains(user, "/") {
		return "", fmt.Errorf("invalid FreshRSS user")
	}
	return user, nil
}

func applyBaseURL(root, base string) error {
	if base == "" {
		return nil
	}
	configPath := filepath.Join(root, "data", "config.php")
	script := `$p=$argv[1];$c=include $p;if(!is_array($c))exit(2);$c['base_url']=$argv[2];$tmp=$p.'.tmp';$data="<?php\n return ".var_export($c,true).";\n";if(file_put_contents($tmp,$data,LOCK_EX)===false||!rename($tmp,$p))exit(3);`
	if err := runQuiet("php", "-r", script, configPath, base); err != nil {
		return fmt.Errorf("apply BASE_URL: configuration rejected")
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, current)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in activation tree")
		}
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing special file in activation tree")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		in, err := os.Open(current)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

// OverlayFS can return EXDEV when renaming an image-layer directory. Copy old
// contents to a temporary backup, whiteout the lower-layer destination, then
// rename the staged upper-layer tree into place while Apache is stopped.
func replaceDirectory(src, dst, backup string) (bool, error) {
	if _, err := os.Lstat(dst); err == nil {
		if err := copyTree(dst, backup); err != nil {
			return false, fmt.Errorf("preserve old %s: %w", dst, err)
		}
		if err := os.RemoveAll(dst); err != nil {
			return false, fmt.Errorf("remove old %s: %w", dst, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	return true, nil
}

func activateRestore(src, user, restoredDB string) error {
	if err := validateArchive(src, user); err != nil {
		return err
	}
	if restoredDB == "" || filepath.Clean(restoredDB) != restoredDB {
		return fmt.Errorf("invalid restored database path")
	}
	if _, err := os.Stat(restoredDB); err != nil {
		return fmt.Errorf("restored database is unavailable: %w", err)
	}
	stagingDB := filepath.Join(src, "data", "users", user, "db.sqlite")
	if err := os.Rename(restoredDB, stagingDB); err != nil {
		return fmt.Errorf("stage restored database: %w", err)
	}
	for _, name := range []string{"data", "extensions"} {
		srcPath := filepath.Join(src, name)
		if _, err := os.Stat(srcPath); errors.Is(err, os.ErrNotExist) && name == "extensions" {
			continue
		} else if err != nil {
			return fmt.Errorf("restored tree missing %s: %w", name, err)
		}
	}
	rollback, err := os.MkdirTemp(filepath.Dir(appRoot), "freshrss-old-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(rollback)
	activated := make([]string, 0, 2)
	for _, name := range []string{"data", "extensions"} {
		srcPath, dstPath := filepath.Join(src, name), filepath.Join(appRoot, name)
		if _, err := os.Stat(srcPath); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		backupPath := filepath.Join(rollback, name)
		if err := os.MkdirAll(filepath.Dir(backupPath), 0700); err != nil {
			return err
		}
		ok, err := replaceDirectory(srcPath, dstPath, backupPath)
		if err != nil {
			for i := len(activated) - 1; i >= 0; i-- {
				name := activated[i]
				dst := filepath.Join(appRoot, name)
				_ = os.RemoveAll(dst)
				backup := filepath.Join(rollback, name)
				if _, statErr := os.Lstat(backup); statErr == nil {
					_ = os.Rename(backup, dst)
				}
			}
			return fmt.Errorf("activate %s: %w", name, err)
		}
		if ok {
			activated = append(activated, name)
		}
	}
	return nil
}

func sqliteIntegrity(path string) error {
	out, err := exec.Command("sqlite3", "-readonly", path, "PRAGMA integrity_check;").Output()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		return fmt.Errorf("SQLite integrity check failed")
	}
	return nil
}

func restoreDatabase(ctx context.Context, c config.Config, user, work, outputDir string) (string, error) {
	if err := os.MkdirAll(work, 0700); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(work, "litestream.yml")
	dbPath := filepath.Join(appRoot, "data", "users", user, "db.sqlite")
	if err := litestream.Write(c, dbPath, cfgPath); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(outputDir, "data", "users", user), 0700); err != nil {
		return "", err
	}
	out := filepath.Join(outputDir, "data", "users", user, ".db.sqlite.restored")
	r := &litestream.Runner{Binary: "litestream", ConfigPath: cfgPath, DBPath: dbPath, Env: c.LitestreamEnv()}
	if err := r.Restore(ctx, out); err != nil {
		return "", fmt.Errorf("Litestream restore: %w", err)
	}
	if err := sqliteIntegrity(out); err != nil {
		return "", err
	}
	return out, nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("manager stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	ctx, stop := signalContext()
	defer stop()

	h, err := health.NewWithExternal("http://"+apacheAddr, cfg.BaseURL)
	if err != nil {
		return err
	}
	h.Listen = ":" + cfg.Port
	h.InstallAllowed = privateRanges()
	h.InstallToken = cfg.InstallToken
	serveErr := make(chan error, 1)
	go func() { serveErr <- h.Serve() }()
	defer func() { _ = h.Shutdown(context.Background()) }()

	store := storage.New(cfg)
	var state bootstrap.State
	check := func(context.Context) error {
		var e error
		state, e = bootstrap.Inspect(ctx, store, cfg.Prefix)
		return e
	}
	if err := bootstrap.Retry(ctx, cfg.Retries, cfg.RetryInterval, check); err != nil {
		return remainInMaintenance(ctx, logger, h, serveErr, fmt.Errorf("remote state inspection: %w", err))
	}
	action, err := bootstrap.Decide(cfg.Mode, state)
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	var runErr error
	switch action {
	case bootstrap.Migrate:
		runErr = runMigrate(ctx, logger, h, cfg, store, serveErr)
	case bootstrap.Install:
		runErr = runInstall(ctx, logger, h, cfg, store, serveErr)
	default:
		runErr = runRestore(ctx, logger, h, cfg, store, state, serveErr)
	}
	if runErr != nil && ctx.Err() == nil {
		return remainInMaintenance(ctx, logger, h, serveErr, runErr)
	}
	return runErr
}

func remainInMaintenance(ctx context.Context, logger *slog.Logger, h *health.Server, serveErr <-chan error, cause error) error {
	h.SetState(health.Maintenance)
	logger.Error("FreshRSS entered maintenance mode", "error", cause)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("health server failed in maintenance: %w", err)
			}
		}
	}
}

func fetchBootstrap(ctx context.Context, store storage.Store, dest string) error {
	keys, err := store.List(ctx, "bootstrap/")
	if err != nil {
		return err
	}
	found := false
	for _, key := range keys {
		if !strings.HasPrefix(key, "bootstrap/") {
			continue
		}
		rel := strings.TrimPrefix(key, "bootstrap/")
		if !config.SafePath(rel) || strings.HasSuffix(rel, "/") {
			continue
		}
		found = true
		full := filepath.Join(dest, filepath.FromSlash(rel))
		r, err := filepath.Rel(dest, full)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe bootstrap path")
		}
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			return err
		}
		data, err := store.Get(ctx, key, archiveLimit)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if !found {
		return fmt.Errorf("bootstrap source missing")
	}
	return nil
}

func activateTree(stage string) error {
	if _, err := os.Stat(filepath.Join(stage, "data")); err != nil {
		return fmt.Errorf("bootstrap data missing: %w", err)
	}
	rollback, err := os.MkdirTemp(filepath.Dir(appRoot), "freshrss-old-")
	if err != nil {
		return err
	}
	if err = os.Remove(rollback); err != nil {
		return err
	}
	moved := make([]string, 0, 2)
	for _, name := range []string{"data", "extensions"} {
		src, dst := filepath.Join(stage, name), filepath.Join(appRoot, name)
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dst); err == nil {
			old := filepath.Join(rollback, name)
			if err = os.Rename(dst, old); err != nil {
				return err
			}
			moved = append(moved, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = os.Rename(src, dst); err != nil {
			for _, oldName := range moved {
				_ = os.Rename(filepath.Join(rollback, oldName), filepath.Join(appRoot, oldName))
			}
			return fmt.Errorf("activate %s: %w", name, err)
		}
	}
	_ = os.RemoveAll(rollback)
	return nil
}

func runMigrate(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, store storage.Store, serveErr <-chan error) error {
	work, err := os.MkdirTemp(filepath.Dir(appRoot), "freshrss-migrate-")
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	defer os.RemoveAll(work)
	stage := filepath.Join(work, "stage")
	if err := os.MkdirAll(stage, 0700); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := fetchBootstrap(ctx, store, stage); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	user, err := discoverUserFrom(filepath.Join(stage, "data", "config.php"))
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := validateArchiveAt(stage, user); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := sqliteIntegrity(filepath.Join(stage, "data", "users", user, "db.sqlite")); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := applyBaseURL(stage, c.BaseURL); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := activateTree(stage); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	return runInstalled(ctx, logger, h, c, store, user, serveErr)
}

func runInstalled(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, store storage.Store, user string, serveErr <-chan error) error {
	if err := prepareFreshRSS(c); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	work, err := os.MkdirTemp("", "freshrss-manager-")
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	defer os.RemoveAll(work)
	lsCfg := filepath.Join(work, "litestream.yml")
	dbPath := filepath.Join(appRoot, "data", "users", user, "db.sqlite")
	if err := litestream.Write(c, dbPath, lsCfg); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	ls, err := startProcess("litestream", "litestream", []string{"replicate", "-config", lsCfg}, c.LitestreamEnv())
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := (&litestream.Runner{Binary: "litestream", ConfigPath: lsCfg, DBPath: dbPath, Env: c.LitestreamEnv()}).Sync(ctx); err != nil {
		_ = ls.stop(context.Background())
		h.SetState(health.Maintenance)
		return fmt.Errorf("initial Litestream sync: %w", err)
	}
	bm := &backup.Manager{Store: store, Root: appRoot, InstanceID: stableInstanceID(c), User: user, Version: freshRSSVer, Limit: archiveLimit, Retention: c.BackupRetention, Validate: validateArchive}
	if _, err := bm.Check(ctx); err != nil {
		_ = ls.stop(context.Background())
		h.SetState(health.Maintenance)
		return fmt.Errorf("initial configuration backup: %w", err)
	}
	marker := bootstrap.Marker{FormatVersion: 1, InstanceID: stableInstanceID(c), InitializedAt: time.Now().UTC(), User: user, FreshRSSVersion: freshRSSVer, Prefix: c.Prefix, ReplicaPath: "litestream"}
	if err := bootstrap.CommitMarker(ctx, store, marker, func(ctx context.Context) error {
		return verifyInitialRemote(ctx, store, c, marker, lsCfg, dbPath)
	}); err != nil {
		_ = ls.stop(context.Background())
		h.SetState(health.Maintenance)
		return err
	}
	apache, err := startProcess("apache", "/bin/sh", []string{"-c", ". /etc/apache2/envvars; exec apache2 -D FOREGROUND"}, apacheEnv(c))
	if err != nil {
		_ = ls.stop(context.Background())
		h.SetState(health.Maintenance)
		return err
	}
	h.SetState(health.Running)
	logger.Info("FreshRSS migration committed", "user", user)
	return runRuntime(ctx, logger, h, c, user, ls, apache, lsCfg, serveErr, "")
}

func runInstall(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, store storage.Store, serveErr <-chan error) error {
	if err := prepareFreshRSS(c); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	h.SetState(health.Installing)
	apache, err := startProcess("apache", "/bin/sh", []string{"-c", ". /etc/apache2/envvars; exec apache2 -D FOREGROUND"}, apacheEnv(c))
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	defer apache.stop(context.Background())

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
		case <-apache.done:
			h.SetState(health.Maintenance)
			return fmt.Errorf("apache exited during install: %w", apache.result())
		case <-time.After(time.Second):
			if _, err := os.Stat(filepath.Join(appRoot, "data", "applied_migrations.txt")); err != nil {
				continue
			}
			// FreshRSS creates this marker only when the user completes step 5.
			if _, err := os.Stat(filepath.Join(appRoot, "data", "applied_migrations.txt")); err != nil {
				continue
			}
			user, err := discoverUser()
			if err != nil {
				continue
			}
			h.SetState(health.Maintenance)
			stopCtx, stopCancel := context.WithTimeout(ctx, 10*time.Second)
			err = apache.stop(stopCtx)
			stopCancel()
			if err != nil {
				return fmt.Errorf("stop installer Apache: %w", err)
			}
			if err := validateArchive(appRoot, user); err != nil {
				return fmt.Errorf("validate completed installation: %w", err)
			}
			return finalizeNewInstall(ctx, logger, h, c, store, user, apache, serveErr)
		}
	}
}

func finalizeNewInstall(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, store storage.Store, user string, apache *process, serveErr <-chan error) error {
	if err := prepareFreshRSS(c); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	// The Web installer has completed its final request; stop Apache before
	// validating and snapshotting so no PHP request can still change the DB.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := apache.stop(stopCtx); err != nil {
		stopCancel()
		h.SetState(health.Maintenance)
		return fmt.Errorf("stop installer Apache: %w", err)
	}
	stopCancel()
	if err := applyBaseURL(appRoot, c.BaseURL); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := validateArchiveAt(appRoot, user); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := sqliteIntegrity(filepath.Join(appRoot, "data", "users", user, "db.sqlite")); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	work, err := os.MkdirTemp("", "freshrss-manager-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	lsCfg := filepath.Join(work, "litestream.yml")
	dbPath := filepath.Join(appRoot, "data", "users", user, "db.sqlite")
	if err := litestream.Write(c, dbPath, lsCfg); err != nil {
		return err
	}
	ls, err := startProcess("litestream", "litestream", []string{"replicate", "-config", lsCfg}, c.LitestreamEnv())
	if err != nil {
		return err
	}
	defer ls.stop(context.Background())
	if err := (&litestream.Runner{Binary: "litestream", ConfigPath: lsCfg, DBPath: dbPath, Env: c.LitestreamEnv()}).Sync(ctx); err != nil {
		h.SetState(health.Maintenance)
		return fmt.Errorf("initial Litestream sync: %w", err)
	}
	bm := &backup.Manager{Store: store, Root: appRoot, InstanceID: stableInstanceID(c), User: user, Version: freshRSSVer, Limit: archiveLimit, Retention: c.BackupRetention, Validate: validateArchive}
	if _, err := bm.Check(ctx); err != nil {
		h.SetState(health.Maintenance)
		return fmt.Errorf("initial configuration backup: %w", err)
	}
	marker := bootstrap.Marker{FormatVersion: 1, InstanceID: stableInstanceID(c), InitializedAt: time.Now().UTC(), User: user, FreshRSSVersion: freshRSSVer, Prefix: c.Prefix, ReplicaPath: "litestream"}
	if err := bootstrap.CommitMarker(ctx, store, marker, func(ctx context.Context) error {
		return verifyInitialRemote(ctx, store, c, marker, lsCfg, dbPath)
	}); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	apache, err = startProcess("apache", "/bin/sh", []string{"-c", ". /etc/apache2/envvars; exec apache2 -D FOREGROUND"}, apacheEnv(c))
	if err != nil {
		_ = ls.stop(context.Background())
		h.SetState(health.Maintenance)
		return err
	}
	h.SetState(health.Running)
	logger.Info("FreshRSS install committed", "user", user)
	return runRuntime(ctx, logger, h, c, user, ls, apache, lsCfg, serveErr, "")
}

func runRestore(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, store storage.Store, state bootstrap.State, serveErr <-chan error) error {
	if state.Marker == nil {
		h.SetState(health.Maintenance)
		return fmt.Errorf("restore requires initialized marker")
	}
	if state.Marker.FreshRSSVersion != freshRSSVer {
		h.SetState(health.Maintenance)
		return fmt.Errorf("remote FreshRSS version %q is incompatible with image version %q", state.Marker.FreshRSSVersion, freshRSSVer)
	}
	user := state.Marker.User
	work, err := os.MkdirTemp(filepath.Dir(appRoot), "freshrss-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	bm := &backup.Manager{Store: store, Root: appRoot, InstanceID: state.Marker.InstanceID, User: user, Version: state.Marker.FreshRSSVersion, Limit: archiveLimit, Retention: c.BackupRetention, Validate: validateArchive}
	tree, manifest, err := bm.Restore(ctx, work)
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	_ = manifest
	// The archive contains configuration/files; the Litestream replica supplies
	// the SQLite database. Both are activated only after both checks pass.
	db, err := restoreDatabase(ctx, c, user, filepath.Join(work, "db"), tree)
	if err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := activateRestore(tree, user, db); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	if err := prepareFreshRSS(c); err != nil {
		h.SetState(health.Maintenance)
		return err
	}
	lsCfg := filepath.Join(work, "litestream.yml")
	if err := litestream.Write(c, filepath.Join(appRoot, "data/users", user, "db.sqlite"), lsCfg); err != nil {
		return err
	}
	ls, err := startProcess("litestream", "litestream", []string{"replicate", "-config", lsCfg}, c.LitestreamEnv())
	if err != nil {
		return err
	}
	apache, err := startProcess("apache", "/bin/sh", []string{"-c", ". /etc/apache2/envvars; exec apache2 -D FOREGROUND"}, apacheEnv(c))
	if err != nil {
		_ = ls.stop(context.Background())
		return err
	}
	h.SetState(health.Running)
	logger.Info("FreshRSS restored", "user", user, "backup_id", manifest.BackupID)
	return runRuntime(ctx, logger, h, c, user, ls, apache, lsCfg, serveErr, manifest.ContentSHA256)
}

func runRuntime(ctx context.Context, logger *slog.Logger, h *health.Server, c config.Config, user string, ls, apache *process, lsCfg string, serveErr <-chan error, baseline string) error {
	var cron *process
	if c.CronMin != "" {
		var err error
		cron, err = startProcess("cron", "cron", []string{"-f"}, appEnv(c))
		if err != nil {
			h.SetState(health.Maintenance)
			return err
		}
	}
	defer func() {
		_ = cron.stop(context.Background())
		_ = apache.stop(context.Background())
		_ = ls.stop(context.Background())
	}()
	bm := &backup.Manager{Store: storage.New(c), Root: appRoot, InstanceID: stableInstanceID(c), User: user, Version: freshRSSVer, Limit: archiveLimit, Retention: c.BackupRetention, Validate: validateArchive}
	bm.SetBaseline(baseline)
	ticker := time.NewTicker(c.BackupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			h.SetState(health.Stopping)
			shutdown, cancel := context.WithTimeout(context.Background(), shutdownLimit)
			defer cancel()
			var stopErr error
			if cron != nil {
				stopErr = errors.Join(stopErr, cron.stop(shutdown))
			}
			stopErr = errors.Join(stopErr, apache.stop(shutdown))
			if stopErr != nil {
				logger.Error("failed to stop FreshRSS writers", "error", stopErr)
				return stopErr
			}
			if _, err := bm.Check(shutdown); err != nil {
				logger.Error("final configuration backup failed", "error", err)
				return fmt.Errorf("final configuration backup unconfirmed: %w", err)
			}
			if err := (&litestream.Runner{Binary: "litestream", ConfigPath: lsCfg, DBPath: filepath.Join(appRoot, "data/users", user, "db.sqlite"), Env: c.LitestreamEnv()}).Sync(shutdown); err != nil {
				logger.Error("final Litestream sync failed", "error", err)
				_ = ls.stop(shutdown)
				return fmt.Errorf("final Litestream sync unconfirmed: %w", err)
			}
			if err := ls.stop(shutdown); err != nil {
				return fmt.Errorf("stop Litestream: %w", err)
			}
			return nil
		case <-ls.done:
			h.SetState(health.Maintenance)
			return fmt.Errorf("litestream exited: %w", ls.result())
		case <-apache.done:
			h.SetState(health.Maintenance)
			return fmt.Errorf("apache exited: %w", apache.result())
		case <-cronDone(cron):
			h.SetState(health.Maintenance)
			return fmt.Errorf("cron exited: %w", cron.result())
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				h.SetState(health.Maintenance)
				return fmt.Errorf("health server exited: %w", err)
			}
		case <-ticker.C:
			if _, err := bm.Check(ctx); err != nil {
				logger.Warn("configuration backup failed", "error", err)
			}
		}
	}
}

func cronDone(p *process) <-chan struct{} {
	if p == nil {
		ch := make(chan struct{})
		return ch
	}
	return p.done
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

var _ = json.Valid
