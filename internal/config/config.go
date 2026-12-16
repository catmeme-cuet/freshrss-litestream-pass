// Package config validates the public deployment contract. Empty values are not
// silently replaced by defaults (notably CRON_MIN="" disables scheduling).
package config

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Bucket, Endpoint, Region, Prefix                                         string
	AccessKey, SecretKey                                                     string
	PathStyle                                                                bool
	Mode, BaseURL, TZ, CronMin, Port, LogLevel, InstallToken                 string
	SyncInterval, SnapshotInterval, Retention, BackupInterval, RetryInterval time.Duration
	BackupRetention, Retries                                                 int
}

type Lookup func(string) (string, bool)

func Load(lookup Lookup) (Config, error) {
	var c Config
	get := func(k, fallback string) string {
		if v, ok := lookup(k); ok {
			return v
		}
		return fallback
	}
	c.Bucket = get("S3_BUCKET", "")
	c.Endpoint = get("S3_ENDPOINT", "")
	c.Region = get("S3_REGION", "us-east-1")
	c.Prefix = get("S3_PREFIX", "freshrss")
	c.AccessKey, c.SecretKey = get("AWS_ACCESS_KEY_ID", ""), get("AWS_SECRET_ACCESS_KEY", "")
	if c.Bucket == "" || strings.ContainsAny(c.Bucket, "/\\ \t\n") {
		return c, fmt.Errorf("invalid S3_BUCKET")
	}
	if c.Region == "" {
		return c, fmt.Errorf("S3_REGION is required")
	}
	if !SafePath(c.Prefix) {
		return c, fmt.Errorf("invalid S3_PREFIX")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return c, fmt.Errorf("static AWS credentials are required")
	}
	var err error
	c.PathStyle, err = strconv.ParseBool(get("S3_FORCE_PATH_STYLE", "true"))
	if err != nil {
		return c, fmt.Errorf("invalid S3_FORCE_PATH_STYLE")
	}
	if c.Endpoint != "" {
		if !validURL(c.Endpoint, true) {
			return c, fmt.Errorf("S3_ENDPOINT must be an HTTPS origin without credentials or object path")
		}
	}
	c.Mode = get("INIT_MODE", "restore")
	if c.Mode != "restore" && c.Mode != "migrate" && c.Mode != "install" {
		return c, fmt.Errorf("invalid INIT_MODE")
	}
	c.InstallToken = get("INSTALL_TOKEN", "")
	if c.Mode == "install" && len(c.InstallToken) < 24 {
		return c, fmt.Errorf("INSTALL_TOKEN must contain at least 24 characters in install mode")
	}
	c.BaseURL = get("BASE_URL", "")
	if c.BaseURL != "" && !validURL(c.BaseURL, false) {
		return c, fmt.Errorf("invalid BASE_URL")
	}
	c.TZ = get("TZ", "Asia/Shanghai")
	if _, err = time.LoadLocation(c.TZ); err != nil || c.TZ == "" {
		return c, fmt.Errorf("invalid TZ")
	}
	c.CronMin = get("CRON_MIN", "*/15")
	if !validMinute(c.CronMin) {
		return c, fmt.Errorf("invalid CRON_MIN")
	}
	c.Port = get("PORT", "8080")
	p, err := strconv.Atoi(c.Port)
	if err != nil || p < 1 || p > 65535 {
		return c, fmt.Errorf("invalid PORT")
	}
	c.LogLevel = get("LOG_LEVEL", "info")
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return c, fmt.Errorf("invalid LOG_LEVEL")
	}
	for _, item := range []struct {
		k, def string
		dst    *time.Duration
	}{
		{"LITESTREAM_SYNC_INTERVAL", "3h", &c.SyncInterval}, {"LITESTREAM_SNAPSHOT_INTERVAL", "24h", &c.SnapshotInterval},
		{"LITESTREAM_RETENTION", "24h", &c.Retention}, {"BACKUP_CHECK_INTERVAL", "15m", &c.BackupInterval}, {"RESTORE_RETRY_INTERVAL", "5s", &c.RetryInterval},
	} {
		*item.dst, err = time.ParseDuration(get(item.k, item.def))
		if err != nil || *item.dst <= 0 {
			return c, fmt.Errorf("invalid %s", item.k)
		}
	}
	c.BackupRetention, err = strconv.Atoi(get("BACKUP_RETENTION", "3"))
	if err != nil || c.BackupRetention < 1 {
		return c, fmt.Errorf("invalid BACKUP_RETENTION")
	}
	c.Retries, err = strconv.Atoi(get("RESTORE_RETRIES", "5"))
	if err != nil || c.Retries < 0 || c.Retries > 30 {
		return c, fmt.Errorf("invalid RESTORE_RETRIES (0..30)")
	}
	return c, nil
}

// SafePath deliberately rejects ambiguous names rather than normalizing them.
func SafePath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.ContainsAny(s, "\\\x00\r\n:") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
func validURL(s string, origin bool) bool {
	u, err := url.Parse(s)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Scheme == "https" || (!origin && u.Scheme == "http")) && (!origin || u.Path == "" || u.Path == "/")
}
func validMinute(s string) bool {
	if s == "" || s == "*" {
		return true
	}
	for _, term := range strings.Split(s, ",") {
		parts := strings.Split(term, "/")
		if len(parts) > 2 {
			return false
		}
		if len(parts) == 2 {
			n, e := strconv.Atoi(parts[1])
			if e != nil || n < 1 || n > 59 {
				return false
			}
		}
		if parts[0] == "*" {
			continue
		}
		r := strings.Split(parts[0], "-")
		if len(r) > 2 {
			return false
		}
		prev := -1
		for _, v := range r {
			n, e := strconv.Atoi(v)
			if e != nil || n < 0 || n > 59 || n < prev {
				return false
			}
			prev = n
		}
	}
	return true
}

// AppEnv is an allowlist, not a blacklist: official entrypoints must never
// receive storage credentials or automatic CLI installation parameters.
func (c Config) AppEnv() []string {
	return []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/var/www", "LANG=C.UTF-8", "TZ=" + c.TZ, "CRON_MIN=" + c.CronMin, "LISTEN=127.0.0.1:8081", "FRESHRSS_DOCKER_BUILD=1"}
}
func (c Config) LitestreamEnv() []string {
	return []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "AWS_ACCESS_KEY_ID=" + c.AccessKey, "AWS_SECRET_ACCESS_KEY=" + c.SecretKey, "AWS_REGION=" + c.Region}
}
