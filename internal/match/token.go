package match

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Token is one word of a text with its place in the original string.
type Token struct {
	Start, End int      // byte offsets
	Norm       string   // cleaned lower-case form
	Keys       []string // what the word is compared by: dictionary forms, or a rough stem
}

// Lexicon knows the dictionary forms of words. The service uses morph.Dict; the
// quality measurement also tries simpler ones.
type Lexicon interface {
	Lemmas(word string) []string
	IsBase(word string) bool
}

// Tokenizer splits text into words and reduces them to comparable keys.
type Tokenizer struct{ dict Lexicon }

func NewTokenizer(l Lexicon) *Tokenizer { return &Tokenizer{dict: l} }

const (
	apostrophes = "'’ʼ‘`´′\"“”"
	hyphens     = "-‐‑–"
	breve       = '\u0306'
	diaeresis   = '\u0308'
)

func isWord(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}

// Tokens splits the text. An apostrophe or a hyphen belongs to a word only when
// letters stand on both sides, so quotation marks never glue words together.
func (z *Tokenizer) Tokens(s string) []Token {
	var out []Token
	start := -1
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case isWord(r):
			if start < 0 {
				start = i
			}
		case start >= 0 && joins(s, i, n, r):
		default:
			if start >= 0 {
				out = append(out, z.token(s, start, i))
				start = -1
			}
		}
		i += n
	}
	if start >= 0 {
		out = append(out, z.token(s, start, len(s)))
	}
	return out
}

func joins(s string, i, n int, r rune) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:i])
	after, _ := utf8.DecodeRuneInString(s[i+n:])
	switch {
	case strings.ContainsRune(hyphens, r):
		return isWord(before) && isWord(after)
	case strings.ContainsRune(apostrophes, r):
		// The apostrophe stands only before я, ю, є, ї. This also keeps м"ясо whole
		// while "слово"інше stays two words in nearly every real case.
		return unicode.IsLetter(before) && strings.ContainsRune("яюєїЯЮЄЇ", after)
	}
	return false
}

func (z *Tokenizer) token(s string, start, end int) Token {
	norm := Normalize(s[start:end])
	keys := z.keys(norm)
	for i, k := range keys {
		if len(k) > maxKey {
			keys = slices.Clone(keys)
			keys[i] = strings.ToValidUTF8(k[:maxKey], "")
		}
	}
	return Token{Start: start, End: end, Norm: norm, Keys: keys}
}

// maxKey is far above any real word. A database index refuses entries over 2.7
// kB, so without it one long "word" would keep the whole tender out.
const maxKey = 200

// Pairs that look the same on screen. Tenders are typed by people switching
// keyboards, so "Cамоскид" with a Latin C is a real, unfindable word.
var toCyrillic = strings.NewReplacer(
	"a", "а", "b", "в", "c", "с", "e", "е", "h", "н", "i", "і", "k", "к", "m", "м",
	"o", "о", "p", "р", "t", "т", "x", "х", "y", "у")

var toLatin = strings.NewReplacer(
	"а", "a", "в", "b", "с", "c", "е", "e", "н", "h", "і", "i", "к", "k", "м", "m",
	"о", "o", "р", "p", "т", "t", "х", "x", "у", "y")

// Greek letters with an exact Latin twin. Capitals are replaced before the word
// is lowered: Μ is M, but its lower case μ means "micro" and must stay.
var fromGreek = strings.NewReplacer(
	"Α", "A", "Β", "B", "Ε", "E", "Ζ", "Z", "Η", "H", "Ι", "I", "Κ", "K", "Μ", "M", "Ν", "N",
	"Ο", "O", "Ρ", "P", "Τ", "T", "Υ", "Y", "Χ", "X", "ο", "o", "µ", "μ")

// Normalize lowers the word and settles spelling variants of the same letters.
func Normalize(word string) string {
	var b strings.Builder
	var prev rune
	flush := func() {
		if prev != 0 {
			b.WriteRune(prev)
		}
		prev = 0
	}
	for _, r := range strings.ToLower(fromGreek.Replace(word)) {
		switch {
		case r == breve && prev == 'и':
			prev = 'й'
			continue
		case r == diaeresis && prev == 'і':
			prev = 'ї'
			continue
		case unicode.Is(unicode.Mn, r): // stress marks and decorations
			continue
		case strings.ContainsRune(apostrophes, r):
			r = '\''
		case strings.ContainsRune(hyphens, r):
			r = '-'
		}
		flush()
		prev = r
	}
	flush()
	w := b.String()
	var cyr, lat, digit bool
	for _, r := range w {
		cyr = cyr || unicode.Is(unicode.Cyrillic, r)
		lat = lat || r >= 'a' && r <= 'z'
		digit = digit || unicode.IsDigit(r)
	}
	if strings.Contains(w, "-") {
		return w // parts of a compound may honestly use different alphabets
	}
	if cyr && lat {
		if fixed := toCyrillic.Replace(w); !hasForeign(fixed) {
			return fixed
		}
	}
	if cyr && digit { // А4 with a Cyrillic А is the same paper as A4
		if fixed := toLatin.Replace(w); !hasCyrillic(fixed) {
			return fixed
		}
	}
	return w
}

func hasForeign(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r >= 'a' && r <= 'z' || unicode.Is(unicode.Greek, r) }) >= 0
}

func hasCyrillic(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) >= 0
}

func (z *Tokenizer) keys(norm string) []string {
	keys := z.dict.Lemmas(norm)
	if len(keys) == 0 {
		keys = []string{roughStem(norm)}
	}
	if !strings.Contains(norm, "-") {
		return keys
	}
	// A compound is found by the whole and by each of its parts:
	// "дизель-генератор" answers a search for "генератор".
	keys = slices.Clone(keys)
	for p := range strings.SplitSeq(norm, "-") {
		if p = Normalize(p); p == "" {
			continue
		}
		if l := z.dict.Lemmas(p); len(l) > 0 {
			keys = append(keys, l...)
		} else {
			keys = append(keys, roughStem(p))
		}
	}
	return keys
}

// Endings of nouns and adjectives, longest first. Used only for words the
// dictionary does not know: brand names, borrowed terms and misspellings.
var endings = []string{
	"ього", "ьому", "ями", "ами", "ові", "еві", "ого", "ому", "ими", "іми", "ією",
	"ів", "їв", "ей", "ах", "ях", "ам", "ям", "ом", "ем", "єм", "ою", "ею", "єю", "ий", "ій", "их", "іх", "им", "ім", "ії", "ію", "ія",
	"а", "я", "у", "ю", "и", "і", "ї", "о", "е", "є", "ь", "й",
}

// roughStem marks its answers with "~", so a guess never equals a dictionary form.
func roughStem(w string) string {
	if hasCyrillic(w) {
		for _, e := range endings {
			if s, ok := strings.CutSuffix(w, e); ok && utf8.RuneCountInString(s) >= 4 {
				return "~" + s
			}
		}
	}
	return "~" + w
}
