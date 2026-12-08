package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadMissingIsNew(t *testing.T) {
	st, err := Load(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !st.IsNew() || st.S.Posts == nil || st.S.Reposts == nil {
		t.Fatalf("want empty new state, got %+v", st.S)
	}
}

// Finding 4 and 15: the file is replaced atomically and is readable only by
// its owner.
func TestSaveRoundTripAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, _ := Load(path)
	st.S.DID = "did:plc:abc"
	st.S.BaselineAt = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	st.S.Posts["at://did:plc:abc/app.bsky.feed.post/1"] = &Post{Status: Posted, Mastodon: []Status{{ID: "1", URL: "u"}}}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	st2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if st2.IsNew() || st2.S.Posts["at://did:plc:abc/app.bsky.feed.post/1"].Mastodon[0].ID != "1" {
		t.Fatalf("round trip lost data: %+v", st2.S)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("temporary files left behind: %v", ents)
	}
}

// A failed write must leave the previous file intact.
func TestWriteAtomicKeepsOldOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.json")
	if err := WriteAtomic(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	// Renaming onto a directory fails after the temp file was written.
	bad := filepath.Join(dir, "sub")
	os.Mkdir(bad, 0o700)
	os.WriteFile(filepath.Join(bad, "x"), []byte("x"), 0o600)
	if err := WriteAtomic(bad, []byte("new")); err == nil {
		t.Fatal("want error renaming onto a non-empty directory")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "old" {
		t.Fatalf("old file changed: %q", b)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary file left: %s", e.Name())
		}
	}
}

func TestLoadRefusesOtherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(path, []byte(`{"version":99,"posts":{},"reposts":{}}`), 0o600)
	if _, err := Load(path); err == nil {
		t.Fatal("want error for unknown schema version")
	}
}

func TestPruneKeepsParentsAndPending(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	old := now.Add(-100 * 24 * time.Hour)
	st := &Store{S: &State{Version: Version}}
	st.S.init()
	st.S.Posts["old-parent"] = &Post{CreatedAt: old, Status: Skipped}
	st.S.Posts["old-alone"] = &Post{CreatedAt: old, Status: Skipped}
	st.S.Posts["old-posted"] = &Post{CreatedAt: old, Status: Posted}
	st.S.Posts["old-pending"] = &Post{CreatedAt: old, Status: Pending}
	st.S.Posts["new-child"] = &Post{CreatedAt: now, Status: Posted, Parent: "old-parent"}
	st.S.Reposts["r-old"] = &Repost{At: old}
	st.S.Reposts["r-new"] = &Repost{At: now}
	st.S.Posts["old-in-feed"] = &Post{CreatedAt: old, Status: Baseline}
	st.S.Reposts["r-old-in-feed"] = &Repost{At: old}
	st.Prune(now, 30*24*time.Hour, map[string]bool{"old-in-feed": true, "r-old-in-feed": true})
	for _, k := range []string{"old-parent", "old-pending", "old-posted", "new-child", "old-in-feed"} {
		if st.S.Posts[k] == nil {
			t.Errorf("%s pruned, should be kept", k)
		}
	}
	if st.S.Posts["old-alone"] != nil || st.S.Reposts["r-old"] != nil || st.S.Reposts["r-new"] == nil || st.S.Reposts["r-old-in-feed"] == nil {
		t.Errorf("prune result wrong: posts %v reposts %v", st.S.Posts, st.S.Reposts)
	}
}
