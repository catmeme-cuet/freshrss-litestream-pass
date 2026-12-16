package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"freshrss-litestream-pass/internal/config"
	"freshrss-litestream-pass/internal/storage"
)

type Manager struct {
	Store                           storage.Store
	Root, InstanceID, User, Version string
	Limit                           int64
	Retention                       int
	Validate                        Validate
	AppliedImports                  map[string]string
	mu                              sync.Mutex // shared by periodic checks, shutdown and future extension imports
	lastDigest                      string
}

func (m *Manager) SetBaseline(contentDigest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if validHash(contentDigest) {
		m.lastDigest = contentDigest
	}
}

func (m *Manager) limit() int64 {
	if m.Limit > 0 {
		return m.Limit
	}
	return DefaultLimit
}
func (m *Manager) policy() error {
	if m.Validate == nil || !validUser(m.User) || m.InstanceID == "" || m.Version == "" || m.Retention < 1 {
		return fmt.Errorf("invalid backup policy or missing semantic validator")
	}
	return nil
}
func (m *Manager) identity(v Manifest) bool {
	return v.FormatVersion == 1 && v.InstanceID == m.InstanceID && v.User == m.User && v.FreshRSSVersion == m.Version && config.SafePath(v.BackupID) && !strings.Contains(v.BackupID, "/") && !v.CreatedAt.IsZero() && v.ArchiveSize > 0 && v.ArchiveSize <= m.limit() && validHash(v.ArchiveSHA256) && validHash(v.ContentSHA256)
}
func validHash(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && strings.ToLower(s) == s
}

// Check makes no S3 request at all when the successful content digest is unchanged.
// Cleanup is deliberately after commit, and cleanup failure cannot undo success.
func (m *Manager) Check(ctx context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.policy(); err != nil {
		return false, err
	}
	d, err := Digest(m.Root, m.User, m.limit())
	if err != nil {
		return false, err
	}
	if d == m.lastDigest {
		return false, nil
	}
	b, d, err := Build(m.Root, m.User, m.limit(), m.Validate)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	var suffix [8]byte
	if _, err = rand.Read(suffix[:]); err != nil {
		return false, err
	}
	id := now.Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix[:])
	v := Manifest{FormatVersion: 1, BackupID: id, CreatedAt: now, InstanceID: m.InstanceID, User: m.User, FreshRSSVersion: m.Version, ArchiveSize: int64(len(b)), ArchiveSHA256: Hash(b), ContentSHA256: d, AppliedImports: m.AppliedImports}
	if err = m.Store.Create(ctx, "backups/"+id+".tar.gz", b); err != nil {
		return false, err
	}
	read, err := m.Store.Get(ctx, "backups/"+id+".tar.gz", m.limit())
	if err != nil {
		return false, err
	}
	if len(read) != len(b) || Hash(read) != v.ArchiveSHA256 {
		return false, fmt.Errorf("archive readback mismatch")
	}
	j, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	key := "backups/" + id + ".json"
	if err = m.Store.Create(ctx, key, j); err != nil {
		return false, err
	}
	read, err = m.Store.Get(ctx, key, 1<<20)
	if err != nil {
		return false, err
	}
	if string(read) != string(j) {
		return false, fmt.Errorf("manifest readback mismatch")
	}
	m.lastDigest = d
	if err = m.cleanup(ctx); err != nil {
		slog.Warn("backup committed; cleanup deferred", "error_type", fmt.Sprintf("%T", err))
	}
	return true, nil
}

type candidate struct {
	manifest Manifest
	key      string
}

func (m *Manager) candidates(ctx context.Context) ([]candidate, error) {
	keys, err := m.Store.List(ctx, "backups/")
	if err != nil {
		return nil, err
	}
	var out []candidate
	for _, k := range keys {
		if !strings.HasPrefix(k, "backups/") || strings.Count(k, "/") != 1 || !strings.HasSuffix(k, ".json") {
			continue
		}
		b, e := m.Store.Get(ctx, k, 1<<20)
		if errors.Is(e, storage.ErrNotFound) {
			continue
		}
		if e != nil {
			return nil, e
		}
		var v Manifest
		if json.Unmarshal(b, &v) != nil || !m.identity(v) || k != "backups/"+v.BackupID+".json" {
			continue
		}
		out = append(out, candidate{v, k})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].manifest, out[j].manifest
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.BackupID > b.BackupID
		}
		return a.CreatedAt.After(b.CreatedAt)
	})
	return out, nil
}
func (m *Manager) unpack(ctx context.Context, v Manifest, dest string) error {
	b, err := m.Store.Get(ctx, "backups/"+v.BackupID+".tar.gz", m.limit())
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrTooLarge) {
		return fmt.Errorf("%w: missing/oversized archive", ErrCorrupt)
	}
	if err != nil {
		return err
	}
	if int64(len(b)) != v.ArchiveSize || Hash(b) != v.ArchiveSHA256 {
		return fmt.Errorf("%w: archive hash", ErrCorrupt)
	}
	if err = Extract(b, dest, m.User, m.limit()); err != nil {
		return err
	}
	if err = m.Validate(dest, m.User); err != nil {
		return fmt.Errorf("%w: semantic validation", ErrCorrupt)
	}
	d, err := Digest(dest, m.User, m.limit())
	if err != nil {
		return err
	}
	if d != v.ContentSHA256 {
		return fmt.Errorf("%w: content hash", ErrCorrupt)
	}
	return nil
}

// Restore never touches a live work tree. The caller owns the returned isolated
// directory; only definite content corruption permits trying an older candidate.
func (m *Manager) Restore(ctx context.Context, parent string) (string, Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.policy(); err != nil {
		return "", Manifest{}, err
	}
	candidates, err := m.candidates(ctx)
	if err != nil {
		return "", Manifest{}, err
	}
	var migrationMarker string
	for i, c := range candidates {
		holder, e := os.MkdirTemp(parent, "config-restore-")
		if e != nil {
			return "", Manifest{}, e
		}
		dest := filepath.Join(holder, "root")
		e = m.unpack(ctx, c.manifest, dest)
		if e == nil {
			markerBytes, readErr := os.ReadFile(filepath.Join(dest, "data", "applied_migrations.txt"))
			if readErr != nil {
				_ = os.RemoveAll(holder)
				return "", Manifest{}, fmt.Errorf("read migration marker: %w", readErr)
			}
			markerHash := Hash(markerBytes)
			if migrationMarker != "" && markerHash != migrationMarker {
				_ = os.RemoveAll(holder)
				return "", Manifest{}, fmt.Errorf("configuration fallback crosses a FreshRSS database migration boundary")
			}
			if migrationMarker == "" {
				migrationMarker = markerHash
			}
			m.lastDigest = c.manifest.ContentSHA256
			m.AppliedImports = c.manifest.AppliedImports
			if i > 0 {
				slog.Warn("configuration fallback selected", "backup_id", c.manifest.BackupID)
			}
			return dest, c.manifest, nil
		}
		os.RemoveAll(holder)
		if !errors.Is(e, ErrCorrupt) {
			return "", Manifest{}, e
		}
		slog.Warn("skipping corrupt configuration archive", "backup_id", c.manifest.BackupID)
	}
	return "", Manifest{}, fmt.Errorf("no valid configuration archive")
}
func (m *Manager) Cleanup(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.policy(); err != nil {
		return err
	}
	return m.cleanup(ctx)
}
func (m *Manager) cleanup(ctx context.Context) error {
	candidates, err := m.candidates(ctx)
	if err != nil {
		return err
	}
	var valid []candidate
	// Validate ALL candidates before deleting anything; transient storage errors
	// abort cleanup, never misclassify them as corrupt and reduce the safety floor.
	for _, c := range candidates {
		holder, e := os.MkdirTemp("", "backup-check-")
		if e != nil {
			return e
		}
		e = m.unpack(ctx, c.manifest, filepath.Join(holder, "root"))
		os.RemoveAll(holder)
		if e != nil {
			if errors.Is(e, ErrCorrupt) {
				continue
			}
			return e
		}
		valid = append(valid, c)
	}
	if len(valid) <= m.Retention {
		return nil
	}
	for _, c := range valid[m.Retention:] {
		if err = m.Store.Delete(ctx, c.key); err != nil {
			return err
		}
		if err = m.Store.Delete(ctx, "backups/"+c.manifest.BackupID+".tar.gz"); err != nil {
			return err
		}
	}
	return nil
}
