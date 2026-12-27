// Package morph reduces Ukrainian words to their dictionary form.
//
// It reads a Hunspell dictionary and runs its suffix rules backwards: Hunspell
// stores "папір/3@J" plus rules such as "strip ір, add еру", so the form "паперу"
// can be undone to "папір" and checked against the word list.
package morph

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:embed data/uk_UA.aff.gz
var affGz []byte

//go:embed data/uk_UA.dic.gz
var dicGz []byte

// Version changes whenever the same text could produce different lemmas.
// Stored tenders carry it, so a new version triggers re-indexing.
const Version = 2

type rule struct {
	flag  rune
	strip string
	add   string
	cond  []class
}

// class is one position of a Hunspell condition: a letter set, possibly negated.
type class struct {
	set string
	neg bool
}

func (c class) match(r rune) bool { return strings.ContainsRune(c.set, r) != c.neg }

type entry struct {
	word  string // lower case
	flags string
	name  bool // capitalised in the dictionary: a name or an abbreviation
}

// Dict is an immutable dictionary, safe for concurrent use.
type Dict struct {
	entries  []entry // sorted by word
	rules    map[string][]rule
	maxAdded int // longest suffix, in runes

	mu    sync.RWMutex
	cache map[string][]string
}

const cacheLimit = 50_000

var load = sync.OnceValues(func() (*Dict, error) {
	aff, err := gunzip(affGz)
	if err != nil {
		return nil, fmt.Errorf("read affix file: %w", err)
	}
	dic, err := gunzip(dicGz)
	if err != nil {
		return nil, fmt.Errorf("read word list: %w", err)
	}
	return parse(aff, dic)
})

// Ukrainian returns the bundled dictionary. The first call parses it.
func Ukrainian() (*Dict, error) { return load() }

// MustUkrainian is Ukrainian for start-up code and tests: the data is compiled
// into the binary, so a failure here is a broken build.
func MustUkrainian() *Dict {
	d, err := load()
	if err != nil {
		panic(err)
	}
	return d
}

func gunzip(b []byte) (string, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	out, err := io.ReadAll(r)
	return string(out), err
}

func parse(aff, dic string) (*Dict, error) {
	d := &Dict{rules: map[string][]rule{}, cache: map[string][]string{}}
	for line := range strings.Lines(aff) {
		f := strings.Fields(line)
		// Header lines ("SFX a Y 12") have four fields, rules have five.
		if len(f) < 5 || f[0] != "SFX" {
			continue
		}
		flag, _ := utf8.DecodeRuneInString(f[1])
		add, _, _ := strings.Cut(f[3], "/")
		r := rule{flag: flag, strip: zero(f[2]), add: zero(add)}
		var err error
		if r.cond, err = parseCond(f[4]); err != nil {
			return nil, fmt.Errorf("rule %q: %w", strings.TrimSpace(line), err)
		}
		d.rules[r.add] = append(d.rules[r.add], r)
		d.maxAdded = max(d.maxAdded, utf8.RuneCountInString(r.add))
	}
	d.entries = make([]entry, 0, strings.Count(dic, "\n"))
	for line := range strings.Lines(dic) {
		word, flags, _ := strings.Cut(strings.TrimSpace(line), "/")
		if word == "" || strings.HasPrefix(word, "+") || unicode.IsDigit(rune(word[0])) {
			continue
		}
		low := strings.ToLower(word)
		d.entries = append(d.entries, entry{word: low, flags: flags, name: low != word})
	}
	if len(d.entries) == 0 || len(d.rules) == 0 {
		return nil, fmt.Errorf("empty dictionary: %d words, %d rules", len(d.entries), len(d.rules))
	}
	sort.SliceStable(d.entries, func(i, j int) bool { return d.entries[i].word < d.entries[j].word })
	return d, nil
}

func zero(s string) string {
	if s == "0" {
		return ""
	}
	return s
}

func parseCond(s string) ([]class, error) {
	if s == "." {
		return nil, nil
	}
	var out []class
	for s != "" {
		if s[0] != '[' {
			r, n := utf8.DecodeRuneInString(s)
			out = append(out, class{set: string(r)})
			s = s[n:]
			continue
		}
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return nil, fmt.Errorf("unclosed set in condition %q", s)
		}
		set, neg := strings.CutPrefix(s[1:end], "^")
		out = append(out, class{set: set, neg: neg})
		s = s[end+1:]
	}
	return out, nil
}

func (r rule) accepts(stem string) bool {
	for i := len(r.cond) - 1; i >= 0; i-- {
		last, n := utf8.DecodeLastRuneInString(stem)
		if n == 0 || !r.cond[i].match(last) {
			return false
		}
		stem = stem[:len(stem)-n]
	}
	return true
}

func (d *Dict) find(word string) []entry {
	i := sort.Search(len(d.entries), func(i int) bool { return d.entries[i].word >= word })
	j := i
	for j < len(d.entries) && d.entries[j].word == word {
		j++
	}
	return d.entries[i:j]
}

// IsBase reports whether the word is itself a common dictionary headword.
func (d *Dict) IsBase(word string) bool {
	for _, e := range d.find(word) {
		if !e.name {
			return true
		}
	}
	return false
}

// Lemmas returns every dictionary form the word can come from, sorted, or nil for
// an unknown word. The word must be lower case. Ukrainian forms are ambiguous, so
// more than one answer is normal. Names are returned only when no common word fits:
// tender titles are often written in capitals, so case cannot tell them apart.
func (d *Dict) Lemmas(word string) []string {
	d.mu.RLock()
	got, ok := d.cache[word]
	d.mu.RUnlock()
	if ok {
		return got
	}
	got = d.lemmas(word)
	d.mu.Lock()
	if len(d.cache) >= cacheLimit {
		clear(d.cache)
	}
	d.cache[word] = got
	d.mu.Unlock()
	return got
}

func (d *Dict) lemmas(word string) []string {
	common, names := map[string]bool{}, map[string]bool{}
	note := func(e entry) {
		if e.name {
			names[e.word] = true
		} else {
			common[e.word] = true
		}
	}
	for _, e := range d.find(word) {
		note(e)
	}
	cut := len(word)
	for n := 0; n <= d.maxAdded; n++ {
		for _, r := range d.rules[word[cut:]] {
			stem := word[:cut] + r.strip
			if stem == word || !r.accepts(stem) {
				continue
			}
			for _, e := range d.find(stem) {
				if strings.ContainsRune(e.flags, r.flag) {
					note(e)
				}
			}
		}
		if cut == 0 {
			break
		}
		_, size := utf8.DecodeLastRuneInString(word[:cut])
		cut -= size
	}
	set := common
	if len(set) == 0 {
		set = names
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for w := range set {
		out = append(out, w)
	}
	sort.Strings(out)
	return preferAdjective(word, out)
}

// preferAdjective settles one frequent ambiguity. "Паперові" is both "paper" as
// an adjective and a rare dative of the noun "папір". In tender texts the dative
// in -ові of a thing practically never occurs, while "паперові рушники" (paper
// towels) is common, so the adjective wins when both readings exist.
func preferAdjective(word string, lemmas []string) []string {
	if !strings.HasSuffix(word, "ові") && !strings.HasSuffix(word, "еві") {
		return lemmas
	}
	adjective := word[:len(word)-len("і")] + "ий"
	if i := sort.SearchStrings(lemmas, adjective); i < len(lemmas) && lemmas[i] == adjective {
		return lemmas[i : i+1]
	}
	return lemmas
}
