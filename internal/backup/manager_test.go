package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type memoryStore struct{ objects map[string][]byte }

func (m *memoryStore) List(_ context.Context, p string) ([]string, error) {
	var out []string
	for k := range m.objects {
		if strings.HasPrefix(k, p) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}
func (m *memoryStore) Get(_ context.Context, k string, n int64) ([]byte, error) {
	b, ok := m.objects[k]
	if !ok {
		return nil, fmt.Errorf("%w", errMissing)
	}
	if int64(len(b)) > n {
		return nil, fmt.Errorf("large")
	}
	return append([]byte(nil), b...), nil
}
func (m *memoryStore) Create(_ context.Context, k string, b []byte) error {
	if _, ok := m.objects[k]; ok {
		return fmt.Errorf("exists")
	}
	m.objects[k] = append([]byte(nil), b...)
	return nil
}
func (m *memoryStore) Delete(_ context.Context, k string) error { delete(m.objects, k); return nil }

var errMissing = fmt.Errorf("missing")

func (m *memoryStore) seed(root string) error {
	for _, p := range []string{"data/config.php", "data/applied_migrations.txt", "data/users/zen/config.php"} {
		if e := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0700); e != nil {
			return e
		}
		if e := os.WriteFile(filepath.Join(root, p), []byte(p), 0600); e != nil {
			return e
		}
	}
	return nil
}
func TestCommitRestoreAndNoOp(t *testing.T) {
	root := t.TempDir()
	s := &memoryStore{objects: map[string][]byte{}}
	if e := s.seed(root); e != nil {
		t.Fatal(e)
	}
	m := &Manager{Store: s, Root: root, InstanceID: "instance", User: "zen", Version: "1", Retention: 3, Validate: func(string, string) error { return nil }}
	changed, e := m.Check(context.Background())
	if e != nil || !changed {
		t.Fatalf("commit %v %v", changed, e)
	}
	n := len(s.objects)
	changed, e = m.Check(context.Background())
	if e != nil || changed || len(s.objects) != n {
		t.Fatalf("no-op made remote requests/objects: %v %v", changed, e)
	}
	dest, v, e := m.Restore(context.Background(), t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	if v.InstanceID != "instance" {
		t.Fatal(v)
	}
	if _, e = os.Stat(filepath.Join(dest, "data/config.php")); e != nil {
		t.Fatal(e)
	}
}
func TestManifestRejectsOtherIdentity(t *testing.T) {
	m := Manager{InstanceID: "x", User: "zen", Version: "1", Retention: 1}
	v := Manifest{FormatVersion: 1, BackupID: "id", InstanceID: "y", User: "zen", FreshRSSVersion: "1"}
	if m.identity(v) {
		t.Fatal("accepted other instance")
	}
}
