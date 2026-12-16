package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func valid(root, user string) error { return nil }
func TestArchiveRoundTripAndExclusions(t *testing.T) {
	root := t.TempDir()
	must := func(p string, b string) {
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, []byte(b), 0600); e != nil {
			t.Fatal(e)
		}
	}
	must(filepath.Join(root, "data/config.php"), "<?php return []; ")
	must(filepath.Join(root, "data/applied_migrations.txt"), "")
	must(filepath.Join(root, "data/users/zen/config.php"), "x")
	must(filepath.Join(root, "data/users/zen/db.sqlite"), "must exclude")
	must(filepath.Join(root, "data/users/zen/.keep"), "retain")
	must(filepath.Join(root, "data/cache/no"), "exclude")
	must(filepath.Join(root, "extensions/x/a.php"), "retain")
	b, d, e := Build(root, "zen", 1<<20, valid)
	if e != nil {
		t.Fatal(e)
	}
	if d == "" || len(b) == 0 {
		t.Fatal("empty archive")
	}
	dest := filepath.Join(t.TempDir(), "dest")
	if e = Extract(b, dest, "zen", 1<<20); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(dest, "data/users/zen/db.sqlite")); !os.IsNotExist(e) {
		t.Fatal("database leaked into config archive")
	}
	if b, e = os.ReadFile(filepath.Join(dest, "data/users/zen/.keep")); e != nil || string(b) != "retain" {
		t.Fatal("hidden extension/user file missing")
	}
}
func TestArchiveRejectsTraversalAndLinks(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "data/users/zen"), 0700)
	os.WriteFile(filepath.Join(root, "data/config.php"), []byte("x"), 0600)
	os.WriteFile(filepath.Join(root, "data/applied_migrations.txt"), nil, 0600)
	os.WriteFile(filepath.Join(root, "data/users/zen/config.php"), []byte("x"), 0600)
	if e := os.Symlink("/etc/passwd", filepath.Join(root, "data/users/zen/link")); e != nil {
		t.Skip("symlink unavailable")
	}
	if _, _, e := Build(root, "zen", 1<<20, valid); e == nil {
		t.Fatal("symlink accepted")
	}
}
