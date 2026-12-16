package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"freshrss-litestream-pass/internal/config"
)

var ErrCorrupt = errors.New("invalid backup")

const DefaultLimit int64 = 256 << 20
const MaxEntries = 100000

type Manifest struct {
	FormatVersion   int               `json:"format_version"`
	BackupID        string            `json:"backup_id"`
	CreatedAt       time.Time         `json:"created_at"`
	InstanceID      string            `json:"instance_id"`
	User            string            `json:"user"`
	FreshRSSVersion string            `json:"freshrss_version"`
	ArchiveSize     int64             `json:"archive_size"`
	ArchiveSHA256   string            `json:"archive_sha256"`
	ContentSHA256   string            `json:"content_sha256"`
	AppliedImports  map[string]string `json:"applied_imports"`
}

// Validate must parse/lint PHP and validate the single-user SQLite configuration.
// A nil validator is deliberately rejected by Commit/Restore/Cleanup.
type Validate func(root, user string) error

type entry struct {
	Name string
	Mode int64
	Dir  bool
	Data []byte
}

func Hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func validUser(user string) bool {
	return config.SafePath(user) && !strings.Contains(user, "/") && user != "_"
}

// Included uses path-scoped rules. Extension .sqlite files and hidden files are
// intentionally retained. No suffix-wide database or hidden-file exclusion.
func Included(name, user string) bool {
	if !config.SafePath(name) || !validUser(user) {
		return false
	}
	if name != "data" && name != "extensions" && !strings.HasPrefix(name, "data/") && !strings.HasPrefix(name, "extensions/") {
		return false
	}
	for _, p := range []string{"data/cache", "data/Retry-After", "data/tokens", "data/log", "data/logs", "data/backup", "data/backups", "data/exports", "data/.litestream"} {
		if name == p || strings.HasPrefix(name, p+"/") {
			return false
		}
	}
	if strings.HasPrefix(name, "data/users/") {
		parts := strings.Split(name, "/")
		if len(parts) >= 3 && parts[2] != user {
			return false
		}
		if len(parts) >= 4 {
			base := parts[3]
			if base == "log.txt" || base == "log" || base == "logs" || base == "tokens" || base == "cache" || base == "backup" || base == "backups" || base == ".litestream" {
				return false
			}
			if base == "db.sqlite" || base == "db.sqlite-wal" || base == "db.sqlite-shm" || base == "db.sqlite-journal" || strings.HasPrefix(base, ".db.sqlite") {
				return false
			}
			// Official FreshRSS database export/rolling archive names, only in user roots.
			if strings.HasPrefix(base, "db-backup") || strings.HasPrefix(base, "db.sqlite.") || (strings.HasPrefix(base, "db-") && (strings.HasSuffix(base, ".sqlite") || strings.HasSuffix(base, ".sqlite.gz"))) {
				return false
			}
		}
	}
	return true
}
func scan(root, user string, limit int64) ([]entry, error) {
	if !validUser(user) || limit <= 0 {
		return nil, fmt.Errorf("invalid archive policy")
	}
	var out []entry
	var total int64
	for _, top := range []string{"data", "extensions"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				if top == "extensions" && full == filepath.Join(root, top) && errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			rel, e := filepath.Rel(root, full)
			if e != nil {
				return e
			}
			rel = filepath.ToSlash(rel)
			if !Included(rel, user) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			info, e := d.Info()
			if e != nil {
				return e
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return fmt.Errorf("links and special files are not allowed")
			}
			if len(out) >= MaxEntries {
				return fmt.Errorf("too many files")
			}
			item := entry{Name: rel, Mode: int64(info.Mode().Perm()), Dir: info.IsDir()}
			if !item.Dir {
				if info.Size() > limit-total {
					return fmt.Errorf("archive input exceeds limit")
				}
				// OpenRoot prevents a concurrently inserted symlink from escaping the tree.
				r, e := os.OpenRoot(root)
				if e != nil {
					return e
				}
				f, e := r.Open(rel)
				r.Close()
				if e != nil {
					return e
				}
				before, e := f.Stat()
				if e != nil {
					f.Close()
					return e
				}
				if !before.Mode().IsRegular() || !os.SameFile(info, before) {
					f.Close()
					return fmt.Errorf("file changed during scan")
				}
				item.Data, e = io.ReadAll(io.LimitReader(f, limit-total+1))
				after, se := f.Stat()
				f.Close()
				if e != nil {
					return e
				}
				if se != nil {
					return se
				}
				if int64(len(item.Data)) != info.Size() || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() || before.Mode() != after.Mode() {
					return fmt.Errorf("file changed during scan")
				}
				total += int64(len(item.Data))
				if total > limit {
					return fmt.Errorf("archive input exceeds limit")
				}
			}
			out = append(out, item)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func digest(entries []entry) string {
	h := sha256.New()
	for _, e := range entries { // JSON framing avoids path/content concatenation ambiguity.
		meta, _ := json.Marshal([]any{e.Name, e.Mode, e.Dir, len(e.Data), Hash(e.Data)})
		h.Write(meta)
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}
func Digest(root, user string, limit int64) (string, error) {
	e, err := scan(root, user, limit)
	if err != nil {
		return "", err
	}
	return digest(e), nil
}
func required(root, user string) error {
	for _, p := range []string{"data/config.php", "data/applied_migrations.txt", "data/users/" + user + "/config.php"} {
		s, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil || !s.Mode().IsRegular() || (p != "data/applied_migrations.txt" && s.Size() == 0) {
			return fmt.Errorf("missing required regular file")
		}
	}
	return nil
}
func Build(root, user string, limit int64, validate Validate) ([]byte, string, error) {
	if validate == nil {
		return nil, "", fmt.Errorf("semantic validator required")
	}
	if err := required(root, user); err != nil {
		return nil, "", err
	}
	if err := validate(root, user); err != nil {
		return nil, "", err
	}
	entries, err := scan(root, user, limit)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.Name, Mode: e.Mode, Typeflag: tar.TypeReg, Size: int64(len(e.Data)), Format: tar.FormatPAX}
		if e.Dir {
			h.Typeflag = tar.TypeDir
			h.Size = 0
		}
		if err = tw.WriteHeader(h); err != nil {
			return nil, "", err
		}
		if !e.Dir {
			if _, err = tw.Write(e.Data); err != nil {
				return nil, "", err
			}
		}
	}
	if err = tw.Close(); err != nil {
		return nil, "", err
	}
	if err = gz.Close(); err != nil {
		return nil, "", err
	}
	before := digest(entries)
	after, err := Digest(root, user, limit)
	if err != nil {
		return nil, "", err
	}
	if before != after {
		return nil, "", fmt.Errorf("file set changed during archive")
	}
	if int64(buf.Len()) > limit {
		return nil, "", fmt.Errorf("compressed archive exceeds limit")
	}
	return buf.Bytes(), before, nil
}

// Extract creates a brand new destination and never merges into existing data.
// On failure the isolated directory is left for its caller to dispose of.
func Extract(b []byte, dest, user string, limit int64) error {
	if !validUser(user) || limit <= 0 || int64(len(b)) > limit {
		return fmt.Errorf("%w: limits", ErrCorrupt)
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("%w: gzip", ErrCorrupt)
	}
	defer gz.Close()
	// Limit total tar bytes as well as payloads: prevents metadata/header bombs.
	limited := &io.LimitedReader{R: gz, N: limit + int64(MaxEntries)*1024 + 1}
	tr := tar.NewReader(limited)
	seen := map[string]bool{}
	var total int64
	type dirMode struct {
		name string
		mode fs.FileMode
	}
	var dirs []dirMode
	for n := 0; ; n++ {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return fmt.Errorf("%w: tar", ErrCorrupt)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if n >= MaxEntries || !Included(name, user) || path.Clean(name) != name || seen[name] || h.Mode < 0 || h.Mode & ^int64(0777) != 0 {
			return fmt.Errorf("%w: unsafe entry", ErrCorrupt)
		}
		seen[name] = true
		target := filepath.Join(dest, filepath.FromSlash(name))
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			return fmt.Errorf("%w: non-regular entry", ErrCorrupt)
		}
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return fmt.Errorf("%w: conflicting paths", ErrCorrupt)
		}
		if h.Typeflag == tar.TypeDir {
			if h.Size != 0 {
				return fmt.Errorf("%w: directory size", ErrCorrupt)
			}
			if err = os.MkdirAll(target, 0700); err != nil {
				return fmt.Errorf("%w: directory conflict", ErrCorrupt)
			}
			dirs = append(dirs, dirMode{target, fs.FileMode(h.Mode)})
			continue
		}
		if h.Size < 0 || h.Size > limit-total {
			return fmt.Errorf("%w: expanded size limit", ErrCorrupt)
		}
		total += h.Size
		f, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return fmt.Errorf("%w: duplicate/conflicting file", ErrCorrupt)
		}
		_, e = io.CopyN(f, tr, h.Size)
		ce := f.Close()
		if e != nil || ce != nil {
			return fmt.Errorf("%w: truncated file", ErrCorrupt)
		}
		if e = os.Chmod(target, fs.FileMode(h.Mode)); e != nil {
			return e
		}
	}
	// Consume the gzip footer so checksum/truncation errors cannot be ignored.
	if _, err = io.Copy(io.Discard, limited); err != nil {
		return fmt.Errorf("%w: gzip checksum", ErrCorrupt)
	}
	if limited.N <= 0 {
		return fmt.Errorf("%w: metadata limit", ErrCorrupt)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = os.Chmod(dirs[i].name, dirs[i].mode); err != nil {
			return err
		}
	}
	if err = required(dest, user); err != nil {
		return fmt.Errorf("%w: required files", ErrCorrupt)
	}
	return nil
}
