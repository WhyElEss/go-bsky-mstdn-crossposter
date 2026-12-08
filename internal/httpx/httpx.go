// Package httpx holds the HTTP plumbing shared by the Bluesky and Mastodon
// clients: clients with timeouts on every phase, bounded body reads and
// rate-limit headers.
package httpx

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UserAgent identifies the program to the servers.
const UserAgent = "go-bsky-mstdn-crossposter (+https://github.com/WhyElEss/go-bsky-mstdn-crossposter)"

// MaxAPIBody caps an API (JSON) response.
const MaxAPIBody = 16 << 20

// NewClient returns a client whose every request is bounded by total, and
// whose dial, TLS and response-header phases have their own limits.
func NewClient(total time.Duration) *http.Client {
	hdr := total
	if hdr > 60*time.Second {
		hdr = 60 * time.Second
	}
	return &http.Client{
		Timeout: total,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: hdr,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   4,
			ForceAttemptHTTP2:     true,
		},
	}
}

// StatusError is a non-2xx answer.
type StatusError struct {
	Method, URL string
	Code        int
	Name        string // XRPC "error" or Mastodon "error" field
	Message     string
	RetryAfter  time.Duration // from rate-limit headers, 0 when absent
}

func (e *StatusError) Error() string {
	s := fmt.Sprintf("%s %s: HTTP %d", e.Method, e.URL, e.Code)
	if e.Name != "" {
		s += " " + e.Name
	}
	if e.Message != "" && e.Message != e.Name {
		s += ": " + e.Message
	}
	return s
}

// IsRateLimited reports whether err is an HTTP 429.
func IsRateLimited(err error) (*StatusError, bool) {
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusTooManyRequests {
		return se, true
	}
	return nil, false
}

// ReadBody reads at most max bytes and fails if the body is longer.
func ReadBody(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("response larger than %d bytes", max)
	}
	return b, nil
}

// RetryAfter reads how long to wait from Retry-After (seconds or HTTP date),
// ratelimit-reset (Bluesky) or X-RateLimit-Reset (Mastodon). A reset value
// may be a Unix time, a number of seconds or an ISO 8601 time; all are
// accepted. 0 means unknown.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			return positive(t.Sub(now))
		}
	}
	for _, k := range []string{"Ratelimit-Reset", "X-Ratelimit-Reset"} {
		v := strings.TrimSpace(h.Get(k))
		if v == "" {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			if n > 1_000_000_000 {
				return positive(time.Unix(n, 0).Sub(now))
			}
			return time.Duration(n) * time.Second
		}
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return positive(t.Sub(now))
		}
	}
	return 0
}

func positive(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}
