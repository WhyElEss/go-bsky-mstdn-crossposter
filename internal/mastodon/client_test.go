package mastodon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
)

func TestPostStatusSendsFieldsAndIdempotencyKey(t *testing.T) {
	var got *http.Request
	var form map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got, form = r, r.PostForm
		io.WriteString(w, `{"id":"111","url":"https://m.example/@me/111"}`)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Token: "tok", HTTP: srv.Client()}
	st, err := c.PostStatus(context.Background(), NewStatus{Text: "привет", MediaIDs: []string{"a", "b"}, InReplyTo: "9",
		Visibility: "private", Language: "ru", Sensitive: true}, "key-1")
	if err != nil || st.ID != "111" || st.URL == "" {
		t.Fatalf("%+v %v", st, err)
	}
	if got.Header.Get("Idempotency-Key") != "key-1" || got.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("headers %v", got.Header)
	}
	want := map[string]string{"status": "привет", "in_reply_to_id": "9", "visibility": "private", "language": "ru", "sensitive": "true"}
	for k, v := range want {
		if form[k][0] != v {
			t.Errorf("%s = %v, want %s", k, form[k], v)
		}
	}
	if len(form["media_ids[]"]) != 2 {
		t.Errorf("media_ids %v", form["media_ids[]"])
	}
}

func TestDeleteNotFoundAndRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/statuses/gone" {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"Record not found"}`)
			return
		}
		w.Header().Set("X-RateLimit-Reset", time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339))
		w.WriteHeader(429)
		io.WriteString(w, `{"error":"Too many requests"}`)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	if err := c.Delete(context.Background(), "gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	err := c.Delete(context.Background(), "x")
	se, ok := httpx.IsRateLimited(err)
	if !ok || se.RetryAfter < 9*time.Minute {
		t.Fatalf("want 429 with retry, got %v", err)
	}
}

func TestUploadWaitsForProcessing(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v2/media":
			f, h, err := r.FormFile("file")
			if err != nil || h.Header.Get("Content-Type") != "video/mp4" || r.FormValue("description") != "alt text" {
				w.WriteHeader(422)
				return
			}
			b, _ := io.ReadAll(f)
			if string(b) != "VIDEO" {
				w.WriteHeader(422)
				return
			}
			w.WriteHeader(202)
			io.WriteString(w, `{"id":"m1","url":null}`)
		case r.URL.Path == "/api/v1/media/m1":
			if polls.Add(1) < 3 {
				w.WriteHeader(206)
				io.WriteString(w, `{"id":"m1","url":null}`)
				return
			}
			io.WriteString(w, `{"id":"m1","url":"https://x"}`)
		}
	}))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "v.mp4")
	os.WriteFile(p, []byte("VIDEO"), 0o600)
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Media: srv.Client(), Poll: 10 * time.Millisecond}
	id, err := c.Upload(context.Background(), p, "video/mp4", "alt text")
	if err != nil || id != "m1" || polls.Load() != 3 {
		t.Fatalf("id %q err %v polls %d", id, err, polls.Load())
	}
}

func TestLimitsFromInstance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"configuration": map[string]any{
			"statuses":          map[string]any{"max_characters": 1000, "characters_reserved_per_url": 23, "max_media_attachments": 4},
			"media_attachments": map[string]any{"image_size_limit": 10, "video_size_limit": 20, "description_limit": 1500},
		}})
	}))
	defer srv.Close()
	l, err := (&Client{Base: srv.URL, HTTP: srv.Client()}).Limits(context.Background())
	if err != nil || l.MaxChars != 1000 || l.ImageSizeLimit != 10 || l.VideoSizeLimit != 20 {
		t.Fatalf("%+v %v", l, err)
	}
}

// Review 2026-12-08 #1: media that stays 206 (never processed) must not hold
// the program forever.
func TestUploadGivesUpWhenProcessingNeverEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(202)
			io.WriteString(w, `{"id":"m1","url":null}`)
			return
		}
		w.WriteHeader(206)
		io.WriteString(w, `{"id":"m1","url":null}`)
	}))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "v.mp4")
	os.WriteFile(p, []byte("VIDEO"), 0o600)
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Media: srv.Client(), Poll: 10 * time.Millisecond, ProcessTimeout: 100 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		_, err := c.Upload(context.Background(), p, "video/mp4", "")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrProcessingTimeout) {
			t.Fatalf("want ErrProcessingTimeout, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Upload still waiting after 5 s")
	}
}

func TestDefaultLimitsMatchInstance(t *testing.T) {
	// mastodon.social /api/v2/instance, 2026-12-08: description_limit 10000.
	if DefaultLimits.DescriptionMax != 10000 || DefaultLimits.MaxChars != 500 || DefaultLimits.URLChars != 23 {
		t.Fatalf("%+v", DefaultLimits)
	}
}
