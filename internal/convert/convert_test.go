package convert

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/WhyElEss/go-bsky-mstdn-crossposter/internal/bsky"
)

const self = "did:plc:self"

func view(t *testing.T, js string) bsky.PostView {
	t.Helper()
	var pv bsky.PostView
	if err := json.Unmarshal([]byte(js), &pv); err != nil {
		t.Fatal(err)
	}
	return pv
}

// facet builds a facet JSON for the byte range of sub in text.
func facet(text, sub, feature string) string {
	s := strings.Index(text, sub)
	b, _ := json.Marshal(map[string]any{"index": map[string]int{"byteStart": s, "byteEnd": s + len(sub)}})
	return strings.TrimSuffix(string(b), "}") + `,"features":[` + feature + `]}`
}

func post(text, extra string) string {
	t, _ := json.Marshal(text)
	return `{"uri":"at://did:plc:self/app.bsky.feed.post/3abc","cid":"c1","author":{"did":"did:plc:self","handle":"me.test"},` +
		`"record":{"$type":"app.bsky.feed.post","text":` + string(t) + `,"createdAt":"2026-12-08T10:00:00Z"` + extra + `},` +
		`"indexedAt":"2026-12-08T10:00:01Z"`
}

// Finding 2: a shortened link before a mention, in Cyrillic with emoji,
// is restored and the mention stripped in one pass.
func TestFacetsOnePass(t *testing.T) {
	text := "Смотрите 🎉 example.com/very… и @friend.bsky.social тоже #Тег"
	facets := "[" + facet(text, "example.com/very…", `{"$type":"app.bsky.richtext.facet#link","uri":"https://example.com/very/long/path?q=1"}`) + "," +
		facet(text, "@friend.bsky.social", `{"$type":"app.bsky.richtext.facet#mention","did":"did:plc:friend"}`) + "," +
		facet(text, "#Тег", `{"$type":"app.bsky.richtext.facet#tag","tag":"Тег"}`) + "]"
	d, err := Build(view(t, post(text, `,"facets":`+facets)+"}"), self)
	if err != nil {
		t.Fatal(err)
	}
	want := "Смотрите 🎉 https://example.com/very/long/path?q=1 и friend.bsky.social тоже #Тег"
	if d.Text != want {
		t.Fatalf("text\n got %q\nwant %q", d.Text, want)
	}
	if len(d.Tags) != 1 || d.Tags[0] != "Тег" || len(d.Warnings) != 0 {
		t.Fatalf("tags %v warnings %v", d.Tags, d.Warnings)
	}
}

func TestFacetsBadOffsetsDoNotPanic(t *testing.T) {
	text := "привет мир"
	fs := []bsky.Facet{}
	json.Unmarshal([]byte(`[
	 {"index":{"byteStart":1,"byteEnd":3},"features":[{"$type":"app.bsky.richtext.facet#link","uri":"https://a"}]},
	 {"index":{"byteStart":0,"byteEnd":999},"features":[{"$type":"app.bsky.richtext.facet#link","uri":"https://b"}]},
	 {"index":{"byteStart":5,"byteEnd":2},"features":[]}]`), &fs)
	out, _, warns := ApplyFacets(text, fs)
	if out != text || len(warns) != 3 {
		t.Fatalf("out %q warns %v", out, warns)
	}
}

func TestOverlappingFacetIgnored(t *testing.T) {
	text := "aaa bbb"
	fs := []bsky.Facet{}
	json.Unmarshal([]byte(`[
	 {"index":{"byteStart":0,"byteEnd":5},"features":[{"$type":"app.bsky.richtext.facet#link","uri":"https://x.y"}]},
	 {"index":{"byteStart":4,"byteEnd":7},"features":[{"$type":"app.bsky.richtext.facet#mention","did":"d"}]}]`), &fs)
	out, _, warns := ApplyFacets(text, fs)
	if out != "https://x.ybb" || len(warns) != 1 {
		t.Fatalf("out %q warns %v", out, warns)
	}
}

func TestStopTags(t *testing.T) {
	cases := []struct {
		text string
		tags []string
		want bool
	}{
		{"hello #NoCrossPost", nil, true},
		{"hello #nocrosspost.", nil, true},
		{"#nocrosspost", nil, true},
		{"hello #nocrosspostx", nil, false},
		{"hello", []string{"NOCROSSPOST"}, true},
		{"тест #Приват! ok", nil, true},
		{"тест #приватно", nil, false},
		{"nocrosspost without hash", nil, false},
	}
	for _, c := range cases {
		_, got := StopTag(&Draft{Text: c.text, Tags: c.tags}, []string{"nocrosspost", "приват"})
		if got != c.want {
			t.Errorf("%q tags %v: got %v want %v", c.text, c.tags, got, c.want)
		}
	}
}

// Finding 6 and the lexicon: allow undefined -> anyone can reply.
func TestVisibilityFromThreadgate(t *testing.T) {
	cases := map[string]string{
		``: "public",
		`{"$type":"app.bsky.feed.threadgate","post":"at://x","createdAt":"2026-12-08T00:00:00Z"}`:                                                                            "public",
		`{"post":"at://x","createdAt":"2026-12-08T00:00:00Z","hiddenReplies":["at://y"]}`:                                                                                    "public",
		`{"post":"at://x","createdAt":"2026-12-08T00:00:00Z","allow":[]}`:                                                                                                    "private",
		`{"post":"at://x","createdAt":"2026-12-08T00:00:00Z","allow":[{"$type":"app.bsky.feed.threadgate#followerRule"}]}`:                                                   "private",
		`{"post":"at://x","createdAt":"2026-12-08T00:00:00Z","allow":[{"$type":"app.bsky.feed.threadgate#listRule","list":"at://l"}]}`:                                       "private",
		`{"post":"at://x","createdAt":"2026-12-08T00:00:00Z","allow":[{"$type":"app.bsky.feed.threadgate#mentionRule"},{"$type":"app.bsky.feed.threadgate#followingRule"}]}`: "private",
	}
	for rec, want := range cases {
		var tg *bsky.ThreadgateView
		if rec != "" {
			tg = &bsky.ThreadgateView{Record: json.RawMessage(rec)}
		}
		if got, _ := Visibility(tg); got != want {
			t.Errorf("%s: got %s want %s", rec, got, want)
		}
	}
	if MoreRestricted("public", "private") != "private" || MoreRestricted("private", "public") != "private" {
		t.Error("MoreRestricted")
	}
}

func TestImagesSensitiveLanguage(t *testing.T) {
	js := post("pics", `,"langs":["ru","en"],"labels":{"$type":"com.atproto.label.defs#selfLabels","values":[{"val":"nudity"}]}`) +
		`,"embed":{"$type":"app.bsky.embed.images#view","images":[{"thumb":"t","fullsize":"https://cdn/1@jpeg","alt":"one"},{"thumb":"t","fullsize":"https://cdn/2@jpeg","alt":""}]}}`
	d, err := Build(view(t, js), self)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Media) != 2 || d.Media[0].Alt != "one" || d.Media[0].Kind != Image || !d.Sensitive || d.Language != "ru" {
		t.Fatalf("%+v", d)
	}
}

func TestGalleryOfSix(t *testing.T) {
	items := []string{}
	for i := 0; i < 6; i++ {
		items = append(items, `{"thumbnail":"t","fullsize":"https://cdn/g","alt":"a","aspectRatio":{"width":1,"height":1}}`)
	}
	d, _ := Build(view(t, post("g", "")+`,"embed":{"$type":"app.bsky.embed.gallery#view","items":[`+strings.Join(items, ",")+`]}}`), self)
	if len(d.Media) != 6 {
		t.Fatalf("media %d", len(d.Media))
	}
}

func TestExternalLinkAppendedAndTenor(t *testing.T) {
	d, _ := Build(view(t, post("read this", "")+`,"embed":{"$type":"app.bsky.embed.external#view","external":{"uri":"https://blog.example/p","title":"T","description":"D"}}}`), self)
	if d.Text != "read this\nhttps://blog.example/p" {
		t.Fatalf("%q", d.Text)
	}
	d, _ = Build(view(t, post("https://blog.example/p", "")+`,"embed":{"$type":"app.bsky.embed.external#view","external":{"uri":"https://blog.example/p","title":"T","description":"D"}}}`), self)
	if d.Text != "https://blog.example/p" {
		t.Fatalf("duplicated link: %q", d.Text)
	}
	d, _ = Build(view(t, post("lol", "")+`,"embed":{"$type":"app.bsky.embed.external#view","external":{"uri":"https://media.tenor.com/abc/x.gif?hh=1","title":"T","description":"Alt: dancing cat"}}}`), self)
	if d.Text != "lol" || len(d.Media) != 1 || d.Media[0].Alt != "dancing cat" || d.Media[0].Kind != Image {
		t.Fatalf("tenor: %+v", d)
	}
}

func TestVideoFromRecord(t *testing.T) {
	js := post("clip", `,"embed":{"$type":"app.bsky.embed.video","video":{"$type":"blob","ref":{"$link":"bafkvid"},"mimeType":"video/mp4","size":12345},"alt":"a clip"}`) +
		`,"embed":{"$type":"app.bsky.embed.video#view","cid":"bafkvid","playlist":"https://video/p.m3u8","alt":"a clip"}}`
	d, _ := Build(view(t, js), self)
	if len(d.Media) != 1 || d.Media[0].Kind != Video || d.Media[0].BlobCID != "bafkvid" || d.Media[0].DID != self || d.Media[0].Size != 12345 || d.Media[0].Alt != "a clip" {
		t.Fatalf("%+v", d.Media)
	}
}

func quoteEmbed(author, labels string) string {
	return `,"embed":{"$type":"app.bsky.embed.record#view","record":{"$type":"app.bsky.embed.record#viewRecord","uri":"at://` + author +
		`/app.bsky.feed.post/3q","cid":"cq","author":{"did":"` + author + `","handle":"q.test"` + labels + `},"value":{},"indexedAt":"2026-12-08T00:00:00Z"}}}`
}

func TestQuotes(t *testing.T) {
	d, _ := Build(view(t, post("my quote https://bsky.app/profile/q.test/post/3q", "")+quoteEmbed(self, "")), self)
	if d.Quote == nil || !d.Quote.Own || d.Text != "my quote" {
		t.Fatalf("own quote: %+v %q", d.Quote, d.Text)
	}
	d, _ = Build(view(t, post("look", "")+quoteEmbed("did:plc:other", "")), self)
	if d.Quote == nil || d.Quote.Own || !d.Quote.Open || d.Quote.Link != "https://bsky.app/profile/q.test/post/3q" {
		t.Fatalf("other quote: %+v", d.Quote)
	}
	d, _ = Build(view(t, post("look", "")+quoteEmbed("did:plc:other", `,"labels":[{"src":"did:plc:other","uri":"at://did:plc:other","val":"!no-unauthenticated","cts":"2026-01-01T00:00:00Z"}]`)), self)
	if d.Quote == nil || d.Quote.Open {
		t.Fatalf("closed quote: %+v", d.Quote)
	}
	for _, rec := range []string{
		`{"$type":"app.bsky.embed.record#viewNotFound","uri":"at://x/app.bsky.feed.post/1","notFound":true}`,
		`{"$type":"app.bsky.embed.record#viewBlocked","uri":"at://x/app.bsky.feed.post/1","blocked":true,"author":{"did":"did:plc:x"}}`,
		`{"$type":"app.bsky.feed.defs#generatorView","uri":"at://x/app.bsky.feed.generator/f","cid":"c","did":"did:web:f","creator":{"did":"x","handle":"x"},"displayName":"F","indexedAt":"2026-01-01T00:00:00Z"}`,
	} {
		d, err := Build(view(t, post("x", "")+`,"embed":{"$type":"app.bsky.embed.record#view","record":`+rec+`}}`), self)
		if err != nil || d.Quote != nil || d.Text != "x" {
			t.Fatalf("%s: %+v %v", rec, d, err)
		}
	}
}

func TestRecordWithMedia(t *testing.T) {
	js := post("both", "") + `,"embed":{"$type":"app.bsky.embed.recordWithMedia#view","record":{"record":{"$type":"app.bsky.embed.record#viewRecord","uri":"at://did:plc:other/app.bsky.feed.post/3q","cid":"c","author":{"did":"did:plc:other","handle":"o.test"},"value":{},"indexedAt":"2026-01-01T00:00:00Z"}},` +
		`"media":{"$type":"app.bsky.embed.images#view","images":[{"thumb":"t","fullsize":"https://cdn/1","alt":"x"}]}}}`
	d, _ := Build(view(t, js), self)
	if d.Quote == nil || d.Quote.AuthorDID != "did:plc:other" || len(d.Media) != 1 {
		t.Fatalf("%+v", d)
	}
}

func TestReplyParentAndLink(t *testing.T) {
	d, _ := Build(view(t, post("r", `,"reply":{"root":{"uri":"at://did:plc:self/app.bsky.feed.post/1","cid":"a"},"parent":{"uri":"at://did:plc:self/app.bsky.feed.post/2","cid":"b"}}`)+"}"), self)
	if d.Parent != "at://did:plc:self/app.bsky.feed.post/2" || d.Link != "https://bsky.app/profile/me.test/post/3abc" {
		t.Fatalf("%+v", d)
	}
}

// Review 2026-12-08 #3: the app's GIF picker uses KLIPY since Tenor's API
// closed; the stored URI carries hh/ww/mp4/webm, the file is without them.
func TestGIFURL(t *testing.T) {
	cases := map[string]string{
		"https://static.klipy.com/ii/4e7bea9f7a3371424e6c16ebc93252fe/a1/b2/abc.gif?hh=200&ww=300&mp4=abcd&webm=abce": "https://static.klipy.com/ii/4e7bea9f7a3371424e6c16ebc93252fe/a1/b2/abc.gif",
		"https://media.tenor.com/abcdEF/cat.gif?hh=1&ww=2":                                                            "https://media.tenor.com/abcdEF/cat.gif",
		"https://static.klipy.com/other/x.gif":                                                                        "",
		"https://media.tenor.com/abc/x.mp4":                                                                           "",
		"https://blog.example/x.gif":                                                                                  "",
		"http://static.klipy.com/ii/x.gif":                                                                            "",
	}
	for in, want := range cases {
		got, ok := GIFURL(in)
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v want %q", in, got, ok, want)
		}
	}
	d, _ := Build(view(t, post("lol", "")+`,"embed":{"$type":"app.bsky.embed.external#view","external":{"uri":"https://static.klipy.com/ii/h/a/b/c.gif?hh=1&ww=2","title":"T","description":"Alt: cat"}}}`), self)
	if d.Text != "lol" || len(d.Media) != 1 || d.Media[0].URL != "https://static.klipy.com/ii/h/a/b/c.gif" || d.Media[0].Alt != "cat" {
		t.Fatalf("klipy: %+v", d)
	}
}

// Review 2026-12-08 #2: a label put on the post by a moderation service
// (postView.labels, not a self-label) marks the copy sensitive.
func TestModerationLabelMarksSensitive(t *testing.T) {
	js := post("pic", "") + `,"labels":[{"src":"did:plc:ar7c4by46qjdydhdevvrndac","uri":"at://did:plc:self/app.bsky.feed.post/3abc","val":"porn","cts":"2026-12-08T10:00:02Z"}]}`
	d, _ := Build(view(t, js), self)
	if !d.Sensitive {
		t.Fatal("moderation label porn did not mark the post sensitive")
	}
	js = post("pic", "") + `,"labels":[{"src":"did:plc:x","val":"porn","neg":true},{"src":"did:plc:x","val":"!no-unauthenticated"}]}`
	if d, _ = Build(view(t, js), self); d.Sensitive {
		t.Fatal("negated or unrelated label marked the post sensitive")
	}
}
