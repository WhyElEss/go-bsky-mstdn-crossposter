package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRetryAfter(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		k, v string
		want time.Duration
	}{
		{"Retry-After", "120", 2 * time.Minute},
		{"Ratelimit-Reset", "1800000060", time.Minute},
		{"X-RateLimit-Reset", now.Add(5 * time.Minute).UTC().Format(time.RFC3339), 5 * time.Minute},
		{"X-RateLimit-Reset", "30", 30 * time.Second},
		{"Ratelimit-Reset", "1700000000", 0}, // in the past
	}
	for _, c := range cases {
		h := http.Header{}
		h.Set(c.k, c.v)
		if got := RetryAfter(h, now); got != c.want {
			t.Errorf("%s=%s: got %v want %v", c.k, c.v, got, c.want)
		}
	}
	if RetryAfter(http.Header{}, now) != 0 {
		t.Error("no header should give 0")
	}
}

func TestReadBodyLimit(t *testing.T) {
	if _, err := ReadBody(strings.NewReader("12345"), 4); err == nil {
		t.Fatal("want error for body over limit")
	}
	if b, err := ReadBody(strings.NewReader("1234"), 4); err != nil || string(b) != "1234" {
		t.Fatalf("got %q %v", b, err)
	}
}

// Finding 9: a server that never answers must not hang the caller.
func TestClientTimesOut(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	c := NewClient(200 * time.Millisecond)
	req, _ := http.NewRequestWithContext(context.Background(), "GET", srv.URL, nil)
	start := time.Now()
	_, err := c.Do(req)
	if err == nil {
		t.Fatal("want timeout error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}
