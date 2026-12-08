package convert

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var urlRe = regexp.MustCompile(`https?://\S+`)

// trailing punctuation that URL extractors leave out of a URL; counted as
// ordinary characters.
const urlTrail = `.,;:!?)]}'"»”’`

// Count is the length of text as counted against the instance limit.
// Mastodon counts grapheme clusters with each URL as urlChars
// (status_length_validator.rb). This counts code points, which are never
// fewer than grapheme clusters, so a part that fits here fits there.
func Count(text string, urlChars int) int {
	n := utf8.RuneCountInString(text)
	for _, m := range urlRe.FindAllString(text, -1) {
		u := strings.TrimRight(m, urlTrail)
		if l := utf8.RuneCountInString(u); l > urlChars {
			n += urlChars - l
		}
	}
	return n
}

// Split cuts text into parts of at most max (by Count): whole paragraphs
// first, then sentences, then words, then characters. URLs are never cut.
// No part is empty or blank (finding 18).
func Split(text string, max, urlChars int) []string {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	if text == "" {
		return nil
	}
	if Count(text, urlChars) <= max {
		return []string{text}
	}
	fits := func(s string) bool { return Count(s, urlChars) <= max }
	var out []string
	for _, p := range pack(strings.Split(text, "\n"), "\n", fits, func(par string) []string {
		return pack(sentences(par), " ", fits, func(sen string) []string {
			return pack(strings.Fields(sen), " ", fits, func(word string) []string {
				return hardCut(word, max)
			})
		})
	}) {
		p = strings.Trim(p, "\n")
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// pack joins units with sep greedily; a unit that alone does not fit is
// broken up by deeper.
func pack(units []string, sep string, fits func(string) bool, deeper func(string) []string) []string {
	var out []string
	cur, has := "", false
	flush := func() {
		if has {
			out = append(out, cur)
		}
		cur, has = "", false
	}
	for _, u := range units {
		switch {
		case !fits(u):
			flush()
			out = append(out, deeper(u)...)
		case !has:
			cur, has = u, true
		case fits(cur + sep + u):
			cur += sep + u
		default:
			flush()
			cur, has = u, true
		}
	}
	flush()
	return out
}

// sentences splits after . ! or ? followed by white space.
func sentences(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs)-1; i++ {
		if strings.ContainsRune(".!?…", rs[i]) && unicode.IsSpace(rs[i+1]) {
			out = append(out, string(rs[start:i+1]))
			j := i + 1
			for j < len(rs) && unicode.IsSpace(rs[j]) {
				j++
			}
			start = j
			i = j - 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

func hardCut(s string, max int) []string {
	rs := []rune(s)
	var out []string
	for len(rs) > max {
		out = append(out, string(rs[:max]))
		rs = rs[max:]
	}
	if len(rs) > 0 {
		out = append(out, string(rs))
	}
	return out
}
