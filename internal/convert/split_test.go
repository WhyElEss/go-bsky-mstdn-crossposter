package convert

import (
	"fmt"
	"strings"
	"testing"
)

func TestCountURLs(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", 100)
	if n := Count("see "+long+".", 23); n != 4+23+1 {
		t.Fatalf("got %d", n)
	}
	if n := Count("https://a.b", 23); n != 11 {
		t.Fatalf("short URL counted as %d", n)
	}
	if n := Count("ёжик 🎉", 23); n != 6 {
		t.Fatalf("got %d", n)
	}
}

func check(t *testing.T, parts []string, max int) {
	t.Helper()
	for i, p := range parts {
		if Count(p, 23) > max {
			t.Errorf("part %d too long (%d): %q", i, Count(p, 23), p)
		}
		if strings.TrimSpace(p) == "" {
			t.Errorf("part %d blank", i)
		}
	}
}

func TestSplitShortUnchanged(t *testing.T) {
	if p := Split("hello\n\nworld", 500, 23); len(p) != 1 || p[0] != "hello\n\nworld" {
		t.Fatalf("%q", p)
	}
	if p := Split("   ", 500, 23); len(p) != 0 {
		t.Fatalf("%q", p)
	}
}

func TestSplitParagraphsThenSentences(t *testing.T) {
	para := strings.Repeat("Слово слово слово. ", 20) // 380 runes
	text := strings.TrimSpace(para) + "\n" + strings.TrimSpace(para) + "\n" + "Конец."
	parts := Split(text, 500, 23)
	check(t, parts, 500)
	if len(parts) != 2 {
		t.Fatalf("want 2 parts, got %d: %q", len(parts), parts)
	}
	if strings.Join(parts, "\n") != text {
		t.Fatalf("text changed:\n%q\n%q", strings.Join(parts, "\n"), text)
	}
}

// Finding 7: several long URLs, none cut, every one kept.
func TestSplitKeepsAllLongURLs(t *testing.T) {
	var urls []string
	var b strings.Builder
	for i := 0; i < 30; i++ {
		u := fmt.Sprintf("https://example.com/%02d/%s", i, strings.Repeat("a", 80))
		urls = append(urls, u)
		b.WriteString("link " + u + " and text. ")
	}
	parts := Split(b.String(), 500, 23)
	check(t, parts, 500)
	all := strings.Join(parts, " ")
	for _, u := range urls {
		if strings.Count(all, u) != 1 {
			t.Fatalf("url %s appears %d times", u, strings.Count(all, u))
		}
	}
}

func TestSplitHugeWord(t *testing.T) {
	parts := Split(strings.Repeat("я", 1200), 500, 23)
	check(t, parts, 500)
	if len(parts) != 3 {
		t.Fatalf("%d parts", len(parts))
	}
}

// Finding 18: blank paragraphs never become blank parts.
func TestSplitNoBlankParts(t *testing.T) {
	text := strings.Repeat("x", 490) + "\n\n\n\n" + strings.Repeat("y", 490) + "\n \n"
	parts := Split(text, 500, 23)
	check(t, parts, 500)
	if len(parts) != 2 {
		t.Fatalf("%q", parts)
	}
}
