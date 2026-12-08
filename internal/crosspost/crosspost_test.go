package crosspost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/bsky"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/config"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/httpx"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/mastodon"
	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/state"
)

const me = "did:plc:me"

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// ---- fakes ----

type fakeB struct {
	feed     []bsky.FeedViewPost
	missing  map[string]bool // not returned by getPosts
	gone     map[string]bool // RecordNotFound on the PDS
	goneErr  error
	existErr error
	blob     string
}

func (f *fakeB) Self(context.Context) (string, string, error) { return me, "me.test", nil }
func (f *fakeB) AuthorFeed(context.Context, string, int) ([]bsky.FeedViewPost, error) {
	return append([]bsky.FeedViewPost(nil), f.feed...), nil
}
func (f *fakeB) ExistingPosts(_ context.Context, uris []string) (map[string]bool, error) {
	if f.existErr != nil {
		return nil, f.existErr
	}
	m := map[string]bool{}
	for _, u := range uris {
		if !f.missing[u] {
			m[u] = true
		}
	}
	return m, nil
}
func (f *fakeB) RecordGone(_ context.Context, uri string) (bool, error) {
	if f.goneErr != nil {
		return false, f.goneErr
	}
	return f.gone[uri], nil
}
func (f *fakeB) DownloadBlob(_ context.Context, did, cid string, max int64, w io.Writer) (string, error) {
	io.WriteString(w, f.blob)
	return "video/mp4", nil
}

type sent struct {
	mastodon.NewStatus
	key, id string
}

type fakeM struct {
	sent      []sent
	byKey     map[string]string
	uploads   []string
	reblogs   []string
	deleted   []string
	failText  string // PostStatus fails when the text contains this
	failErr   error
	deleteErr error
	reblogErr error
	n         int
	onPost    func(mastodon.NewStatus) error
}

func newM() *fakeM { return &fakeM{byKey: map[string]string{}} }

func (m *fakeM) Limits(context.Context) (mastodon.Limits, error) { return mastodon.DefaultLimits, nil }
func (m *fakeM) Upload(_ context.Context, path, ct, alt string) (string, error) {
	m.n++
	id := fmt.Sprintf("m%d", m.n)
	m.uploads = append(m.uploads, ct+"|"+alt)
	return id, nil
}
func (m *fakeM) PostStatus(_ context.Context, s mastodon.NewStatus, key string) (mastodon.Status, error) {
	if m.onPost != nil {
		if err := m.onPost(s); err != nil {
			return mastodon.Status{}, err
		}
	}
	if m.failText != "" && strings.Contains(s.Text, m.failText) {
		return mastodon.Status{}, m.failErr
	}
	if id, ok := m.byKey[key]; ok { // Idempotency-Key: same answer
		return mastodon.Status{ID: id, URL: "https://m/" + id}, nil
	}
	m.n++
	id := fmt.Sprintf("s%d", m.n)
	m.byKey[key] = id
	m.sent = append(m.sent, sent{s, key, id})
	return mastodon.Status{ID: id, URL: "https://m/" + id}, nil
}
func (m *fakeM) Reblog(_ context.Context, id string) (mastodon.Status, error) {
	if m.reblogErr != nil {
		m.reblogs = append(m.reblogs, "failed-"+id)
		return mastodon.Status{}, m.reblogErr
	}
	m.reblogs = append(m.reblogs, id)
	return mastodon.Status{ID: "rb-" + id}, nil
}
func (m *fakeM) Delete(_ context.Context, id string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.deleted = append(m.deleted, id)
	return nil
}

// ---- helpers ----

type env struct {
	r   *Runner
	b   *fakeB
	m   *fakeM
	now time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Load(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{b: &fakeB{missing: map[string]bool{}, gone: map[string]bool{}}, m: newM(), now: t0}
	cfg := &config.Config{PostTimeLimit: 12 * time.Hour, CrossDelete: true, DeleteWindow: 30 * 24 * time.Hour,
		DeletesPerCycle: 10, SkipTags: []string{"nocrosspost"}, MaxRetries: 3, DataDir: dir}
	e.r = &Runner{Cfg: cfg, B: e.b, M: e.m, Store: st, Now: func() time.Time { return e.now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Fetch: func(_ context.Context, url string, max int64, w io.Writer) (string, error) {
			if strings.Contains(url, "huge") {
				return "", fmt.Errorf("%w: test", bsky.ErrTooLarge)
			}
			io.WriteString(w, "IMG")
			return "image/jpeg", nil
		}}
	return e
}

func (e *env) cycle(t *testing.T) {
	t.Helper()
	if err := e.r.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// baseline runs the first cycle on an empty feed (nothing to remember).
func (e *env) baseline(t *testing.T) {
	t.Helper()
	e.cycle(t)
	e.now = e.now.Add(time.Minute)
}

func uri(rkey string) string { return "at://" + me + "/app.bsky.feed.post/" + rkey }

type opt func(rec map[string]any, pv *bsky.PostView)

func reply(parent string) opt {
	return func(rec map[string]any, _ *bsky.PostView) {
		rec["reply"] = map[string]any{"root": map[string]string{"uri": parent, "cid": "c"}, "parent": map[string]string{"uri": parent, "cid": "c"}}
	}
}

func embed(js string) opt {
	return func(_ map[string]any, pv *bsky.PostView) {
		pv.Embed = &bsky.EmbedView{}
		if err := json.Unmarshal([]byte(js), pv.Embed); err != nil {
			panic(err)
		}
	}
}

func gate(rec string) opt {
	return func(_ map[string]any, pv *bsky.PostView) {
		pv.Threadgate = &bsky.ThreadgateView{Record: json.RawMessage(rec)}
	}
}

func author(did string) opt {
	return func(_ map[string]any, pv *bsky.PostView) { pv.Author = bsky.ProfileBasic{DID: did, Handle: "x.test"} }
}

func mkPost(rkey, text string, at time.Time, opts ...opt) bsky.PostView {
	rec := map[string]any{"$type": "app.bsky.feed.post", "text": text, "createdAt": at.Format(time.RFC3339)}
	pv := bsky.PostView{URI: uri(rkey), CID: "cid-" + rkey, Author: bsky.ProfileBasic{DID: me, Handle: "me.test"}, IndexedAt: at}
	for _, o := range opts {
		o(rec, &pv)
	}
	if !strings.HasPrefix(pv.URI, "at://"+pv.Author.DID) {
		pv.URI = "at://" + pv.Author.DID + "/app.bsky.feed.post/" + rkey
	}
	pv.Record, _ = json.Marshal(rec)
	return pv
}

func item(pv bsky.PostView) bsky.FeedViewPost { return bsky.FeedViewPost{Post: pv} }

func repostOf(pv bsky.PostView, at time.Time) bsky.FeedViewPost {
	return bsky.FeedViewPost{Post: pv, Reason: &bsky.Reason{Type: bsky.TypeReasonRepost, By: bsky.ProfileBasic{DID: me}, IndexedAt: at,
		URI: "at://" + me + "/app.bsky.feed.repost/" + at.Format("150405")}}
}

func (e *env) post(rkey string) *state.Post { return e.r.Store.S.Posts[uri(rkey)] }

// ---- tests ----

// Requirement 3: the first run remembers the feed and sends nothing.
func TestFirstRunSendsNothing(t *testing.T) {
	e := newEnv(t)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("a", "old one", t0.Add(-time.Minute))), item(mkPost("b", "old two", t0.Add(-2*time.Minute)))}
	e.cycle(t)
	if len(e.m.sent) != 0 || e.r.Store.IsNew() || e.post("a").Status != state.Baseline {
		t.Fatalf("sent %v state %+v", e.m.sent, e.r.Store.S)
	}
	e.now = e.now.Add(5 * time.Minute)
	e.cycle(t)
	if len(e.m.sent) != 0 {
		t.Fatalf("baseline post sent on second run: %v", e.m.sent)
	}
	// Reloaded from disk it is still not new.
	st, _ := state.Load(e.r.Store.Path)
	if st.IsNew() || st.S.Posts[uri("a")].Status != state.Baseline {
		t.Fatal("baseline not persisted")
	}
}

func TestNewPostThreadAndVisibility(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	root := mkPost("r", "root #Tag", t0, gate(`{"post":"x","createdAt":"2026-12-08T00:00:00Z","allow":[{"$type":"app.bsky.feed.threadgate#followerRule"}]}`))
	child := mkPost("c", "child", t0.Add(time.Second), reply(uri("r")))
	e.b.feed = []bsky.FeedViewPost{item(child), item(root)} // newest first, as the API
	e.cycle(t)
	if len(e.m.sent) != 2 {
		t.Fatalf("sent %+v", e.m.sent)
	}
	if e.m.sent[0].Text != "root #Tag" || e.m.sent[0].Visibility != "private" {
		t.Fatalf("root %+v", e.m.sent[0])
	}
	// The reply continues the thread and keeps the root's restriction.
	if e.m.sent[1].InReplyTo != e.m.sent[0].id || e.m.sent[1].Visibility != "private" {
		t.Fatalf("child %+v", e.m.sent[1])
	}
	e.cycle(t)
	if len(e.m.sent) != 2 {
		t.Fatal("posted twice")
	}
}

// Finding 8: a stop tag on the root keeps the whole thread below it off Mastodon.
func TestStopTagSkipsThread(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.b.feed = []bsky.FeedViewPost{
		item(mkPost("r", "secret #NoCrossPost", t0)),
		item(mkPost("c1", "child", t0.Add(time.Second), reply(uri("r")))),
		item(mkPost("c2", "grandchild", t0.Add(2*time.Second), reply(uri("c1")))),
	}
	e.cycle(t)
	if len(e.m.sent) != 0 {
		t.Fatalf("sent %+v", e.m.sent)
	}
	for _, k := range []string{"r", "c1", "c2"} {
		if p := e.post(k); p == nil || p.Status != state.Skipped {
			t.Fatalf("%s: %+v", k, p)
		}
	}
}

// Finding 3: replies to others (even blocked authors) are skipped quietly,
// and one failing post does not stop the next.
func TestReplyToOthersAndFailureIsolation(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	other := "at://did:plc:blocked/app.bsky.feed.post/x"
	toOther := mkPost("o", "hi", t0, func(rec map[string]any, _ *bsky.PostView) {
		rec["reply"] = map[string]any{"root": map[string]string{"uri": other, "cid": "c"}, "parent": map[string]string{"uri": other, "cid": "c"}}
	})
	bad := mkPost("bad", "this BREAKS", t0.Add(time.Second))
	good := mkPost("good", "fine", t0.Add(2*time.Second))
	e.m.failText, e.m.failErr = "BREAKS", errors.New("HTTP 500")
	e.b.feed = []bsky.FeedViewPost{item(toOther), item(bad), item(good)}
	e.cycle(t)
	if len(e.m.sent) != 1 || e.m.sent[0].Text != "fine" {
		t.Fatalf("sent %+v", e.m.sent)
	}
	if e.post("o").Status != state.Skipped || e.post("bad").Status != state.Pending || e.post("bad").Attempts != 1 {
		t.Fatalf("o %+v bad %+v", e.post("o"), e.post("bad"))
	}
	e.cycle(t)
	e.cycle(t)
	if e.post("bad").Status != state.Failed {
		t.Fatalf("bad after retries: %+v", e.post("bad"))
	}
}

func TestPanicInOnePostIsContained(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.r.Fetch = func(context.Context, string, int64, io.Writer) (string, error) { panic("boom") }
	img := mkPost("img", "pic", t0, embed(`{"$type":"app.bsky.embed.images#view","images":[{"fullsize":"https://cdn/x","alt":""}]}`))
	e.b.feed = []bsky.FeedViewPost{item(img), item(mkPost("next", "after", t0.Add(time.Second)))}
	e.cycle(t)
	if len(e.m.sent) != 1 || e.m.sent[0].Text != "after" {
		t.Fatalf("sent %+v", e.m.sent)
	}
}

// A crash or failure in the middle of a long post resumes at the next part,
// without reposting the parts already on Mastodon.
func TestResumeLongPost(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	text := strings.Repeat("a", 400) + "\n" + strings.Repeat("b", 400) + "\n" + strings.Repeat("c", 400)
	calls := 0
	e.m.onPost = func(mastodon.NewStatus) error {
		calls++
		if calls == 2 {
			return errors.New("HTTP 502")
		}
		return nil
	}
	e.b.feed = []bsky.FeedViewPost{item(mkPost("long", text, t0))}
	e.cycle(t)
	p := e.post("long")
	if p.Status != state.Pending || len(p.Mastodon) != 1 {
		t.Fatalf("after failure %+v", p)
	}
	e.cycle(t)
	if p = e.post("long"); p.Status != state.Posted || len(p.Mastodon) != 3 || len(e.m.sent) != 3 {
		t.Fatalf("after resume %+v sent %d", p, len(e.m.sent))
	}
	if e.m.sent[1].InReplyTo != e.m.sent[0].id || e.m.sent[2].InReplyTo != e.m.sent[1].id {
		t.Fatal("parts not chained")
	}
}

// Requirement: SIGTERM in the middle stops without counting an attempt and
// with the state on disk.
func TestCancelMidPostKeepsState(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	e.m.onPost = func(mastodon.NewStatus) error {
		calls++
		if calls == 2 {
			cancel()
			return fmt.Errorf("post: %w", context.Canceled)
		}
		return nil
	}
	text := strings.Repeat("a", 400) + "\n" + strings.Repeat("b", 400)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("long", text, t0)), item(mkPost("z", "later", t0.Add(time.Second)))}
	e.r.Cycle(ctx)
	st, _ := state.Load(e.r.Store.Path)
	p := st.S.Posts[uri("long")]
	if p == nil || p.Status != state.Pending || len(p.Mastodon) != 1 || p.Attempts != 0 {
		t.Fatalf("on disk: %+v", p)
	}
	if st.S.Posts[uri("z")] != nil {
		t.Fatal("kept sending after cancel")
	}
}

func TestRateLimitPausesWrites(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.m.failText = "one"
	e.m.failErr = &httpx.StatusError{Code: 429, RetryAfter: time.Hour}
	e.b.feed = []bsky.FeedViewPost{item(mkPost("1", "one", t0)), item(mkPost("2", "two", t0.Add(time.Second)))}
	e.cycle(t)
	if len(e.m.sent) != 0 || e.post("1").Attempts != 0 {
		t.Fatalf("sent %+v p %+v", e.m.sent, e.post("1"))
	}
	e.m.failText = ""
	e.now = e.now.Add(30 * time.Minute)
	e.cycle(t)
	if len(e.m.sent) != 0 {
		t.Fatal("wrote during the rate-limit pause")
	}
	e.now = e.now.Add(31 * time.Minute)
	e.cycle(t)
	if len(e.m.sent) != 2 {
		t.Fatalf("after pause sent %d", len(e.m.sent))
	}
}

// Finding 1: deletion works in a cycle with no new posts; finding 10: a
// failed Mastodon delete is kept and retried.
func TestCrossDeleteWithoutNewPosts(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	long := strings.Repeat("a", 400) + "\n" + strings.Repeat("b", 400)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("d", long, t0)), item(mkPost("keep", "stay", t0))}
	e.cycle(t)
	ids := e.post("d").Mastodon
	if len(ids) != 2 {
		t.Fatalf("%+v", ids)
	}
	// Deleted on Bluesky; the feed no longer has it and nothing is new.
	e.b.feed = []bsky.FeedViewPost{item(mkPost("keep", "stay", t0))}
	e.b.missing[uri("d")], e.b.gone[uri("d")] = true, true
	e.m.deleteErr = &httpx.StatusError{Code: 500}
	e.cycle(t)
	if e.post("d").Status != state.Deleting || len(e.post("d").Mastodon) != 2 {
		t.Fatalf("after failed delete %+v", e.post("d"))
	}
	e.m.deleteErr = nil
	e.cycle(t)
	if e.post("d").Status != state.Deleted || len(e.m.deleted) != 2 || e.m.deleted[0] != ids[1].ID {
		t.Fatalf("deleted %v post %+v", e.m.deleted, e.post("d"))
	}
	if e.post("keep").Status != state.Posted {
		t.Fatal("kept post touched")
	}
}

// Missing from the AppView is not enough: the PDS must say RecordNotFound.
func TestCrossDeleteNeedsPDSConfirmation(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("p", "x", t0))}
	e.cycle(t)
	e.b.missing[uri("p")] = true // AppView glitch, PDS still has it
	e.cycle(t)
	e.b.goneErr = errors.New("timeout")
	e.b.gone[uri("p")] = true
	e.cycle(t)
	if len(e.m.deleted) != 0 || e.post("p").Status != state.Posted {
		t.Fatalf("deleted %v", e.m.deleted)
	}
}

func TestQuotes(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	quote := func(did string, labels string) opt {
		return embed(`{"$type":"app.bsky.embed.record#view","record":{"$type":"app.bsky.embed.record#viewRecord","uri":"at://` + did +
			`/app.bsky.feed.post/q","cid":"c","author":{"did":"` + did + `","handle":"q.test"` + labels + `},"value":{},"indexedAt":"2026-12-08T00:00:00Z"}}`)
	}
	orig := mkPost("q", "original", t0)
	ownQuote := mkPost("oq", "about my post", t0.Add(time.Second), quote(me, ""))
	threadQuote := mkPost("tq", "in thread", t0.Add(2*time.Second), reply(uri("oq")), quote(me, ""))
	open := mkPost("fo", "theirs", t0.Add(3*time.Second), quote("did:plc:o", ""))
	closed := mkPost("fc", "hidden", t0.Add(4*time.Second), quote("did:plc:o", `,"labels":[{"val":"!no-unauthenticated"}]`))
	e.b.feed = []bsky.FeedViewPost{item(orig), item(ownQuote), item(threadQuote), item(open), item(closed)}
	e.cycle(t)
	if len(e.m.sent) != 4 {
		t.Fatalf("sent %+v", e.m.sent)
	}
	origID := e.post("q").Mastodon[0]
	if e.m.sent[1].InReplyTo != origID.ID || e.m.sent[1].Text != "about my post" {
		t.Fatalf("own quote %+v", e.m.sent[1])
	}
	if e.m.sent[2].InReplyTo != e.post("oq").Mastodon[0].ID || !strings.HasSuffix(e.m.sent[2].Text, "\n"+origID.URL) {
		t.Fatalf("quote in thread %+v", e.m.sent[2])
	}
	if !strings.HasSuffix(e.m.sent[3].Text, "https://bsky.app/profile/q.test/post/q") {
		t.Fatalf("open quote %+v", e.m.sent[3])
	}
	if e.post("fc").Status != state.Skipped {
		t.Fatalf("closed quote %+v", e.post("fc"))
	}
}

func TestReposts(t *testing.T) {
	e := newEnv(t)
	pre := mkPost("pre", "before first run", t0.Add(-time.Hour))
	e.b.feed = []bsky.FeedViewPost{item(pre)}
	e.baseline(t)
	mine := mkPost("mine", "mine", t0)
	theirs := mkPost("t", "theirs", t0, author("did:plc:other"))
	e.b.feed = []bsky.FeedViewPost{item(mine)}
	e.cycle(t)
	e.b.feed = []bsky.FeedViewPost{repostOf(mine, t0.Add(time.Minute)), repostOf(theirs, t0.Add(2*time.Minute)),
		repostOf(pre, t0.Add(3*time.Minute)), item(mine)}
	e.cycle(t)
	if len(e.m.reblogs) != 1 || e.m.reblogs[0] != e.post("mine").Mastodon[0].ID {
		t.Fatalf("reblogs %v", e.m.reblogs)
	}
	if len(e.m.sent) != 1 {
		t.Fatalf("sent %+v", e.m.sent)
	}
	e.cycle(t)
	if len(e.m.reblogs) != 1 {
		t.Fatal("reblogged twice")
	}
}

func TestMediaGroupsAndTooLarge(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	var imgs []string
	for i := 0; i < 6; i++ {
		imgs = append(imgs, fmt.Sprintf(`{"fullsize":"https://cdn/%d","alt":"alt %d"}`, i, i))
	}
	six := mkPost("six", "six pics", t0, embed(`{"$type":"app.bsky.embed.gallery#view","items":[`+strings.Join(imgs, ",")+`]}`))
	huge := mkPost("huge", "big gif", t0.Add(time.Second), embed(`{"$type":"app.bsky.embed.external#view","external":{"uri":"https://media.tenor.com/huge/a.gif","title":"","description":"Alt: cat"}}`))
	e.b.feed = []bsky.FeedViewPost{item(six), item(huge)}
	e.cycle(t)
	if len(e.m.sent) != 3 {
		t.Fatalf("sent %+v", e.m.sent)
	}
	if len(e.m.sent[0].MediaIDs) != 4 || len(e.m.sent[1].MediaIDs) != 2 || e.m.sent[1].Text != "" || e.m.sent[1].InReplyTo != e.m.sent[0].id {
		t.Fatalf("groups %+v", e.m.sent[:2])
	}
	if e.m.uploads[0] != "image/jpeg|alt 0" {
		t.Fatalf("uploads %v", e.m.uploads)
	}
	if e.m.sent[2].Text != "big gif\nhttps://bsky.app/profile/me.test/post/huge" || len(e.m.sent[2].MediaIDs) != 0 {
		t.Fatalf("too large %+v", e.m.sent[2])
	}
}

func TestOldPostsSkipped(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("old", "late", t0.Add(-13*time.Hour)))}
	e.cycle(t)
	if len(e.m.sent) != 0 || e.post("old").Status != state.Skipped {
		t.Fatalf("%+v", e.post("old"))
	}
}

// Entries older than the prune age but still in the feed stay in the state:
// otherwise every cycle records, logs and saves them again (seen on the Pi
// 2026-12-07 with posts older than DELETE_WINDOW + 48h in the newest 100).
func TestOldFeedItemsHandledOnce(t *testing.T) {
	e := newEnv(t)
	logs := &strings.Builder{}
	e.r.Log = slog.New(slog.NewTextHandler(logs, nil))
	old := t0.Add(-60 * 24 * time.Hour)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("old", "ancient", old)),
		repostOf(mkPost("theirs", "x", old, author("did:plc:other")), old)}
	e.baseline(t)
	for i := 0; i < 3; i++ {
		e.now = e.now.Add(5 * time.Minute)
		e.cycle(t)
	}
	if e.post("old") == nil || e.post("old").Status != state.Baseline || len(e.r.Store.S.Reposts) != 1 {
		t.Fatalf("posts %v reposts %v", e.r.Store.S.Posts, e.r.Store.S.Reposts)
	}
	if strings.Contains(logs.String(), "not crossposted") || strings.Contains(logs.String(), "msg=repost") {
		t.Fatalf("old feed items handled again:\n%s", logs.String())
	}
}

func TestOtherAccountRefused(t *testing.T) {
	e := newEnv(t)
	e.r.Store.S.DID = "did:plc:someoneelse"
	if err := e.r.Cycle(context.Background()); !errors.Is(err, ErrOtherAccount) {
		t.Fatalf("got %v", err)
	}
}

func TestDryRunWritesNothingButChains(t *testing.T) {
	e := newEnv(t)
	logs := &strings.Builder{}
	e.r.M = &DryRun{Real: e.m, Log: slog.New(slog.NewTextHandler(logs, nil))}
	e.baseline(t)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("r", "root", t0)), item(mkPost("c", "child", t0.Add(time.Second), reply(uri("r"))))}
	e.cycle(t)
	if len(e.m.sent) != 0 {
		t.Fatal("dry run posted")
	}
	out := logs.String()
	if strings.Count(out, "would post") != 2 || !strings.Contains(out, "reply_to=dry-status-1") {
		t.Fatalf("log:\n%s", out)
	}
}

// Review 2026-12-08 #10: a retry reuses the media already uploaded instead
// of uploading it again (30 uploads per 30 minutes).
func TestUploadsReusedOnRetry(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	img := mkPost("img", "pic", t0, embed(`{"$type":"app.bsky.embed.images#view","images":[{"fullsize":"https://cdn/x","alt":"a"},{"fullsize":"https://cdn/y","alt":"b"}]}`))
	e.m.failText, e.m.failErr = "pic", errors.New("HTTP 500")
	e.b.feed = []bsky.FeedViewPost{item(img)}
	e.cycle(t)
	if len(e.m.uploads) != 2 || len(e.post("img").Uploads) != 1 {
		t.Fatalf("uploads %v state %+v", e.m.uploads, e.post("img"))
	}
	e.m.failText = ""
	e.now = e.now.Add(5 * time.Minute)
	e.cycle(t)
	p := e.post("img")
	if len(e.m.uploads) != 2 {
		t.Fatalf("uploaded again on retry: %v", e.m.uploads)
	}
	if p.Status != state.Posted || len(e.m.sent) != 1 || strings.Join(e.m.sent[0].MediaIDs, ",") != "m1,m2" || p.Uploads != nil {
		t.Fatalf("sent %+v post %+v", e.m.sent, p)
	}
	// Older than an hour: uploaded again (Mastodon may have dropped them).
	e2 := newEnv(t)
	e2.baseline(t)
	e2.m.failText, e2.m.failErr = "pic", errors.New("HTTP 500")
	e2.b.feed = []bsky.FeedViewPost{item(mkPost("img", "pic", e2.now, embed(`{"$type":"app.bsky.embed.images#view","images":[{"fullsize":"https://cdn/x","alt":"a"}]}`)))}
	e2.cycle(t)
	e2.m.failText = ""
	e2.now = e2.now.Add(2 * time.Hour)
	e2.cycle(t)
	if len(e2.m.uploads) != 2 {
		t.Fatalf("stale upload reused: %v", e2.m.uploads)
	}
}

// Review 2026-12-08 #11: a reblog that keeps failing is given up after
// MAX_RETRIES instead of being tried (and logged) every cycle.
func TestReblogFailuresCounted(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	mine := mkPost("mine", "mine", t0)
	e.b.feed = []bsky.FeedViewPost{item(mine)}
	e.cycle(t)
	e.m.reblogErr = &httpx.StatusError{Code: 500}
	e.b.feed = []bsky.FeedViewPost{repostOf(mine, t0.Add(time.Minute)), item(mine)}
	for i := 0; i < 6; i++ {
		e.now = e.now.Add(5 * time.Minute)
		e.cycle(t)
	}
	if len(e.m.reblogs) != 3 {
		t.Fatalf("reblog tried %d times, want MaxRetries=3: %v", len(e.m.reblogs), e.m.reblogs)
	}
	for _, rp := range e.r.Store.S.Reposts {
		if rp.Status != state.Failed || rp.Attempts != 3 {
			t.Fatalf("repost %+v", rp)
		}
	}
	// A transient failure followed by success reblogs once.
	e2 := newEnv(t)
	e2.baseline(t)
	e2.b.feed = []bsky.FeedViewPost{item(mine)}
	e2.cycle(t)
	e2.m.reblogErr = &httpx.StatusError{Code: 502}
	e2.b.feed = []bsky.FeedViewPost{repostOf(mine, t0.Add(time.Minute)), item(mine)}
	e2.cycle(t)
	e2.m.reblogErr = nil
	e2.cycle(t)
	e2.cycle(t)
	if len(e2.m.reblogs) != 2 || e2.m.reblogs[1] != e2.post("mine").Mastodon[0].ID {
		t.Fatalf("reblogs %v", e2.m.reblogs)
	}
}

// Review 2026-12-08 #5: Mastodon limits deletes on their own; a 429 on a
// delete pauses deletes, not new posts.
func TestDeleteRateLimitDoesNotStopPosts(t *testing.T) {
	e := newEnv(t)
	e.baseline(t)
	e.b.feed = []bsky.FeedViewPost{item(mkPost("d", "to delete", t0))}
	e.cycle(t)
	e.b.missing[uri("d")], e.b.gone[uri("d")] = true, true
	e.m.deleteErr = &httpx.StatusError{Code: 429, RetryAfter: 20 * time.Minute}
	e.b.feed = []bsky.FeedViewPost{item(mkPost("new", "fresh", t0.Add(time.Minute)))}
	e.cycle(t)
	if len(e.m.sent) != 2 || e.m.sent[1].Text != "fresh" {
		t.Fatalf("new post not sent after a delete 429: %+v", e.m.sent)
	}
	e.m.deleteErr = nil
	e.now = e.now.Add(5 * time.Minute)
	e.cycle(t)
	if len(e.m.deleted) != 0 {
		t.Fatal("deleted during the delete pause")
	}
	e.now = e.now.Add(20 * time.Minute)
	e.cycle(t)
	if len(e.m.deleted) != 1 || e.post("d").Status != state.Deleted {
		t.Fatalf("deleted %v post %+v", e.m.deleted, e.post("d"))
	}
}

// Review 2026-12-08 #5: at the shortest interval (30 s, one delete per
// cycle) no 30-minute window holds more than 30 deletes.
func TestDeleteWindowLimit(t *testing.T) {
	e := newEnv(t)
	e.r.Cfg.DeletesPerCycle = 1
	e.baseline(t)
	var feed []bsky.FeedViewPost
	for i := 0; i < 50; i++ {
		feed = append(feed, item(mkPost(fmt.Sprintf("p%02d", i), fmt.Sprintf("post %d", i), t0.Add(time.Duration(i)*time.Second))))
	}
	e.b.feed = feed
	e.cycle(t)
	for i := 0; i < 50; i++ {
		e.b.missing[uri(fmt.Sprintf("p%02d", i))], e.b.gone[uri(fmt.Sprintf("p%02d", i))] = true, true
	}
	e.b.feed = nil
	var at []time.Time
	for c := 0; c < 120; c++ { // 60 minutes of 30-second cycles
		before := len(e.m.deleted)
		e.cycle(t)
		for range len(e.m.deleted) - before {
			at = append(at, e.now)
		}
		e.now = e.now.Add(30 * time.Second)
	}
	for i := range at {
		n := 0
		for _, x := range at[i:] {
			if x.Sub(at[i]) < 30*time.Minute {
				n++
			}
		}
		if n > 30 {
			t.Fatalf("%d deletes in the 30 minutes from %s", n, at[i].Format(time.TimeOnly))
		}
	}
	if len(at) < 31 {
		t.Fatalf("only %d deletes in an hour, want the limit used", len(at))
	}
}
