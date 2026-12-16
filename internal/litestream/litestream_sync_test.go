package litestream

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncUsesConfiguredYAML(t *testing.T) {
	directory := t.TempDir()
	argumentsFile := filepath.Join(directory, "arguments")
	script := filepath.Join(directory, "litestream")
	contents := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$TEST_ARGUMENTS_FILE\"\n"
	if err := os.WriteFile(script, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{
		Binary:     script,
		ConfigPath: filepath.Join(directory, "replica.yml"),
		DBPath:     filepath.Join(directory, "db.sqlite"),
		Env:        []string{"PATH=/usr/bin:/bin", "TEST_ARGUMENTS_FILE=" + argumentsFile},
	}
	if err := runner.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	arguments, err := os.ReadFile(argumentsFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "sync\n-config\n" + runner.ConfigPath + "\n-socket\n/var/run/litestream.sock\n-wait\n" + runner.DBPath + "\n"
	if strings.TrimSpace(string(arguments)) != strings.TrimSpace(want) {
		t.Fatalf("unexpected Litestream arguments:\n%s", arguments)
	}
}
