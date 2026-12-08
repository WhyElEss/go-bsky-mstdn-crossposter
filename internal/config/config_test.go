package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func base() map[string]string {
	return map[string]string{
		"BSKY_IDENTIFIER":   "@me.example",
		"BSKY_APP_PASSWORD": "secret-app-pw",
		"MASTODON_INSTANCE": "https://mastodon.social/",
		"MASTODON_TOKEN":    "secret-token",
	}
}

func TestDefaults(t *testing.T) {
	c, err := Load(env(base()))
	if err != nil {
		t.Fatal(err)
	}
	if c.BskyIdentifier != "me.example" || c.MastodonInstance != "https://mastodon.social" ||
		c.RunInterval != 5*time.Minute || c.PostTimeLimit != 12*time.Hour || !c.CrossDelete ||
		c.DeleteWindow != 30*24*time.Hour || c.MaxRetries != 5 || c.DryRun || c.DataDir != "/data" ||
		len(c.SkipTags) != 1 || c.SkipTags[0] != "nocrosspost" || c.BskyService != "https://bsky.social" {
		t.Fatalf("unexpected defaults: %s", c)
	}
	if s := c.String(); strings.Contains(s, "secret") {
		t.Fatalf("String() leaks a secret: %s", s)
	}
}

func TestRunIntervalSecondsLikeOldEnv(t *testing.T) {
	m := base()
	m["RUN_INTERVAL"] = "300"
	c, err := Load(env(m))
	if err != nil || c.RunInterval != 5*time.Minute {
		t.Fatalf("got %v %v", c, err)
	}
}

func TestAllErrorsReported(t *testing.T) {
	_, err := Load(env(map[string]string{"RUN_INTERVAL": "soon", "MASTODON_INSTANCE": "http://x", "DRY_RUN": "maybe"}))
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"BSKY_IDENTIFIER", "BSKY_APP_PASSWORD", "MASTODON_TOKEN", "RUN_INTERVAL", "MASTODON_INSTANCE", "DRY_RUN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestParseTags(t *testing.T) {
	got := ParseTags(" #NoCrossPost, ,#Приват,x ")
	want := []string{"nocrosspost", "приват", "x"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", got, want)
	}
}
