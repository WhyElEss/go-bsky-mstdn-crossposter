// Package crosspost runs one cycle: cross-deletes, reads the feed, and
// sends new posts to Mastodon, saving the state after every change.
package crosspost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/bsky"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/config"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/convert"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/mastodon"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/state"
)

// FeedLimit is how many feed items are read per cycle (lexicon maximum).
const FeedLimit = 100

// Bluesky is what the cycle needs from Bluesky.
type Bluesky interface {
	Self(ctx context.Context) (did, handle string, err error)
	AuthorFeed(ctx context.Context, actor string, limit int) ([]bsky.FeedViewPost, error)
	ExistingPosts(ctx context.Context, uris []string) (map[string]bool, error)
	RecordGone(ctx context.Context, uri string) (bool, error)
	DownloadBlob(ctx context.Context, did, cid string, max int64, w io.Writer) (string, error)
}

// Mastodon is what the cycle needs from Mastodon.
type Mastodon interface {
	Limits(ctx context.Context) (mastodon.Limits, error)
	Upload(ctx context.Context, path, contentType, description string) (string, error)
	PostStatus(ctx context.Context, s mastodon.NewStatus, idemKey string) (mastodon.Status, error)
	Reblog(ctx context.Context, id string) (mastodon.Status, error)
	Delete(ctx context.Context, id string) error
}

// Runner holds everything a cycle needs.
type Runner struct {
	Cfg   *config.Config
	B     Bluesky
	M     Mastodon
	Fetch func(ctx context.Context, url string, max int64, w io.Writer) (string, error) // image download
	Store *state.Store
	Log   *slog.Logger
	Now   func() time.Time

	NoSave        bool // preview: never write the state
	SkipDownloads bool // preview: do not fetch media

	limits      mastodon.Limits
	limitsOK    bool
	self        string
	mastoBlock  time.Time   // no statuses, uploads or reblogs before this (after a 429)
	deleteBlock time.Time   // no deletes before this: Mastodon limits deletes on their own (rack_attack.rb)
	deletedAt   []time.Time // Mastodon deletes in the last config.DeletePeriod
}

// deleteAllowed keeps the deletes within Mastodon's 30 per 30 minutes
// whatever RUN_INTERVAL and MASTODON_DELETES_PER_CYCLE are.
func (r *Runner) deleteAllowed() bool {
	cut := r.now().Add(-config.DeletePeriod)
	i := 0
	for i < len(r.deletedAt) && !r.deletedAt[i].After(cut) {
		i++
	}
	r.deletedAt = r.deletedAt[i:]
	return len(r.deletedAt) < config.DeleteLimit
}

// ErrOtherAccount stops the program when the state belongs to another DID.
var ErrOtherAccount = errors.New("state file belongs to another Bluesky account")

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) save() {
	if r.NoSave {
		return
	}
	if err := r.Store.Save(); err != nil {
		r.Log.Error("cannot save state", "error", err)
	}
}

// Cycle runs one pass.
func (r *Runner) Cycle(ctx context.Context) error {
	did, handle, err := r.B.Self(ctx)
	if err != nil {
		return fmt.Errorf("bluesky session: %w", err)
	}
	if r.Store.S.DID != "" && r.Store.S.DID != did {
		return fmt.Errorf("%w: state %s, logged in as %s (%s)", ErrOtherAccount, r.Store.S.DID, did, handle)
	}
	r.Store.S.DID, r.self = did, did
	if !r.limitsOK {
		l, err := r.M.Limits(ctx)
		if err != nil {
			r.Log.Warn("mastodon instance limits unavailable, using defaults", "error", err)
		} else {
			r.limitsOK = true
		}
		r.limits = l
	}

	// Finding 1: deletions are handled before, and independently of, new posts.
	if r.Cfg.CrossDelete && !r.Store.IsNew() {
		r.syncDeletes(ctx)
	}

	feed, err := r.B.AuthorFeed(ctx, did, FeedLimit)
	if err != nil {
		return fmt.Errorf("author feed: %w", err)
	}
	if r.Store.IsNew() {
		r.baseline(feed)
		return nil
	}

	sort.SliceStable(feed, func(i, j int) bool { return itemTime(feed[i]).Before(itemTime(feed[j])) })
	seen := map[string]bool{}
	for _, it := range feed {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[it.Post.URI] = true
		if it.Reason != nil && it.Reason.Type == bsky.TypeReasonRepost {
			seen[repostKey(it)] = true
		}
		if stop := r.safeItem(ctx, it); stop {
			break
		}
	}
	r.expireStale(seen)
	r.Store.S.LastCycleOK = r.now().UTC()
	keep := max(r.Cfg.DeleteWindow, r.Cfg.PostTimeLimit) + 48*time.Hour
	if n := r.Store.Prune(r.now(), keep, seen); n > 0 {
		r.Log.Debug("pruned old state entries", "count", n)
	}
	r.save()
	return ctx.Err()
}

func itemTime(it bsky.FeedViewPost) time.Time {
	if it.Reason != nil && it.Reason.Type == bsky.TypeReasonRepost {
		return it.Reason.IndexedAt
	}
	var rec struct {
		CreatedAt time.Time `json:"createdAt"`
	}
	if json.Unmarshal(it.Post.Record, &rec) == nil && !rec.CreatedAt.IsZero() {
		return rec.CreatedAt
	}
	return it.Post.IndexedAt
}

func repostKey(it bsky.FeedViewPost) string {
	if it.Reason.URI != "" {
		return it.Reason.URI
	}
	return it.Post.URI + "|" + it.Reason.IndexedAt.UTC().Format(time.RFC3339Nano)
}

// baseline records the current feed on the first run and sends nothing,
// so posts the old crossposter already sent are not sent again.
func (r *Runner) baseline(feed []bsky.FeedViewPost) {
	s := r.Store.S
	for _, it := range feed {
		if it.Reason != nil && it.Reason.Type == bsky.TypeReasonRepost {
			s.Reposts[repostKey(it)] = &state.Repost{Subject: it.Post.URI, At: it.Reason.IndexedAt, Status: state.Baseline}
			continue
		}
		if it.Reason != nil {
			continue
		}
		s.Posts[it.Post.URI] = &state.Post{CID: it.Post.CID, CreatedAt: itemTime(it), Status: state.Baseline}
	}
	s.BaselineAt = r.now().UTC()
	s.LastCycleOK = s.BaselineAt
	r.save()
	r.Log.Info("first run: current feed recorded, nothing sent", "posts", len(s.Posts), "reposts", len(s.Reposts))
}

// expireStale gives up on pending posts that left the feed long ago.
func (r *Runner) expireStale(seen map[string]bool) {
	for uri, p := range r.Store.S.Posts {
		if p.Status == state.Pending && !seen[uri] && r.now().Sub(p.CreatedAt) > r.Cfg.PostTimeLimit {
			p.Status, p.LastError = state.Failed, "no longer in the feed: "+p.LastError
			r.Log.Error("gave up on post that left the feed unsent", "uri", uri, "sent_parts", len(p.Mastodon))
		}
	}
}

// safeItem keeps one post's failure (even a panic) from stopping the rest
// (finding 3). It returns true when the cycle should stop sending.
func (r *Runner) safeItem(ctx context.Context, it bsky.FeedViewPost) (stop bool) {
	defer func() {
		if p := recover(); p != nil {
			r.Log.Error("panic while handling post", "uri", it.Post.URI, "panic", fmt.Sprint(p))
			stop = false
		}
	}()
	if it.Reason != nil {
		if it.Reason.Type == bsky.TypeReasonRepost {
			return r.repost(ctx, it)
		}
		return false // pinned post or an unknown reason
	}
	return r.post(ctx, it.Post, time.Time{})
}

func (r *Runner) skip(uri string, p *state.Post, reason string) bool {
	p.Status, p.SkipReason = state.Skipped, reason
	r.Store.S.Posts[uri] = p
	r.save()
	r.Log.Info("not crossposted", "uri", uri, "reason", reason)
	return false
}

// post handles an own post (or continues a pending one). at, when set, is
// the time used for the age check (a repost of an unknown own post).
func (r *Runner) post(ctx context.Context, pv bsky.PostView, at time.Time) bool {
	uri := pv.URI
	e := r.Store.S.Posts[uri]
	if e != nil && e.Status != state.Pending {
		return false
	}
	created := at
	if e == nil {
		e = &state.Post{CID: pv.CID}
	}
	// Finding 11: "own" means the DID, never the handle.
	if pv.Author.DID != r.self {
		return r.skip(uri, e, "post by another account")
	}
	d, err := convert.Build(pv, r.self)
	if err != nil {
		e.CreatedAt = pv.IndexedAt
		return r.skip(uri, e, "unreadable record: "+err.Error())
	}
	for _, w := range d.Warnings {
		r.Log.Warn("post: "+w, "uri", uri)
	}
	if created.IsZero() {
		created = d.CreatedAt
	}
	if e.Status == "" {
		e.CreatedAt, e.Parent = created, d.Parent
		if r.now().Sub(created) > r.Cfg.PostTimeLimit {
			return r.skip(uri, e, "older than POST_TIME_LIMIT")
		}
	}

	vis := d.Visibility
	inReply := ""
	if d.Parent != "" {
		pdid, _, _, _ := bsky.ParseURI(d.Parent)
		pe := r.Store.S.Posts[d.Parent]
		switch {
		case pdid != r.self:
			return r.skip(uri, e, "reply to another account")
		case pe == nil:
			return r.skip(uri, e, "parent was not crossposted by this program")
		case pe.Status == state.Skipped:
			// Finding 8: everything below a skipped post is skipped too.
			return r.skip(uri, e, "parent skipped ("+pe.SkipReason+")")
		case pe.Status == state.Pending:
			return false // parent not finished yet; next cycle
		case pe.Status != state.Posted:
			return r.skip(uri, e, "parent not crossposted ("+pe.Status+")")
		}
		last, _ := pe.Last()
		inReply = last.ID
		vis = convert.MoreRestricted(vis, pe.Visibility)
	}
	if tag, ok := convert.StopTag(d, r.Cfg.SkipTags); ok {
		return r.skip(uri, e, "stop tag #"+tag)
	}

	text := d.Text
	if q := d.Quote; q != nil {
		if q.Own {
			qe := r.Store.S.Posts[q.URI]
			switch {
			case qe != nil && qe.Status == state.Posted:
				first, _ := qe.First()
				if inReply == "" {
					inReply = first.ID // quote of an own post -> reply to it
				} else if first.URL != "" {
					text = convert.AppendLine(text, first.URL) // already a reply: link the Mastodon copy (finding 7)
				}
			case qe != nil && qe.Status == state.Pending:
				return false
			case qe != nil && qe.Status == state.Skipped:
				return r.skip(uri, e, "quotes a skipped post")
			default:
				text = convert.AppendLine(text, q.Link)
			}
		} else {
			if !q.Open {
				return r.skip(uri, e, "quotes a post hidden from logged-out users")
			}
			if !strings.Contains(text, q.Link) {
				text = convert.AppendLine(text, q.Link)
			}
		}
	}
	e.Status, e.Visibility = state.Pending, vis
	r.Store.S.Posts[uri] = e
	return r.send(ctx, uri, e, d, text, inReply, vis)
}

// repost handles the account's own repost: of an own crossposted post ->
// reblog; of an unknown own post -> sent as a new post (as the old
// crossposter did); anything else is recorded and skipped.
func (r *Runner) repost(ctx context.Context, it bsky.FeedViewPost) bool {
	key := repostKey(it)
	rp := r.Store.S.Reposts[key]
	if rp != nil && rp.Status != state.Pending {
		return false
	}
	if rp == nil {
		rp = &state.Repost{Subject: it.Post.URI, At: it.Reason.IndexedAt}
	}
	record := func(status, reason string) bool {
		rp.Status, rp.Reason = status, reason
		r.Store.S.Reposts[key] = rp
		r.save()
		r.Log.Info("repost", "subject", rp.Subject, "status", status, "reason", reason, "reblog", rp.Reblogged)
		return false
	}
	if it.Post.Author.DID != r.self {
		return record(state.Skipped, "repost of another account")
	}
	if r.now().Sub(rp.At) > r.Cfg.PostTimeLimit {
		return record(state.Skipped, "older than POST_TIME_LIMIT")
	}
	pe := r.Store.S.Posts[it.Post.URI]
	switch {
	case pe == nil:
		if d, err := convert.Build(it.Post, r.self); err == nil && d.CreatedAt.Before(r.Store.S.BaselineAt) {
			return record(state.Skipped, "original predates this program's first run")
		}
		stop := r.post(ctx, it.Post, rp.At)
		if pe = r.Store.S.Posts[it.Post.URI]; pe != nil && pe.Status != state.Pending {
			record(pe.Status, "original sent as a new post")
		}
		return stop
	case pe.Status == state.Pending:
		return r.post(ctx, it.Post, time.Time{})
	case pe.Status == state.Posted:
		if r.now().Before(r.mastoBlock) {
			return true
		}
		first, _ := pe.First()
		st, err := r.M.Reblog(ctx, first.ID)
		if err != nil {
			if r.mastodonError("reblog", it.Post.URI, err, &r.mastoBlock) {
				return true
			}
			// Counted like a post's attempts, so a reblog that keeps
			// failing ends instead of logging an error every cycle.
			rp.Attempts++
			rp.LastError = err.Error()
			if rp.Attempts >= r.Cfg.MaxRetries {
				return record(state.Failed, "reblog failed: "+rp.LastError)
			}
			rp.Status = state.Pending
			r.Store.S.Reposts[key] = rp
			r.save()
			return false
		}
		rp.Reblogged, rp.LastError = st.ID, ""
		return record(state.Posted, "")
	default:
		return record(state.Skipped, "original not crossposted ("+pe.Status+")")
	}
}

// mastodonError logs a failed Mastodon write; a 429 pauses the writes of
// that kind (block) and stops them for this cycle, as does a cancelled
// context.
func (r *Runner) mastodonError(what, uri string, err error, block *time.Time) bool {
	if se, ok := httpx.IsRateLimited(err); ok {
		wait := se.RetryAfter
		if wait <= 0 {
			wait = 15 * time.Minute
		}
		*block = r.now().Add(wait)
		r.Log.Warn("mastodon rate limit, pausing writes", "what", what, "until", block.Format(time.RFC3339))
		return true
	}
	// Shutdown (SIGTERM) cancels the context: not the post's fault, no
	// attempt is counted. A client timeout is an ordinary failure.
	if errors.Is(err, context.Canceled) {
		return true
	}
	r.Log.Error(what+" failed", "uri", uri, "error", err)
	return false
}

// idemKey is stable per post part, so a retry after a crash returns the
// status Mastodon already made (keys are kept for an hour).
func idemKey(uri string, part int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", uri, part)))
	return hex.EncodeToString(h[:16])
}

type fetched struct {
	path, ctype, alt string
}

// send downloads and uploads media, then posts the parts as a chain of
// replies, saving after each status so a crash resumes at the next part.
func (r *Runner) send(ctx context.Context, uri string, e *state.Post, d *convert.Draft, text, inReply, vis string) bool {
	if r.now().Before(r.mastoBlock) {
		r.save()
		return true
	}
	lim := r.limits
	tmp := filepath.Join(r.Cfg.DataDir, "tmp")
	var files []fetched
	defer func() {
		for _, f := range files {
			os.Remove(f.path)
		}
	}()
	dropped := false
	for _, m := range d.Media {
		if r.SkipDownloads {
			files = append(files, fetched{alt: m.Alt, ctype: m.Kind})
			continue
		}
		f, err := r.download(ctx, tmp, m, lim)
		if errors.Is(err, bsky.ErrTooLarge) {
			r.Log.Warn("media over the instance limit, linking the post instead", "uri", uri, "kind", m.Kind, "error", err)
			dropped = true
			continue
		}
		if err != nil {
			return r.fail(uri, e, fmt.Errorf("download %s: %w", m.Kind, err))
		}
		files = append(files, f)
	}
	if dropped {
		text = convert.AppendLine(text, d.Link)
	}
	parts := convert.Split(text, lim.MaxChars, lim.URLChars)
	var groups [][]fetched
	for i := 0; i < len(files); i += lim.MaxMedia {
		groups = append(groups, files[i:min(i+lim.MaxMedia, len(files))])
	}
	n := max(len(parts), len(groups))
	if n == 0 {
		return r.skip(uri, e, "nothing to send (no text, no media)")
	}

	for i := len(e.Mastodon); i < n; i++ {
		var ids []string
		if i < len(groups) {
			if ids = e.ReuseUploads(i, len(groups[i]), r.now()); ids == nil {
				for _, f := range groups[i] {
					id, err := r.upload(ctx, f, lim)
					if err != nil {
						return r.fail(uri, e, fmt.Errorf("upload: %w", err))
					}
					ids = append(ids, id)
				}
				e.SetUploads(i, ids, r.now())
				r.save()
			}
		}
		body := ""
		if i < len(parts) {
			body = parts[i]
		}
		// The API rejects a leading space; the old crossposter swapped it for a no-break space.
		if strings.HasPrefix(body, " ") {
			body = " " + body[1:]
		}
		reply := inReply
		if i > 0 {
			reply = e.Mastodon[i-1].ID
		}
		st, err := r.M.PostStatus(ctx, mastodon.NewStatus{Text: body, MediaIDs: ids, InReplyTo: reply,
			Visibility: vis, Language: d.Language, Sensitive: d.Sensitive}, idemKey(uri, i))
		if err != nil {
			return r.fail(uri, e, fmt.Errorf("status %d/%d: %w", i+1, n, err))
		}
		e.Mastodon = append(e.Mastodon, state.Status{ID: st.ID, URL: st.URL})
		e.DropUploads(i)
		r.save()
	}
	e.Status, e.LastError = state.Posted, ""
	r.save()
	r.Log.Info("crossposted", "uri", uri, "statuses", len(e.Mastodon), "media", len(files), "visibility", vis)
	return false
}

func (r *Runner) fail(uri string, e *state.Post, err error) bool {
	if stop := r.mastodonError("post", uri, err, &r.mastoBlock); stop {
		r.save()
		return true
	}
	e.Attempts++
	e.LastError = err.Error()
	if e.Attempts >= r.Cfg.MaxRetries {
		e.Status = state.Failed
		r.Log.Error("giving up on post", "uri", uri, "attempts", e.Attempts, "sent_parts", len(e.Mastodon))
	}
	r.save()
	return false
}

func (r *Runner) download(ctx context.Context, dir string, m convert.Media, lim mastodon.Limits) (fetched, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fetched{}, err
	}
	f, err := os.CreateTemp(dir, "media-*")
	if err != nil {
		return fetched{}, err
	}
	out := fetched{path: f.Name(), alt: m.Alt}
	var ctype string
	switch m.Kind {
	case convert.Video:
		if m.Size > lim.VideoSizeLimit {
			f.Close()
			os.Remove(out.path)
			return fetched{}, fmt.Errorf("%w: video %d > %d bytes", bsky.ErrTooLarge, m.Size, lim.VideoSizeLimit)
		}
		ctype, err = r.B.DownloadBlob(ctx, m.DID, m.BlobCID, lim.VideoSizeLimit, f)
		if ctype == "" || ctype == "application/octet-stream" {
			ctype = m.MimeType
		}
	default:
		ctype, err = r.Fetch(ctx, m.URL, lim.ImageSizeLimit, f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(out.path)
		return fetched{}, err
	}
	if i := strings.IndexByte(ctype, ';'); i >= 0 {
		ctype = ctype[:i]
	}
	out.ctype = strings.TrimSpace(ctype)
	if out.ctype == "" {
		out.ctype = "application/octet-stream"
	}
	return out, nil
}

func (r *Runner) upload(ctx context.Context, f fetched, lim mastodon.Limits) (string, error) {
	alt := f.alt
	if rs := []rune(alt); lim.DescriptionMax > 0 && len(rs) > lim.DescriptionMax {
		alt = string(rs[:lim.DescriptionMax-1]) + "…"
	}
	if f.path == "" { // preview without downloads
		r.Log.Info("would upload media (not downloaded in preview)", "kind", f.ctype, "alt", alt)
		return "preview-media", nil
	}
	return r.M.Upload(ctx, f.path, f.ctype, alt)
}

// syncDeletes deletes the Mastodon copies of posts deleted on Bluesky
// (findings 1 and 10). A post counts as deleted only when its own PDS
// answers RecordNotFound; failed Mastodon deletes stay queued.
func (r *Runner) syncDeletes(ctx context.Context) {
	s := r.Store.S
	cut := r.now().Add(-r.Cfg.DeleteWindow)
	var cands []string
	for uri, p := range s.Posts {
		if (p.Status == state.Posted || p.Status == state.Pending) && len(p.Mastodon) > 0 && p.CreatedAt.After(cut) {
			cands = append(cands, uri)
		}
	}
	sort.Strings(cands)
	if len(cands) > 0 {
		exist, err := r.B.ExistingPosts(ctx, cands)
		if err != nil {
			r.Log.Error("cross-delete: cannot check posts", "error", err)
		} else {
			for _, uri := range cands {
				if exist[uri] {
					continue
				}
				gone, err := r.B.RecordGone(ctx, uri)
				switch {
				case err != nil:
					r.Log.Warn("cross-delete: cannot confirm deletion", "uri", uri, "error", err)
				case !gone:
					r.Log.Warn("cross-delete: missing from the AppView but still on the PDS, keeping", "uri", uri)
				default:
					s.Posts[uri].Status = state.Deleting
					r.save()
					r.Log.Info("deleted on bluesky, deleting on mastodon", "uri", uri, "statuses", len(s.Posts[uri].Mastodon))
				}
			}
		}
	}

	var del []string
	for uri, p := range s.Posts {
		if p.Status == state.Deleting {
			del = append(del, uri)
		}
	}
	sort.Strings(del)
	budget := r.Cfg.DeletesPerCycle
	for _, uri := range del {
		p := s.Posts[uri]
		for len(p.Mastodon) > 0 {
			if budget == 0 || r.now().Before(r.deleteBlock) || !r.deleteAllowed() {
				return
			}
			id := p.Mastodon[len(p.Mastodon)-1].ID
			err := r.M.Delete(ctx, id)
			budget--
			r.deletedAt = append(r.deletedAt, r.now())
			if err != nil && !errors.Is(err, mastodon.ErrNotFound) {
				if r.mastodonError("delete", uri, err, &r.deleteBlock) {
					return
				}
				break // logged as an error; retried next cycle
			}
			p.Mastodon = p.Mastodon[:len(p.Mastodon)-1]
			r.save()
		}
		if len(p.Mastodon) == 0 {
			p.Status = state.Deleted
			r.save()
			r.Log.Info("deleted on mastodon", "uri", uri)
		}
	}
}
