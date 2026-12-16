package litestream

import (
	"freshrss-litestream-pass/internal/config"
	"strings"
	"testing"
	"time"
)

func TestRender(t *testing.T) {
	c := config.Config{Bucket: "b", Prefix: "rss", Region: "us-east-1", PathStyle: true, SyncInterval: 3 * time.Hour, SnapshotInterval: 24 * time.Hour, Retention: 24 * time.Hour}
	b, e := Render(c, "/app/db.sqlite")
	if e != nil {
		t.Fatal(e)
	}
	s := string(b)
	for _, want := range []string{"rss/litestream", "force-path-style: true", "sync-interval: 3h0m0s", "enabled: true", "max-sync-ltx-files: 0"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %s", want, s)
		}
	}
	if strings.Contains(s, "SECRET") {
		t.Fatal("secret serialized")
	}
}
