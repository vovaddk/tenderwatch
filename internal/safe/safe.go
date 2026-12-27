// Package safe handles text and links written by strangers. Tender texts come
// from thousands of buyers, so nothing in them is trusted.
package safe

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Text removes characters that can disguise what a reader sees: control
// characters, zero-width marks and bidirectional overrides. Line breaks stay.
func Text(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t', r == '\r', r == '\u00a0', r == 0x2800, r == 0x3164, r == 0xFFA0: // the last three look empty but count as letters or signs
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar, invisible(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

// invisible letters and marks: joiners, variation selectors, Hangul fillers without width. One
// of them inside a word hides it from a search while it looks the same.
func invisible(r rune) bool {
	return r == 0x034F || r == 0x115F || r == 0x1160 ||
		r >= 0x180B && r <= 0x180F || r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF
}

// Line is Text squeezed into one line and cut to at most limit characters.
func Line(s string, limit int) string {
	s = strings.Join(strings.Fields(Text(s)), " ")
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return strings.TrimRight(string(r[:limit-1]), " ,.;:") + "…"
}

// documentHosts are the only places a link from a tender may lead to.
var documentHosts = map[string]bool{
	"public-docs.prozorro.gov.ua": true,
	"public-api.prozorro.gov.ua":  true,
	"prozorro.gov.ua":             true,
}

// DocumentURL returns the link if it is plain https to a known Prozorro host,
// or "" otherwise. Comparing the parsed host exactly defeats tricks such as
// https://prozorro.gov.ua@evil.example/ and https://prozorro.gov.ua.evil.example/.
func DocumentURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || !documentHosts[u.Host] {
		return ""
	}
	return u.String()
}

var numberRe = regexp.MustCompile(`^UA-(P-)?\d{4}-\d{2}-\d{2}-\d{6}(-[a-z]\d?)?$`)

// TenderURL builds the public page address from a tender number.
func TenderURL(number string) string {
	if !numberRe.MatchString(number) {
		return ""
	}
	return "https://prozorro.gov.ua/tender/" + number
}
