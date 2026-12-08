// Package convert turns a Bluesky post view into a draft for Mastodon. It
// has no network access and no state: everything here is a pure function.
package convert

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/bsky"
)

// Media kinds.
const (
	Image = "image"
	Video = "video"
)

// Media is one attachment to fetch.
type Media struct {
	Kind     string
	URL      string // image: CDN URL
	DID      string // video: repo holding the blob
	BlobCID  string // video
	Size     int64  // video: size declared in the record (0 for images)
	MimeType string
	Alt      string
}

// Quote describes an embedded post.
type Quote struct {
	URI       string
	AuthorDID string
	Link      string // https://bsky.app/profile/<handle>/post/<rkey>
	Own       bool
	Open      bool // false when the author has !no-unauthenticated
}

// Draft is a post ready for the state-dependent decisions (threads,
// quotes) and for sending.
type Draft struct {
	URI        string
	CID        string
	AuthorDID  string
	CreatedAt  time.Time
	Text       string
	Tags       []string
	Parent     string // reply parent AT-URI
	Quote      *Quote
	Media      []Media
	Visibility string // public | private
	Language   string
	Sensitive  bool
	Link       string // this post on bsky.app
	Warnings   []string
}

// SensitiveLabels mark a post sensitive on Mastodon (self-labels).
var SensitiveLabels = map[string]bool{"graphic-media": true, "sexual": true, "porn": true, "nudity": true}

// Build makes a draft from a post view.
func Build(pv bsky.PostView, selfDID string) (*Draft, error) {
	var rec bsky.PostRecord
	if err := json.Unmarshal(pv.Record, &rec); err != nil {
		return nil, fmt.Errorf("post record: %w", err)
	}
	d := &Draft{URI: pv.URI, CID: pv.CID, AuthorDID: pv.Author.DID, CreatedAt: rec.CreatedAt,
		Link: PostLink(pv.Author.Handle, pv.Author.DID, pv.URI)}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = pv.IndexedAt
	}
	if rec.Reply != nil {
		d.Parent = rec.Reply.Parent.URI
	}
	var tags []string
	d.Text, tags, d.Warnings = ApplyFacets(rec.Text, rec.Facets)
	d.Tags = append(tags, rec.Tags...)
	if len(rec.Langs) > 0 {
		d.Language = rec.Langs[0]
	}
	if rec.Labels != nil {
		for _, l := range rec.Labels.Values {
			if SensitiveLabels[l.Val] {
				d.Sensitive = true
			}
		}
	}
	// Labels on the view also carry the ones a moderation service put on
	// the post (mastodon.social rule 1: such media must be marked sensitive).
	for _, l := range pv.Labels {
		if SensitiveLabels[l.Val] && !l.Neg {
			d.Sensitive = true
		}
	}
	var warn string
	d.Visibility, warn = Visibility(pv.Threadgate)
	if warn != "" {
		d.Warnings = append(d.Warnings, warn)
	}

	if pv.Embed != nil {
		media := pv.Embed
		if pv.Embed.Type == bsky.TypeRecordWithMedia {
			media = pv.Embed.Media
			var rv bsky.EmbedView
			if json.Unmarshal(pv.Embed.Record, &rv) == nil {
				d.Quote = quoteFrom(rv.Record, selfDID)
			}
		} else if pv.Embed.Type == bsky.TypeRecordView {
			d.Quote = quoteFrom(pv.Embed.Record, selfDID)
			media = nil
		}
		if media != nil {
			d.addMedia(media)
		}
	}
	// Video: the blob reference and size are only in the record.
	if v := videoOf(rec.Embed); v != nil && v.Video != nil {
		d.Media = append(d.Media, Media{Kind: Video, DID: pv.Author.DID, BlobCID: v.Video.Ref.Link,
			Size: v.Video.Size, MimeType: v.Video.MimeType, Alt: v.Alt})
	}
	if d.Quote != nil && d.Quote.Own {
		d.Text = strings.TrimSpace(strings.ReplaceAll(d.Text, d.Quote.Link, ""))
	}
	return d, nil
}

func videoOf(e *bsky.RecordEmbed) *bsky.RecordEmbed {
	switch {
	case e == nil:
		return nil
	case e.Type == bsky.TypeEmbedVideo:
		return e
	case e.Type == bsky.TypeEmbedRecWithMed && e.Media != nil && e.Media.Type == bsky.TypeEmbedVideo:
		return e.Media
	}
	return nil
}

func (d *Draft) addMedia(e *bsky.EmbedView) {
	switch e.Type {
	case bsky.TypeImagesView:
		for _, im := range e.Images {
			d.Media = append(d.Media, Media{Kind: Image, URL: im.Fullsize, Alt: im.Alt})
		}
	case bsky.TypeGalleryView:
		for _, im := range e.Items {
			d.Media = append(d.Media, Media{Kind: Image, URL: im.Fullsize, Alt: im.Alt})
		}
	case bsky.TypeExternalView:
		if e.External == nil || e.External.URI == "" {
			return
		}
		uri := e.External.URI
		if gif, ok := GIFURL(uri); ok {
			d.Media = append(d.Media, Media{Kind: Image, URL: gif, Alt: altPrefix.ReplaceAllString(e.External.Description, "")})
			return
		}
		if !strings.Contains(d.Text, uri) {
			d.Text = AppendLine(d.Text, uri)
		}
	}
}

var altPrefix = regexp.MustCompile(`(?i)^Alt: `)

// GIFURL recognises a GIF from the Bluesky app's GIF picker and returns the
// file's own address. The app stores the provider's URL with its query
// (hh, ww and for KLIPY mp4/webm) appended (social-app src/lib/api/resolve.ts);
// the file is the URL without that query. Tenor (media.tenor.com, until the
// Tenor API closed on 2026-06-30) and KLIPY (static.klipy.com/ii/, the
// picker since then) are recognised, as social-app's embed-player.ts does.
func GIFURL(uri string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" {
		return "", false
	}
	switch {
	case u.Host == "media.tenor.com" && strings.Contains(strings.ToLower(u.Path), ".gif"):
	case u.Host == "static.klipy.com" && strings.HasPrefix(u.Path, "/ii/"):
	default:
		return "", false
	}
	u.RawQuery, u.Fragment = "", ""
	return u.String(), true
}

// AppendLine adds s on a new line (or as the text if it is empty).
func AppendLine(text, s string) string {
	if strings.TrimSpace(text) == "" {
		return s
	}
	return text + "\n" + s
}

func quoteFrom(raw json.RawMessage, selfDID string) *Quote {
	var r bsky.RecordUnion
	if len(raw) == 0 || json.Unmarshal(raw, &r) != nil || r.Type != bsky.TypeViewRecord || r.Author == nil {
		return nil // not found, blocked, detached, or a feed/list/labeler: no quote link
	}
	if _, coll, _, ok := bsky.ParseURI(r.URI); !ok || coll != bsky.CollectionPost {
		return nil
	}
	return &Quote{URI: r.URI, AuthorDID: r.Author.DID, Own: r.Author.DID == selfDID,
		Open: !r.Author.HasLabel(bsky.LabelNoUnauthed), Link: PostLink(r.Author.Handle, r.Author.DID, r.URI)}
}

// PostLink is the bsky.app address of a post (handle, or DID when the
// handle is missing or invalid).
func PostLink(handle, did, uri string) string {
	_, _, rkey, _ := bsky.ParseURI(uri)
	who := handle
	if who == "" || who == "handle.invalid" {
		who = did
	}
	return "https://bsky.app/profile/" + who + "/post/" + rkey
}

// Visibility maps the threadgate to a Mastodon visibility. Lexicon: allow
// undefined = anyone can reply -> public; allow present (any rules, or
// empty = no one) -> private. hiddenReplies does not matter (finding 6).
func Visibility(tg *bsky.ThreadgateView) (vis, warning string) {
	if tg == nil || len(tg.Record) == 0 {
		return "public", ""
	}
	var g bsky.Threadgate
	if err := json.Unmarshal(tg.Record, &g); err != nil {
		return "private", "unreadable threadgate, using private: " + err.Error()
	}
	if g.Allow == nil {
		return "public", ""
	}
	return "private", ""
}

// MoreRestricted returns the more restricted of two visibilities.
func MoreRestricted(a, b string) string {
	rank := map[string]int{"public": 0, "unlisted": 1, "private": 2, "direct": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// ApplyFacets rewrites the text in one pass over the original UTF-8 bytes
// (finding 2): link facets get their full URI, mentions lose the '@'
// (mentions = strip), tags are collected. Facets with offsets outside the
// text, off rune boundaries or overlapping an earlier one are left as
// they are and reported.
func ApplyFacets(text string, facets []bsky.Facet) (string, []string, []string) {
	var tags, warns []string
	fs := make([]bsky.Facet, len(facets))
	copy(fs, facets)
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Index.ByteStart < fs[j].Index.ByteStart })
	for _, f := range fs {
		for _, ft := range f.Features {
			if ft.Type == bsky.TypeFacetTag && ft.Tag != "" {
				tags = append(tags, ft.Tag)
			}
		}
	}
	boundary := func(i int) bool { return i == len(text) || utf8.RuneStart(text[i]) }
	var b strings.Builder
	prev := 0
	for _, f := range fs {
		s, e := f.Index.ByteStart, f.Index.ByteEnd
		if s < prev || s < 0 || e > len(text) || s >= e || !boundary(s) || !boundary(e) {
			warns = append(warns, fmt.Sprintf("facet %d..%d ignored (text is %d bytes)", s, e, len(text)))
			continue
		}
		seg := text[s:e]
		out := seg
		for _, ft := range f.Features {
			switch ft.Type {
			case bsky.TypeFacetLink:
				if u, err := url.Parse(ft.URI); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
					out = ft.URI
				}
			case bsky.TypeFacetMention:
				if out == seg {
					out = strings.TrimPrefix(seg, "@")
				}
			}
		}
		b.WriteString(text[prev:s])
		b.WriteString(out)
		prev = e
	}
	b.WriteString(text[prev:])
	return b.String(), tags, warns
}

// StopTag reports the first stop tag found in the post's tags (facets and
// record tags) or written as plain #text, case-insensitively.
func StopTag(d *Draft, stop []string) (string, bool) {
	lower := strings.ToLower(d.Text)
	for _, t := range stop {
		t = strings.ToLower(strings.TrimLeft(t, "#"))
		if t == "" {
			continue
		}
		for _, ft := range d.Tags {
			if strings.ToLower(strings.TrimLeft(ft, "#")) == t {
				return t, true
			}
		}
		needle := "#" + t
		for i := 0; ; {
			j := strings.Index(lower[i:], needle)
			if j < 0 {
				break
			}
			end := i + j + len(needle)
			r, _ := utf8.DecodeRuneInString(lower[end:])
			if end == len(lower) || !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
				return t, true
			}
			i = i + j + 1
		}
	}
	return "", false
}
