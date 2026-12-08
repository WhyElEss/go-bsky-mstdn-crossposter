package bsky

import (
	"encoding/json"
	"strings"
	"time"
)

// Only the lexicon fields the crossposter reads (app.bsky lexicons in
// github.com/bluesky-social/bsky, checked 2026-12-07). Unions are decoded
// into one struct with every member's fields and told apart by $type.

// Type names used below.
const (
	TypeReasonRepost    = "app.bsky.feed.defs#reasonRepost"
	TypeReasonPin       = "app.bsky.feed.defs#reasonPin"
	TypePostView        = "app.bsky.feed.defs#postView"
	TypeNotFoundPost    = "app.bsky.feed.defs#notFoundPost"
	TypeBlockedPost     = "app.bsky.feed.defs#blockedPost"
	TypeImagesView      = "app.bsky.embed.images#view"
	TypeGalleryView     = "app.bsky.embed.gallery#view"
	TypeVideoView       = "app.bsky.embed.video#view"
	TypeExternalView    = "app.bsky.embed.external#view"
	TypeRecordView      = "app.bsky.embed.record#view"
	TypeRecordWithMedia = "app.bsky.embed.recordWithMedia#view"
	TypeViewRecord      = "app.bsky.embed.record#viewRecord"
	TypeViewNotFound    = "app.bsky.embed.record#viewNotFound"
	TypeViewBlocked     = "app.bsky.embed.record#viewBlocked"
	TypeViewDetached    = "app.bsky.embed.record#viewDetached"
	TypeEmbedVideo      = "app.bsky.embed.video"
	TypeEmbedRecWithMed = "app.bsky.embed.recordWithMedia"
	TypeFacetLink       = "app.bsky.richtext.facet#link"
	TypeFacetMention    = "app.bsky.richtext.facet#mention"
	TypeFacetTag        = "app.bsky.richtext.facet#tag"
	LabelNoUnauthed     = "!no-unauthenticated"
	CollectionPost      = "app.bsky.feed.post"
)

// FeedViewPost is app.bsky.feed.defs#feedViewPost.
type FeedViewPost struct {
	Post   PostView  `json:"post"`
	Reply  *ReplyRef `json:"reply,omitempty"`
	Reason *Reason   `json:"reason,omitempty"`
}

// Reason is the reasonRepost | reasonPin union.
type Reason struct {
	Type      string       `json:"$type"`
	By        ProfileBasic `json:"by"`
	URI       string       `json:"uri,omitempty"`
	IndexedAt time.Time    `json:"indexedAt"`
}

// ReplyRef is app.bsky.feed.defs#replyRef (views of root and parent).
type ReplyRef struct {
	Root   MaybePost `json:"root"`
	Parent MaybePost `json:"parent"`
}

// MaybePost is the postView | notFoundPost | blockedPost union.
type MaybePost struct {
	Type     string        `json:"$type"`
	URI      string        `json:"uri"`
	Author   *ProfileBasic `json:"author,omitempty"` // for blockedPost only a DID
	NotFound bool          `json:"notFound,omitempty"`
	Blocked  bool          `json:"blocked,omitempty"`
}

// ProfileBasic is app.bsky.actor.defs#profileViewBasic (handle may be
// missing in a blockedAuthor).
type ProfileBasic struct {
	DID    string  `json:"did"`
	Handle string  `json:"handle,omitempty"`
	Labels []Label `json:"labels,omitempty"`
}

// HasLabel reports whether the profile carries val (not negated).
func (p *ProfileBasic) HasLabel(val string) bool {
	if p == nil {
		return false
	}
	return hasLabel(p.Labels, val)
}

// Label is com.atproto.label.defs#label.
type Label struct {
	Val string `json:"val"`
	Neg bool   `json:"neg,omitempty"`
}

func hasLabel(ls []Label, val string) bool {
	for _, l := range ls {
		if l.Val == val && !l.Neg {
			return true
		}
	}
	return false
}

// PostView is app.bsky.feed.defs#postView.
type PostView struct {
	URI        string          `json:"uri"`
	CID        string          `json:"cid"`
	Author     ProfileBasic    `json:"author"`
	Record     json.RawMessage `json:"record"`
	Embed      *EmbedView      `json:"embed,omitempty"`
	IndexedAt  time.Time       `json:"indexedAt"`
	Labels     []Label         `json:"labels,omitempty"`
	Threadgate *ThreadgateView `json:"threadgate,omitempty"`
}

// ThreadgateView is app.bsky.feed.defs#threadgateView.
type ThreadgateView struct {
	Record json.RawMessage `json:"record"`
}

// Threadgate is the app.bsky.feed.threadgate record. Allow is nil when the
// field is absent ("anyone can reply") and empty when it is [] ("no one").
type Threadgate struct {
	Allow *[]struct {
		Type string `json:"$type"`
	} `json:"allow"`
}

// EmbedView is the union of embed views on a post; record views reuse it.
type EmbedView struct {
	Type     string          `json:"$type"`
	Images   []ImageView     `json:"images,omitempty"` // images#view
	Items    []ImageView     `json:"items,omitempty"`  // gallery#view
	External *ExternalView   `json:"external,omitempty"`
	Record   json.RawMessage `json:"record,omitempty"` // record#view: union; recordWithMedia#view: record#view
	Media    *EmbedView      `json:"media,omitempty"`  // recordWithMedia#view
	CID      string          `json:"cid,omitempty"`    // video#view
	Alt      string          `json:"alt,omitempty"`    // video#view
}

// ImageView is images#viewImage and gallery#viewImage.
type ImageView struct {
	Fullsize string `json:"fullsize"`
	Alt      string `json:"alt"`
}

// ExternalView is external#viewExternal.
type ExternalView struct {
	URI         string `json:"uri"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// RecordUnion is the union inside record#view.
type RecordUnion struct {
	Type     string        `json:"$type"`
	URI      string        `json:"uri"`
	Author   *ProfileBasic `json:"author,omitempty"`
	NotFound bool          `json:"notFound,omitempty"`
	Blocked  bool          `json:"blocked,omitempty"`
	Detached bool          `json:"detached,omitempty"`
}

// PostRecord is the app.bsky.feed.post record.
type PostRecord struct {
	Text      string       `json:"text"`
	Facets    []Facet      `json:"facets,omitempty"`
	Reply     *RecordReply `json:"reply,omitempty"`
	Embed     *RecordEmbed `json:"embed,omitempty"`
	Langs     []string     `json:"langs,omitempty"`
	Labels    *SelfLabels  `json:"labels,omitempty"`
	Tags      []string     `json:"tags,omitempty"`
	CreatedAt time.Time    `json:"createdAt"`
}

// RecordReply is the record's replyRef (strong refs).
type RecordReply struct {
	Root   StrongRef `json:"root"`
	Parent StrongRef `json:"parent"`
}

// StrongRef is com.atproto.repo.strongRef.
type StrongRef struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}

// RecordEmbed is the embed union of the record, read only for video
// (the blob reference and size are only in the record).
type RecordEmbed struct {
	Type  string       `json:"$type"`
	Video *Blob        `json:"video,omitempty"`
	Alt   string       `json:"alt,omitempty"`
	Media *RecordEmbed `json:"media,omitempty"`
}

// Blob is a blob reference.
type Blob struct {
	Ref struct {
		Link string `json:"$link"`
	} `json:"ref"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
}

// SelfLabels is com.atproto.label.defs#selfLabels.
type SelfLabels struct {
	Values []struct {
		Val string `json:"val"`
	} `json:"values"`
}

// Facet is app.bsky.richtext.facet.
type Facet struct {
	Index struct {
		ByteStart int `json:"byteStart"`
		ByteEnd   int `json:"byteEnd"`
	} `json:"index"`
	Features []struct {
		Type string `json:"$type"`
		URI  string `json:"uri,omitempty"`
		DID  string `json:"did,omitempty"`
		Tag  string `json:"tag,omitempty"`
	} `json:"features"`
}

// ParseURI splits at://<did>/<collection>/<rkey>.
func ParseURI(uri string) (did, collection, rkey string, ok bool) {
	rest, found := strings.CutPrefix(uri, "at://")
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}
