// Package bsky is a small read-only Bluesky (AT Protocol) client: session
// with stored and refreshed tokens, the author feed, post existence checks,
// DID documents and blobs.
package bsky

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/state"
)

// Session is what is kept in session.json (mode 0600).
type Session struct {
	AccessJwt  string    `json:"accessJwt"`
	RefreshJwt string    `json:"refreshJwt"`
	DID        string    `json:"did"`
	Handle     string    `json:"handle"`
	PDS        string    `json:"pds"`
	Identifier string    `json:"identifier"` // BSKY_IDENTIFIER it was made for
	CreatedAt  time.Time `json:"created_at"`
}

// Client talks to the account's PDS (which proxies app.bsky.* to the
// AppView) with the stored session.
type Client struct {
	HTTP        *http.Client // API calls
	Media       *http.Client // blob downloads
	Service     string       // entryway for createSession, e.g. https://bsky.social
	PLC         string       // PLC directory, https://plc.directory
	Identifier  string
	Password    string
	SessionPath string
	Log         *slog.Logger
	Now         func() time.Time

	mu           sync.Mutex
	sess         *Session
	loginBlocked time.Time // no createSession before this (after a 429)
	pdsMu        sync.Mutex
	pdsCache     map[string]pdsEntry
}

// ErrLoginBlocked is returned while a createSession 429 is in force.
var ErrLoginBlocked = errors.New("bluesky login rate-limited")

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Self returns the logged-in account's DID, logging in if needed.
func (c *Client) Self(ctx context.Context) (did, handle string, err error) {
	s, err := c.session(ctx)
	if err != nil {
		return "", "", err
	}
	return s.DID, s.Handle, nil
}

func (c *Client) session(ctx context.Context) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil {
		return c.sess, nil
	}
	if b, err := os.ReadFile(c.SessionPath); err == nil {
		var s Session
		if json.Unmarshal(b, &s) == nil && s.AccessJwt != "" && s.RefreshJwt != "" && s.PDS != "" &&
			strings.EqualFold(s.Identifier, c.Identifier) {
			c.sess = &s
			return c.sess, nil
		}
		c.Log.Info("stored bluesky session not usable, logging in again")
	}
	return c.createLocked(ctx)
}

type sessionOut struct {
	AccessJwt  string          `json:"accessJwt"`
	RefreshJwt string          `json:"refreshJwt"`
	DID        string          `json:"did"`
	Handle     string          `json:"handle"`
	DIDDoc     json.RawMessage `json:"didDoc"`
	Active     *bool           `json:"active"`
	Status     string          `json:"status"`
}

// createLocked logs in with the app password (com.atproto.server.createSession,
// limited to 30 per 5 minutes and 300 per day per account).
func (c *Client) createLocked(ctx context.Context) (*Session, error) {
	if c.now().Before(c.loginBlocked) {
		return nil, fmt.Errorf("%w until %s", ErrLoginBlocked, c.loginBlocked.Format(time.RFC3339))
	}
	in, _ := json.Marshal(map[string]string{"identifier": c.Identifier, "password": c.Password})
	var out sessionOut
	err := c.do(ctx, c.HTTP, "POST", c.Service+"/xrpc/com.atproto.server.createSession", "", in, &out)
	if se, ok := httpx.IsRateLimited(err); ok {
		wait := se.RetryAfter
		if wait <= 0 {
			wait = 15 * time.Minute
		}
		c.loginBlocked = c.now().Add(wait)
		return nil, fmt.Errorf("%w until %s: %v", ErrLoginBlocked, c.loginBlocked.Format(time.RFC3339), err)
	}
	if err != nil {
		return nil, fmt.Errorf("bluesky login: %w", err)
	}
	c.Log.Info("bluesky login with app password (createSession)", "did", out.DID, "handle", out.Handle)
	return c.storeLocked(ctx, out)
}

// refreshLocked swaps the refresh token for new tokens
// (com.atproto.server.refreshSession, authenticated with the refresh JWT).
func (c *Client) refreshLocked(ctx context.Context) (*Session, error) {
	old := c.sess
	var out sessionOut
	err := c.do(ctx, c.HTTP, "POST", old.PDS+"/xrpc/com.atproto.server.refreshSession", old.RefreshJwt, nil, &out)
	if err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) && (se.Code == 400 || se.Code == 401) {
			c.Log.Info("bluesky refresh token rejected, logging in again", "error", se.Name)
			c.sess = nil
			return c.createLocked(ctx)
		}
		return nil, fmt.Errorf("bluesky refresh: %w", err)
	}
	c.Log.Debug("bluesky session refreshed")
	return c.storeLocked(ctx, out)
}

func (c *Client) storeLocked(ctx context.Context, out sessionOut) (*Session, error) {
	if out.AccessJwt == "" || out.RefreshJwt == "" || out.DID == "" {
		return nil, errors.New("bluesky session answer without tokens or did")
	}
	if out.Active != nil && !*out.Active {
		return nil, fmt.Errorf("bluesky account %s is not active (%s)", out.DID, out.Status)
	}
	pds := ""
	if len(out.DIDDoc) > 0 {
		pds, _ = pdsFromDoc(out.DIDDoc, out.DID)
	}
	if pds == "" && c.sess != nil && c.sess.DID == out.DID {
		pds = c.sess.PDS
	}
	if pds == "" {
		var err error
		if pds, err = c.resolvePDS(ctx, out.DID); err != nil {
			return nil, err
		}
	}
	s := &Session{AccessJwt: out.AccessJwt, RefreshJwt: out.RefreshJwt, DID: out.DID, Handle: out.Handle,
		PDS: pds, Identifier: c.Identifier, CreatedAt: c.now().UTC()}
	b, _ := json.MarshalIndent(s, "", " ")
	if err := state.WriteAtomic(c.SessionPath, b); err != nil {
		c.Log.Error("cannot store bluesky session", "error", err)
	}
	c.sess = s
	return s, nil
}

// call runs an authenticated XRPC query against the PDS; an expired access
// token is refreshed once.
func (c *Client) call(ctx context.Context, nsid string, q url.Values, out any) error {
	s, err := c.session(ctx)
	if err != nil {
		return err
	}
	u := s.PDS + "/xrpc/" + nsid + "?" + q.Encode()
	err = c.do(ctx, c.HTTP, "GET", u, s.AccessJwt, nil, out)
	var se *httpx.StatusError
	if errors.As(err, &se) && (se.Code == 401 || (se.Code == 400 && (se.Name == "ExpiredToken" || se.Name == "InvalidToken"))) {
		c.mu.Lock()
		if c.sess == nil || c.sess.AccessJwt == s.AccessJwt {
			if c.sess == nil {
				s, err = c.createLocked(ctx)
			} else {
				s, err = c.refreshLocked(ctx)
			}
		} else {
			s = c.sess
		}
		c.mu.Unlock()
		if err != nil {
			return err
		}
		u = s.PDS + "/xrpc/" + nsid + "?" + q.Encode()
		return c.do(ctx, c.HTTP, "GET", u, s.AccessJwt, nil, out)
	}
	return err
}

func (c *Client) do(ctx context.Context, hc *http.Client, method, u, token string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", httpx.UserAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := httpx.ReadBody(resp.Body, httpx.MaxAPIBody)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, redact(u), err)
	}
	if resp.StatusCode/100 != 2 {
		se := &httpx.StatusError{Method: method, URL: redact(u), Code: resp.StatusCode, RetryAfter: httpx.RetryAfter(resp.Header, c.now())}
		var e struct{ Error, Message string }
		if json.Unmarshal(b, &e) == nil {
			se.Name, se.Message = e.Error, e.Message
		}
		return se
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s %s: %w", method, redact(u), err)
	}
	return nil
}

// redact keeps the query out of logged URLs.
func redact(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i]
	}
	return u
}

// AuthorFeed returns the newest items of actor's feed
// (app.bsky.feed.getAuthorFeed, filter posts_with_replies, limit <= 100).
func (c *Client) AuthorFeed(ctx context.Context, actor string, limit int) ([]FeedViewPost, error) {
	q := url.Values{"actor": {actor}, "limit": {fmt.Sprint(limit)}, "filter": {"posts_with_replies"}}
	var out struct {
		Feed []FeedViewPost `json:"feed"`
	}
	if err := c.call(ctx, "app.bsky.feed.getAuthorFeed", q, &out); err != nil {
		return nil, err
	}
	return out.Feed, nil
}

// MaxGetPosts is getPosts' uris maxLength in the lexicon.
const MaxGetPosts = 25

// ExistingPosts returns which of uris the AppView still returns
// (app.bsky.feed.getPosts, at most 25 per call; missing posts are left out
// of the answer).
func (c *Client) ExistingPosts(ctx context.Context, uris []string) (map[string]bool, error) {
	found := map[string]bool{}
	for i := 0; i < len(uris); i += MaxGetPosts {
		j := min(i+MaxGetPosts, len(uris))
		var out struct {
			Posts []struct {
				URI string `json:"uri"`
			} `json:"posts"`
		}
		if err := c.call(ctx, "app.bsky.feed.getPosts", url.Values{"uris": uris[i:j]}, &out); err != nil {
			return nil, err
		}
		for _, p := range out.Posts {
			found[p.URI] = true
		}
	}
	return found, nil
}

// RecordGone asks the repo's own PDS (com.atproto.repo.getRecord, no auth)
// whether the record is gone. Only the declared RecordNotFound error means
// gone; any other failure is returned as an error, never as "gone".
func (c *Client) RecordGone(ctx context.Context, uri string) (bool, error) {
	did, coll, rkey, ok := ParseURI(uri)
	if !ok {
		return false, fmt.Errorf("bad at-uri %q", uri)
	}
	pds, err := c.resolvePDS(ctx, did)
	if err != nil {
		return false, err
	}
	q := url.Values{"repo": {did}, "collection": {coll}, "rkey": {rkey}}
	err = c.do(ctx, c.HTTP, "GET", pds+"/xrpc/com.atproto.repo.getRecord?"+q.Encode(), "", nil, nil)
	var se *httpx.StatusError
	if errors.As(err, &se) && se.Code == 400 && se.Name == "RecordNotFound" {
		return true, nil
	}
	return false, err
}

// DownloadBlob streams a blob from the DID's own PDS
// (com.atproto.sync.getBlob) into w, failing past max bytes.
func (c *Client) DownloadBlob(ctx context.Context, did, cid string, max int64, w io.Writer) (contentType string, err error) {
	pds, err := c.resolvePDS(ctx, did)
	if err != nil {
		return "", err
	}
	q := url.Values{"did": {did}, "cid": {cid}}
	return Download(ctx, c.Media, pds+"/xrpc/com.atproto.sync.getBlob?"+q.Encode(), max, w)
}

// ErrTooLarge is returned when a download passes its size limit.
var ErrTooLarge = errors.New("file larger than the limit")

// Download streams u into w, at most max bytes.
func Download(ctx context.Context, hc *http.Client, u string, max int64, w io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", httpx.UserAgent)
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", &httpx.StatusError{Method: "GET", URL: redact(u), Code: resp.StatusCode}
	}
	if resp.ContentLength > max {
		return "", fmt.Errorf("%w: %d > %d bytes", ErrTooLarge, resp.ContentLength, max)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, max+1))
	if err != nil {
		return "", err
	}
	if n > max {
		return "", fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
	}
	return resp.Header.Get("Content-Type"), nil
}
