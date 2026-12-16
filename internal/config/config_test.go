package config

import "testing"

func env(values map[string]string) Lookup {
	return func(k string) (string, bool) { v, ok := values[k]; return v, ok }
}

func TestDefaultsAndExplicitEmptyCron(t *testing.T) {
	values := map[string]string{"S3_BUCKET": "bucket", "AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "b"}
	c, err := Load(env(values))
	if err != nil {
		t.Fatal(err)
	}
	if c.Prefix != "freshrss" || c.Port != "8080" || c.CronMin != "*/15" {
		t.Fatalf("defaults: %+v", c)
	}
	values["CRON_MIN"] = ""
	c, err = Load(env(values))
	if err != nil {
		t.Fatal(err)
	}
	if c.CronMin != "" {
		t.Fatalf("explicit empty cron should disable scheduling, got %q", c.CronMin)
	}
}

func TestUnsafePrefixAndEndpoint(t *testing.T) {
	base := map[string]string{"S3_BUCKET": "bucket", "AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "b"}
	for _, v := range []string{"../x", "a/../b", "/x", "a\\b", "a:b"} {
		base["S3_PREFIX"] = v
		if _, err := Load(env(base)); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
	base["S3_PREFIX"], base["S3_ENDPOINT"] = "x", "https://user:pass@example/a"
	if _, err := Load(env(base)); err == nil {
		t.Fatal("accepted endpoint credentials/path")
	}
}

func TestSafePath(t *testing.T) {
	for _, v := range []string{"", ".", "..", "a//b", "a/../b", "/a", "a\\b"} {
		if SafePath(v) {
			t.Errorf("safe %q", v)
		}
	}
	if !SafePath("a/b") {
		t.Fatal("expected safe")
	}
}
