// Package state keeps what the crossposter knows about Bluesky posts and
// their Mastodon copies, in one JSON file written atomically.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Version is the schema version written to the file. A file with another
// version is refused, so an old binary never rewrites a newer file.
const Version = 1

// Post statuses.
const (
	Baseline = "baseline" // seen on the first run; never sent
	Pending  = "pending"  // being sent (some parts may already be on Mastodon)
	Posted   = "posted"   // every part is on Mastodon
	Skipped  = "skipped"  // not to be sent (stop tag, reply to others, ...)
	Failed   = "failed"   // gave up after MAX_RETRIES
	Deleting = "deleting" // gone from Bluesky; Mastodon copies being deleted
	Deleted  = "deleted"  // gone from Bluesky and Mastodon; kept as a tombstone
)

// Status is one Mastodon status made for a post.
type Status struct {
	ID  string `json:"id"`
	URL string `json:"url,omitempty"`
}

// Post is one Bluesky post (keyed by its AT-URI in State.Posts).
type Post struct {
	CID        string    `json:"cid,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	Status     string    `json:"status"`
	SkipReason string    `json:"skip_reason,omitempty"`
	Parent     string    `json:"parent,omitempty"`
	Visibility string    `json:"visibility,omitempty"`
	Mastodon   []Status  `json:"mastodon,omitempty"`
	Attempts   int       `json:"attempts,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	// Uploads are media uploaded for parts not posted yet, so a retry
	// reuses them instead of uploading again (Mastodon allows 30 uploads
	// per 30 minutes, rack_attack.rb throttle_api_media).
	Uploads []Upload `json:"uploads,omitempty"`
}

// Upload is the media uploaded for one part of a post.
type Upload struct {
	Part int       `json:"part"`
	IDs  []string  `json:"ids"`
	At   time.Time `json:"at"`
}

// UploadMaxAge is how long uploaded media is reused. Mastodon keeps
// unattached media for a day; an hour leaves a wide margin.
const UploadMaxAge = time.Hour

// ReuseUploads returns the media ids uploaded for part, if there are n of
// them and they are younger than UploadMaxAge.
func (p *Post) ReuseUploads(part, n int, now time.Time) []string {
	for _, u := range p.Uploads {
		if u.Part == part && len(u.IDs) == n && now.Sub(u.At) < UploadMaxAge {
			return u.IDs
		}
	}
	return nil
}

// SetUploads records the media uploaded for part (replacing older ones).
func (p *Post) SetUploads(part int, ids []string, now time.Time) {
	p.DropUploads(part)
	p.Uploads = append(p.Uploads, Upload{Part: part, IDs: ids, At: now.UTC()})
}

// DropUploads forgets the media of part (it has been posted).
func (p *Post) DropUploads(part int) {
	kept := p.Uploads[:0]
	for _, u := range p.Uploads {
		if u.Part != part {
			kept = append(kept, u)
		}
	}
	p.Uploads = kept
	if len(p.Uploads) == 0 {
		p.Uploads = nil
	}
}

// First returns the first Mastodon status of the post, if any.
func (p *Post) First() (Status, bool) {
	if p == nil || len(p.Mastodon) == 0 {
		return Status{}, false
	}
	return p.Mastodon[0], true
}

// Last returns the last Mastodon status of the post, if any.
func (p *Post) Last() (Status, bool) {
	if p == nil || len(p.Mastodon) == 0 {
		return Status{}, false
	}
	return p.Mastodon[len(p.Mastodon)-1], true
}

// Repost is one repost made by the account (keyed by the repost record's
// AT-URI, or subject|indexedAt when the view has no URI).
type Repost struct {
	Subject   string    `json:"subject"`
	At        time.Time `json:"at"`
	Status    string    `json:"status"` // Baseline, Pending (reblog failed, retried), Posted (reblogged), Skipped or Failed
	Reason    string    `json:"reason,omitempty"`
	Reblogged string    `json:"reblogged,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
	LastError string    `json:"last_error,omitempty"`
}

// State is the whole file.
type State struct {
	Version     int                `json:"version"`
	DID         string             `json:"did,omitempty"`
	BaselineAt  time.Time          `json:"baseline_at,omitzero"`
	LastCycleOK time.Time          `json:"last_cycle_ok,omitzero"`
	Posts       map[string]*Post   `json:"posts"`
	Reposts     map[string]*Repost `json:"reposts"`
}

// Store is a State bound to its file.
type Store struct {
	Path string
	S    *State
}

// Load reads the file at path. A missing file gives an empty state.
func Load(path string) (*Store, error) {
	st := &Store{Path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		st.S = &State{Version: Version}
		st.S.init()
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("state %s: %w", path, err)
	}
	if s.Version != Version {
		return nil, fmt.Errorf("state %s: schema version %d, this binary knows %d", path, s.Version, Version)
	}
	s.init()
	st.S = &s
	return st, nil
}

// NewState returns an empty state (used in memory by preview).
func NewState() *State {
	s := &State{Version: Version}
	s.init()
	return s
}

func (s *State) init() {
	if s.Posts == nil {
		s.Posts = map[string]*Post{}
	}
	if s.Reposts == nil {
		s.Reposts = map[string]*Repost{}
	}
}

// IsNew reports whether no baseline was taken yet (first run).
func (st *Store) IsNew() bool { return st.S.BaselineAt.IsZero() }

// Save writes the state atomically with mode 0600.
func (st *Store) Save() error {
	b, err := json.MarshalIndent(st.S, "", " ")
	if err != nil {
		return err
	}
	return WriteAtomic(st.Path, append(b, '\n'))
}

// Prune drops entries older than keep, except posted ones (a later repost
// of an old post must find its Mastodon copy to reblog it, not post it
// again), unfinished ones, posts that a kept post names as its parent
// (a thread can continue under an old post), and anything still in the feed
// (inFeed holds post URIs and repost keys of the current feed): dropping
// those would make the next cycle record them again, every cycle.
func (st *Store) Prune(now time.Time, keep time.Duration, inFeed map[string]bool) int {
	cut := now.Add(-keep)
	needed := map[string]bool{}
	for _, p := range st.S.Posts {
		if !p.CreatedAt.Before(cut) && p.Parent != "" {
			needed[p.Parent] = true
		}
	}
	n := 0
	for uri, p := range st.S.Posts {
		if p.CreatedAt.Before(cut) && !needed[uri] && !inFeed[uri] && p.Status != Posted && p.Status != Pending && p.Status != Deleting {
			delete(st.S.Posts, uri)
			n++
		}
	}
	for k, r := range st.S.Reposts {
		if r.At.Before(cut) && !inFeed[k] {
			delete(st.S.Reposts, k)
			n++
		}
	}
	return n
}

// WriteAtomic writes data to path through a temporary file in the same
// directory: write, fsync, chmod 0600, rename, fsync the directory. A crash
// leaves either the old or the new file, never a partial one.
func WriteAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
