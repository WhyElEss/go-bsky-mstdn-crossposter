package bsky

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const did = "did:plc:testself"

// fakePDS answers as entryway, PDS and PLC directory at once.
type fakePDS struct {
	srv                *httptest.Server
	creates, refreshes atomic.Int32
	docs               atomic.Int32
	access             string // currently valid access token
	expireNext         bool
	deleted            map[string]bool
	createStatus       int
}

func newFake(t *testing.T) *fakePDS {
	f := &fakePDS{access: "acc-1", deleted: map[string]bool{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePDS) doc() map[string]any {
	return map[string]any{"id": did, "service": []map[string]any{
		{"id": "#atproto_pds", "type": "AtprotoPersonalDataServer", "serviceEndpoint": f.srv.URL}}}
}

func (f *fakePDS) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/" + did:
		f.docs.Add(1)
		json.NewEncoder(w).Encode(f.doc())
	case "/xrpc/com.atproto.server.createSession":
		f.creates.Add(1)
		if f.createStatus != 0 {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(f.createStatus)
			io.WriteString(w, `{"error":"RateLimitExceeded"}`)
			return
		}
		f.access = "acc-c"
		json.NewEncoder(w).Encode(map[string]any{"accessJwt": f.access, "refreshJwt": "ref-c", "did": did, "handle": "me.test", "didDoc": f.doc()})
	case "/xrpc/com.atproto.server.refreshSession":
		f.refreshes.Add(1)
		if !strings.HasPrefix(auth, "ref-") {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"InvalidToken"}`)
			return
		}
		f.access = "acc-r"
		json.NewEncoder(w).Encode(map[string]any{"accessJwt": f.access, "refreshJwt": "ref-r", "did": did, "handle": "me.test"})
	case "/xrpc/app.bsky.feed.getAuthorFeed", "/xrpc/app.bsky.feed.getPosts":
		if auth != f.access || f.expireNext {
			f.expireNext = false
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"ExpiredToken","message":"Token has expired"}`)
			return
		}
		if r.URL.Path == "/xrpc/app.bsky.feed.getPosts" {
			var posts []map[string]string
			for _, u := range r.URL.Query()["uris"] {
				if !f.deleted[u] {
					posts = append(posts, map[string]string{"uri": u})
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"posts": posts})
			return
		}
		io.WriteString(w, `{"feed":[{"post":{"uri":"at://`+did+`/app.bsky.feed.post/1","cid":"c","author":{"did":"`+did+`","handle":"me.test"},"record":{"text":"hi","createdAt":"2026-12-08T00:00:00Z"},"indexedAt":"2026-12-08T00:00:01Z"}}]}`)
	case "/xrpc/com.atproto.repo.getRecord":
		uri := "at://" + r.URL.Query().Get("repo") + "/" + r.URL.Query().Get("collection") + "/" + r.URL.Query().Get("rkey")
		if r.URL.Query().Get("rkey") == "flaky" {
			w.WriteHeader(502)
			return
		}
		if f.deleted[uri] {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"RecordNotFound","message":"Could not locate record"}`)
			return
		}
		io.WriteString(w, `{"uri":"`+uri+`","value":{}}`)
	case "/xrpc/com.atproto.sync.getBlob":
		w.Header().Set("Content-Type", "video/mp4")
		io.WriteString(w, strings.Repeat("v", 100))
	default:
		w.WriteHeader(404)
	}
}

func client(t *testing.T, f *fakePDS) *Client {
	return &Client{HTTP: f.srv.Client(), Media: f.srv.Client(), Service: f.srv.URL, PLC: f.srv.URL,
		Identifier: "me.test", Password: "pw", SessionPath: filepath.Join(t.TempDir(), "session.json"),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// Finding 14: the session is stored with mode 0600 and reused by the next
// process without another createSession.
func TestSessionStoredAndReused(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	if _, err := c.AuthorFeed(context.Background(), did, 10); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(c.SessionPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("session file: %v %v", fi, err)
	}
	c2 := client(t, f)
	c2.SessionPath = c.SessionPath
	if _, err := c2.AuthorFeed(context.Background(), did, 10); err != nil {
		t.Fatal(err)
	}
	if n := f.creates.Load(); n != 1 {
		t.Fatalf("createSession called %d times, want 1", n)
	}
}

// An expired access token is refreshed, not replaced by a new login.
func TestExpiredAccessRefreshes(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	if _, _, err := c.Self(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.expireNext = true
	feed, err := c.AuthorFeed(context.Background(), did, 10)
	if err != nil || len(feed) != 1 {
		t.Fatalf("feed %v err %v", feed, err)
	}
	if f.creates.Load() != 1 || f.refreshes.Load() != 1 {
		t.Fatalf("creates %d refreshes %d, want 1/1", f.creates.Load(), f.refreshes.Load())
	}
	b, _ := os.ReadFile(c.SessionPath)
	if !strings.Contains(string(b), "acc-r") {
		t.Fatal("refreshed tokens not stored")
	}
}

// A 429 on createSession blocks further logins until the reset time.
func TestLoginRateLimitBlocks(t *testing.T) {
	f := newFake(t)
	f.createStatus = 429
	c := client(t, f)
	if _, _, err := c.Self(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if _, _, err := c.Self(context.Background()); err == nil || !strings.Contains(err.Error(), "rate-limited") {
		t.Fatalf("want blocked error, got %v", err)
	}
	if n := f.creates.Load(); n != 1 {
		t.Fatalf("createSession called %d times during block, want 1", n)
	}
}

func TestExistingAndGone(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	gone := "at://" + did + "/app.bsky.feed.post/gone"
	f.deleted[gone] = true
	var uris []string
	for i := 0; i < 30; i++ { // two getPosts calls
		uris = append(uris, "at://"+did+"/app.bsky.feed.post/p"+string(rune('a'+i)))
	}
	uris = append(uris, gone)
	ex, err := c.ExistingPosts(context.Background(), uris)
	if err != nil || len(ex) != 30 || ex[gone] {
		t.Fatalf("existing %d err %v", len(ex), err)
	}
	if g, err := c.RecordGone(context.Background(), gone); !g || err != nil {
		t.Fatalf("gone: %v %v", g, err)
	}
	if g, err := c.RecordGone(context.Background(), uris[0]); g || err != nil {
		t.Fatalf("present: %v %v", g, err)
	}
	// A server error is never taken as "deleted".
	if g, err := c.RecordGone(context.Background(), "at://"+did+"/app.bsky.feed.post/flaky"); g || err == nil {
		t.Fatalf("flaky: gone=%v err=%v", g, err)
	}
}

// Finding 12: the blob comes from the PDS named in the DID document.
func TestDownloadBlobFromPDSAndLimit(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	var sb strings.Builder
	ct, err := c.DownloadBlob(context.Background(), did, "bafy", 1000, &sb)
	if err != nil || ct != "video/mp4" || sb.Len() != 100 {
		t.Fatalf("ct %q len %d err %v", ct, sb.Len(), err)
	}
	if _, err := c.DownloadBlob(context.Background(), did, "bafy", 50, io.Discard); err == nil {
		t.Fatal("want too-large error")
	}
}

func TestPDSFromDoc(t *testing.T) {
	ok := `{"id":"did:web:example.com","service":[{"id":"#atproto_pds","type":"AtprotoPersonalDataServer","serviceEndpoint":"https://pds.example.com/"}]}`
	if p, err := pdsFromDoc(json.RawMessage(ok), "did:web:example.com"); err != nil || p != "https://pds.example.com" {
		t.Fatalf("%q %v", p, err)
	}
	if _, err := pdsFromDoc(json.RawMessage(ok), "did:plc:other"); err == nil {
		t.Fatal("want id mismatch error")
	}
	if _, err := pdsFromDoc(json.RawMessage(`{"id":"did:plc:x","service":[]}`), "did:plc:x"); err == nil {
		t.Fatal("want no-service error")
	}
}

func TestParseURI(t *testing.T) {
	d, c, r, ok := ParseURI("at://did:plc:a/app.bsky.feed.post/3k")
	if !ok || d != "did:plc:a" || c != "app.bsky.feed.post" || r != "3k" {
		t.Fatal(d, c, r, ok)
	}
	if _, _, _, ok := ParseURI("https://x/y/z"); ok {
		t.Fatal("non at-uri accepted")
	}
}

// Review 2026-12-08 #15: the resolved PDS is reused for an hour, then the
// DID document is read again (an account can move to another PDS).
func TestPDSCacheExpires(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c.Now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := c.resolvePDS(context.Background(), did); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.docs.Load(); n != 1 {
		t.Fatalf("DID document read %d times within the hour, want 1", n)
	}
	now = now.Add(PDSCacheTTL + time.Second)
	if _, err := c.resolvePDS(context.Background(), did); err != nil {
		t.Fatal(err)
	}
	if n := f.docs.Load(); n != 2 {
		t.Fatalf("DID document read %d times after the TTL, want 2", n)
	}
}
