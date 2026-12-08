package config

import (
	"os"
	"regexp"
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
		c.DeleteWindow != 30*24*time.Hour || c.DeletesPerCycle != 5 || c.MaxRetries != 5 || c.DryRun || c.DataDir != "/data" ||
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

// Review 2026-12-08 #5: the default stays within 30 deletes per 30 minutes.
func TestDefaultDeletesWithinMastodonLimit(t *testing.T) {
	for iv, want := range map[time.Duration]int{30 * time.Second: 1, time.Minute: 1, 5 * time.Minute: 5, 10 * time.Minute: 10, time.Hour: 30} {
		if got := DefaultDeletes(iv); got != want {
			t.Errorf("interval %s: %d deletes per cycle, want %d", iv, got, want)
		}
		// Below a minute one per cycle is already too many; the runner's
		// 30-minute window (crosspost.TestDeleteWindowLimit) covers that.
		if cycles := int(30 * time.Minute / iv); iv >= time.Minute && DefaultDeletes(iv)*cycles > 30 {
			t.Errorf("interval %s: %d per 30 min", iv, DefaultDeletes(iv)*cycles)
		}
	}
	m := base()
	m["RUN_INTERVAL"] = "10m"
	if c, err := Load(env(m)); err != nil || c.DeletesPerCycle != 10 {
		t.Fatalf("got %v %v", c, err)
	}
	m["MASTODON_DELETES_PER_CYCLE"] = "3"
	if c, err := Load(env(m)); err != nil || c.DeletesPerCycle != 3 {
		t.Fatalf("explicit value ignored: %v %v", c, err)
	}
}

// Review 2026-12-08 #9: the example pins a commit, never "latest" (the Pi's
// daily update-all-docker.sh would deploy every new image).
func TestEnvExamplePinsATag(t *testing.T) {
	b, err := os.ReadFile("../../env.example")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "CROSSPOSTER_TAG="); ok {
			found = true
			if !regexp.MustCompile(`^[0-9a-f]{7}$`).MatchString(v) {
				t.Fatalf("CROSSPOSTER_TAG=%q, want a 7-character commit", v)
			}
		}
	}
	if !found {
		t.Fatal("env.example has no CROSSPOSTER_TAG")
	}
}
