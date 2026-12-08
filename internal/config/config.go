// Package config reads the settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config is every setting. Secrets are kept out of String().
type Config struct {
	BskyIdentifier  string
	BskyAppPassword string
	BskyService     string

	MastodonInstance string
	MastodonToken    string

	RunInterval     time.Duration
	PostTimeLimit   time.Duration
	CrossDelete     bool
	DeleteWindow    time.Duration
	DeletesPerCycle int
	SkipTags        []string
	MaxRetries      int
	DryRun          bool
	LogLevel        slog.Level
	DataDir         string
	HTTPTimeout     time.Duration
	MediaTimeout    time.Duration
}

// Load reads the configuration through getenv (os.Getenv in main, a map in
// tests). Every problem is reported at once.
func Load(getenv func(string) string) (*Config, error) {
	var errs []error
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	req := func(k string) string {
		v := get(k, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", k))
		}
		return v
	}
	dur := func(k, def string, min time.Duration) time.Duration {
		v := get(k, def)
		d, err := ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k, err))
			return 0
		}
		if d < min {
			errs = append(errs, fmt.Errorf("%s: %s is below the minimum %s", k, d, min))
		}
		return d
	}
	boolean := func(k string, def bool) bool {
		v := get(k, strconv.FormatBool(def))
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not true/false", k, v))
		}
		return b
	}
	integer := func(k string, def, min int) int {
		v := get(k, strconv.Itoa(def))
		n, err := strconv.Atoi(v)
		if err != nil || n < min {
			errs = append(errs, fmt.Errorf("%s: %q is not a whole number >= %d", k, v, min))
		}
		return n
	}
	baseURL := func(k, v string) string {
		u, err := url.Parse(v)
		if v != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
			errs = append(errs, fmt.Errorf("%s: %q is not an https:// URL", k, v))
		}
		return strings.TrimRight(v, "/")
	}

	c := &Config{
		BskyIdentifier:  strings.TrimPrefix(req("BSKY_IDENTIFIER"), "@"),
		BskyAppPassword: req("BSKY_APP_PASSWORD"),
		MastodonToken:   req("MASTODON_TOKEN"),
		RunInterval:     dur("RUN_INTERVAL", "5m", 30*time.Second),
		PostTimeLimit:   dur("POST_TIME_LIMIT", "12h", time.Minute),
		CrossDelete:     boolean("CROSS_DELETE", true),
		DeleteWindow:    dur("DELETE_WINDOW", "720h", time.Hour),
		SkipTags:        ParseTags(get("SKIP_TAGS", "nocrosspost")),
		MaxRetries:      integer("MAX_RETRIES", 5, 1),
		DryRun:          boolean("DRY_RUN", false),
		DataDir:         get("DATA_DIR", "/data"),
		HTTPTimeout:     dur("HTTP_TIMEOUT", "30s", time.Second),
		MediaTimeout:    dur("MEDIA_TIMEOUT", "5m", 10*time.Second),
	}
	c.DeletesPerCycle = integer("MASTODON_DELETES_PER_CYCLE", DefaultDeletes(c.RunInterval), 1)
	c.BskyService = baseURL("BSKY_SERVICE", get("BSKY_SERVICE", "https://bsky.social"))
	c.MastodonInstance = baseURL("MASTODON_INSTANCE", req("MASTODON_INSTANCE"))
	if err := c.LogLevel.UnmarshalText([]byte(get("LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("LOG_LEVEL: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// Mastodon allows 30 deletes per 30 minutes per account (rack_attack.rb,
// throttle_api_delete; unreblogs count too).
const (
	DeleteLimit  = 30
	DeletePeriod = 30 * time.Minute
)

// DefaultDeletes is the most deletes per cycle that stays within Mastodon's
// limit at this run interval: a cycle starts at most once per interval, so
// a 30-minute window holds at most DeletePeriod/interval cycles. Under a
// minute even one per cycle is too many; the runner also counts deletes
// over the last DeletePeriod and stops at DeleteLimit.
func DefaultDeletes(interval time.Duration) int {
	if interval <= 0 {
		return 1
	}
	n := int(int64(DeleteLimit) * int64(interval) / int64(DeletePeriod))
	return max(1, min(n, DeleteLimit))
}

// ParseDuration accepts a Go duration ("5m", "720h") or plain seconds
// ("300", as the old crossposter's RUN_INTERVAL).
func ParseDuration(v string) (time.Duration, error) {
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%q is neither seconds nor a duration like 5m", v)
	}
	return d, nil
}

// ParseTags splits a comma list into lower-case tags without '#'.
func ParseTags(v string) []string {
	var out []string
	for _, t := range strings.Split(v, ",") {
		t = strings.ToLower(strings.TrimLeft(strings.TrimSpace(t), "#"))
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// String describes the settings without secrets, for the start-up log.
func (c *Config) String() string {
	return fmt.Sprintf("bsky=%s service=%s mastodon=%s interval=%s post_time_limit=%s cross_delete=%t delete_window=%s deletes_per_cycle=%d skip_tags=%v max_retries=%d dry_run=%t data=%s",
		c.BskyIdentifier, c.BskyService, c.MastodonInstance, c.RunInterval, c.PostTimeLimit, c.CrossDelete,
		c.DeleteWindow, c.DeletesPerCycle, c.SkipTags, c.MaxRetries, c.DryRun, c.DataDir)
}
