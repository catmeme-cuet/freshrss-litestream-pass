package main

import (
	"context"
	"os"
	"path/filepath"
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

func TestActivateTreeAtReplacesTreesWithExistingRollbackParent(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(t.TempDir(), "stage")
	for _, name := range []string{"data", "extensions"} {
		for _, tree := range []struct{ directory, filename, contents string }{
			{filepath.Join(root, name), "old.txt", "old"},
			{filepath.Join(stage, name), "new.txt", "new"},
		} {
			if err := os.MkdirAll(tree.directory, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tree.directory, tree.filename), []byte(tree.contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := activateTreeAt(root, stage); err != nil {
		t.Fatalf("activateTreeAt: %v", err)
	}
	for _, name := range []string{"data", "extensions"} {
		if _, err := os.Stat(filepath.Join(root, name, "new.txt")); err != nil {
			t.Fatalf("new %s tree missing: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(root, name, "old.txt")); !os.IsNotExist(err) {
			t.Fatalf("old %s tree remains: %v", name, err)
		}
	}
}

// 当扩展目录备份中途失败时, 要保住原扩展, 同时撤销已替换的 data.
func TestActivateTreeRollbackOnIncompleteBackup(t *testing.T) {
	root, stage := t.TempDir(), t.TempDir()
	for _, dir := range []string{root, stage} {
		for _, name := range []string{"data", "extensions"} {
			p := filepath.Join(dir, name)
			if err := os.Mkdir(p, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p, "value"), []byte(dir), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// copyTree 拒绝链接, 用它模拟第二个目标复制失败.
	if err := os.Symlink("value", filepath.Join(root, "extensions", "link")); err != nil {
		t.Fatal(err)
	}
	if err := activateTreeAt(root, stage); err == nil {
		t.Fatal("expected failed backup")
	}
	for _, name := range []string{"data", "extensions"} {
		content, err := os.ReadFile(filepath.Join(root, name, "value"))
		if err != nil || string(content) != root {
			t.Fatalf("lost original %s: %s, %v", name, content, err)
		}
	}
	if _, err := os.Readlink(filepath.Join(root, "extensions", "link")); err != nil {
		t.Fatal(err)
	}
}

// 旧实例可以只迁移数据, 此时保留镜像附带的扩展目录.
func TestActivateTreeWithoutStagedExtensions(t *testing.T) {
	root, stage := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(stage, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "extensions"), 0700); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(filepath.Join(root, "extensions"))
	if err != nil {
		t.Fatal(err)
	}
	if err := activateTreeAt(root, stage); err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(filepath.Join(root, "extensions"))
	if err != nil || !os.SameFile(old, current) {
		t.Error("extensions changed")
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
