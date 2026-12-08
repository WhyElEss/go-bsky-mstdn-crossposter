// Package mastodon is a small Mastodon client: instance limits, media
// upload, statuses with idempotency keys, reblog and delete
// (docs.joinmastodon.org, checked 2026-12-07).
package mastodon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
)

// Limits come from GET /api/v2/instance (configuration.*).
type Limits struct {
	MaxChars       int
	URLChars       int
	MaxMedia       int
	ImageSizeLimit int64
	VideoSizeLimit int64
	DescriptionMax int
}

// DefaultLimits are used until the instance answers: mastodon.social's
// /api/v2/instance on 2026-12-08 (max_characters 500, 23 per URL, 4 media,
// 16 MiB images, description_limit 10000 = MediaAttachment::MAX_DESCRIPTION_LENGTH
// upstream) and its video limit of 2026-12-07.
var DefaultLimits = Limits{MaxChars: 500, URLChars: 23, MaxMedia: 4, ImageSizeLimit: 16777216, VideoSizeLimit: 103809024, DescriptionMax: 10000}

// Status is the part of a Mastodon status that is kept.
type Status struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// NewStatus is a status to post.
type NewStatus struct {
	Text       string
	MediaIDs   []string
	InReplyTo  string
	Visibility string
	Language   string
	Sensitive  bool
}

// Client is a Mastodon API client for one account.
type Client struct {
	Base  string // https://mastodon.social
	Token string
	HTTP  *http.Client // API calls
	Media *http.Client // uploads (longer timeout)
	Poll  time.Duration
	// ProcessTimeout bounds the wait for the server to process an upload
	// (GET /api/v1/media/:id answers 206 until then); 0 means 10 minutes.
	ProcessTimeout time.Duration
	Now            func() time.Time
}

// ErrProcessingTimeout is returned when uploaded media is still being
// processed after ProcessTimeout.
var ErrProcessingTimeout = errors.New("mastodon media still processing")

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ErrNotFound is a 404 (e.g. deleting a status that is already gone).
var ErrNotFound = errors.New("not found")

// Limits reads the instance configuration; zero fields keep the defaults.
func (c *Client) Limits(ctx context.Context) (Limits, error) {
	var in struct {
		Configuration struct {
			Statuses struct {
				MaxCharacters            int `json:"max_characters"`
				CharactersReservedPerURL int `json:"characters_reserved_per_url"`
				MaxMediaAttachments      int `json:"max_media_attachments"`
			} `json:"statuses"`
			MediaAttachments struct {
				ImageSizeLimit   int64 `json:"image_size_limit"`
				VideoSizeLimit   int64 `json:"video_size_limit"`
				DescriptionLimit int   `json:"description_limit"`
			} `json:"media_attachments"`
		} `json:"configuration"`
	}
	l := DefaultLimits
	if err := c.do(ctx, c.HTTP, "GET", "/api/v2/instance", nil, "", "", &in); err != nil {
		return l, err
	}
	s, m := in.Configuration.Statuses, in.Configuration.MediaAttachments
	set := func(dst *int, v int) {
		if v > 0 {
			*dst = v
		}
	}
	set64 := func(dst *int64, v int64) {
		if v > 0 {
			*dst = v
		}
	}
	set(&l.MaxChars, s.MaxCharacters)
	set(&l.URLChars, s.CharactersReservedPerURL)
	set(&l.MaxMedia, s.MaxMediaAttachments)
	set64(&l.ImageSizeLimit, m.ImageSizeLimit)
	set64(&l.VideoSizeLimit, m.VideoSizeLimit)
	set(&l.DescriptionMax, m.DescriptionLimit)
	return l, nil
}

// PostStatus posts a status. The Idempotency-Key makes a retry within an
// hour return the status already made instead of a duplicate.
func (c *Client) PostStatus(ctx context.Context, s NewStatus, idemKey string) (Status, error) {
	f := url.Values{}
	f.Set("status", s.Text)
	for _, id := range s.MediaIDs {
		f.Add("media_ids[]", id)
	}
	if s.InReplyTo != "" {
		f.Set("in_reply_to_id", s.InReplyTo)
	}
	if s.Visibility != "" {
		f.Set("visibility", s.Visibility)
	}
	if s.Language != "" {
		f.Set("language", s.Language)
	}
	if s.Sensitive {
		f.Set("sensitive", "true")
	}
	var out Status
	err := c.do(ctx, c.HTTP, "POST", "/api/v1/statuses", strings.NewReader(f.Encode()), "application/x-www-form-urlencoded", idemKey, &out)
	if err == nil && out.ID == "" {
		err = errors.New("mastodon status answer without id")
	}
	return out, err
}

// Reblog boosts a status and returns the reblog's id.
func (c *Client) Reblog(ctx context.Context, id string) (Status, error) {
	var out Status
	err := c.do(ctx, c.HTTP, "POST", "/api/v1/statuses/"+url.PathEscape(id)+"/reblog", nil, "", "", &out)
	return out, err
}

// Delete deletes a status; ErrNotFound when it is already gone.
func (c *Client) Delete(ctx context.Context, id string) error {
	return c.do(ctx, c.HTTP, "DELETE", "/api/v1/statuses/"+url.PathEscape(id), nil, "", "", nil)
}

// Upload sends a file as media (POST /api/v2/media) and waits until the
// server has processed it (GET /api/v1/media/:id answers 200, not 206).
func (c *Client) Upload(ctx context.Context, path, contentType, description string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			if description != "" {
				if err := mw.WriteField("description", description); err != nil {
					return err
				}
			}
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filepath.Base(path)))
			h.Set("Content-Type", contentType)
			part, err := mw.CreatePart(h)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, f); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()
	var out struct {
		ID  string  `json:"id"`
		URL *string `json:"url"`
	}
	code, err := c.doCode(ctx, c.Media, "POST", "/api/v2/media", pr, mw.FormDataContentType(), "", &out)
	if err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("mastodon media answer without id")
	}
	if code == 200 {
		return out.ID, nil
	}
	poll := c.Poll
	if poll <= 0 {
		poll = 3 * time.Second
	}
	limit := c.ProcessTimeout
	if limit <= 0 {
		limit = 10 * time.Minute
	}
	deadline := time.Now().Add(limit)
	for {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%w after %s (media %s)", ErrProcessingTimeout, limit, out.ID)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(poll):
		}
		code, err := c.doCode(ctx, c.HTTP, "GET", "/api/v1/media/"+url.PathEscape(out.ID), nil, "", "", nil)
		if err != nil {
			return "", err
		}
		if code == 200 {
			return out.ID, nil
		}
	}
}

func (c *Client) do(ctx context.Context, hc *http.Client, method, path string, body io.Reader, ctype, idem string, out any) error {
	_, err := c.doCode(ctx, hc, method, path, body, ctype, idem, out)
	return err
}

func (c *Client) doCode(ctx context.Context, hc *http.Client, method, path string, body io.Reader, ctype, idem string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", httpx.UserAgent)
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := httpx.ReadBody(resp.Body, httpx.MaxAPIBody)
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode == 404 {
		return 404, fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	}
	if resp.StatusCode/100 != 2 {
		se := &httpx.StatusError{Method: method, URL: c.Base + path, Code: resp.StatusCode, RetryAfter: httpx.RetryAfter(resp.Header, c.now())}
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil {
			se.Message = e.Error
		}
		return resp.StatusCode, se
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}
