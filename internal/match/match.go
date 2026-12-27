package match

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Reason says what exactly made a rule fire.
type Reason struct {
	Kind    string `json:"kind"`              // word, code, buyer
	Term    string `json:"term"`              // as written in the rule
	Field   string `json:"field,omitempty"`   // title, lot, item, description
	Found   string `json:"found"`             // as written in the tender
	Snippet string `json:"snippet,omitempty"` // text around the find
	Marks   []Span `json:"marks,omitempty"`   // found words inside the snippet, byte offsets
}

type Span struct {
	Start int `json:"s"`
	End   int `json:"e"`
}

// Note flags a filter that could not be checked. The tender is kept: a missed
// tender costs more than one extra line on the board.
type Note string

const (
	NoteNoRegion Note = "no_region"
	NoteNoAmount Note = "no_amount"
	NoteCurrency Note = "currency"
)

type Result struct {
	OK      bool     `json:"-"`
	Reasons []Reason `json:"reasons"`
	Notes   []Note   `json:"notes,omitempty"`
}

type field struct {
	name   string
	text   string
	tokens []Token
}

// Doc is a tender split into words once and matched against many rules.
type Doc struct {
	t      *tender.Tender
	fields []field
}

func (z *Tokenizer) Prepare(t *tender.Tender) *Doc {
	d := &Doc{t: t}
	add := func(name, text string) {
		if text != "" {
			d.fields = append(d.fields, field{name, text, z.Tokens(text)})
		}
	}
	add("title", t.Title)
	for _, l := range t.Lots {
		add("lot", l.Title)
	}
	seen := map[string]bool{}
	for _, it := range t.Items {
		if !seen[it.Description] {
			seen[it.Description] = true
			add("item", it.Description)
		}
	}
	add("description", t.Description)
	return d
}

// Keys returns all word keys of the tender for the database index.
func (d *Doc) Keys() []string {
	set := map[string]bool{}
	for _, f := range d.fields {
		for _, tok := range f.tokens {
			for _, k := range tok.Keys {
				set[k] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

const maxReasons = 12

// Match applies the rule to a prepared tender.
func (c *Compiled) Match(d *Doc) Result {
	t, r := d.t, &c.Rule
	var res Result
	if len(r.Methods) > 0 && !slices.Contains(r.Methods, t.Method) {
		return res
	}
	if len(r.Buyers) > 0 && !slices.Contains(r.Buyers, t.Buyer.Code) {
		return res
	}
	if len(r.Regions) > 0 {
		regions := t.Regions()
		if len(regions) == 0 {
			res.Notes = append(res.Notes, NoteNoRegion)
		} else if !slices.ContainsFunc(regions, func(v string) bool { return slices.Contains(r.Regions, v) }) {
			return res
		}
	}
	if r.MinCents > 0 || r.MaxCents > 0 {
		switch {
		case t.Value == nil:
			res.Notes = append(res.Notes, NoteNoAmount)
		case t.Value.Currency != "UAH":
			res.Notes = append(res.Notes, NoteCurrency)
		case t.Value.Cents < r.MinCents, r.MaxCents > 0 && t.Value.Cents > r.MaxCents:
			return res
		}
	}
	for _, m := range c.minus {
		if _, ok := c.find(m, d); ok {
			return res
		}
	}
	codes := t.CPVs()
	for _, p := range c.notIn {
		if slices.ContainsFunc(codes, func(v string) bool { return strings.HasPrefix(v, p) }) {
			return res
		}
	}

	var words, byCode []Reason
	for _, w := range c.words {
		if reason, ok := c.find(w, d); ok {
			words = append(words, reason)
		}
	}
	for i, p := range c.codes {
		for _, it := range t.Items {
			if strings.HasPrefix(it.CPV, p) {
				byCode = append(byCode, Reason{Kind: "code", Term: nonEmpty(r.Codes)[i], Found: it.CPV, Snippet: it.CPVName})
				break
			}
		}
	}
	switch {
	case len(c.words) == 0 && len(c.codes) == 0:
		res.OK = true // a rule about a buyer alone
	case r.Combine == CombineAll && len(c.words) > 0 && len(c.codes) > 0:
		res.OK = len(words) > 0 && len(byCode) > 0
	default:
		res.OK = len(words) > 0 || len(byCode) > 0
	}
	if !res.OK {
		return Result{}
	}
	if len(r.Buyers) > 0 {
		res.Reasons = append(res.Reasons, Reason{Kind: "buyer", Term: t.Buyer.Code, Found: t.Buyer.Name})
	}
	res.Reasons = append(append(res.Reasons, words...), byCode...)
	res.Reasons = res.Reasons[:min(len(res.Reasons), maxReasons)]
	return res
}

func nonEmpty(in []string) []string {
	return slices.DeleteFunc(slices.Clone(in), func(s string) bool { return strings.TrimSpace(s) == "" })
}

func (c *Compiled) find(t term, d *Doc) (Reason, bool) {
	for _, f := range d.fields {
		if f.name == "description" && c.Rule.Scope != ScopeFull {
			continue
		}
		if hits := t.in(f.tokens); hits != nil {
			return reason(t, f, hits), true
		}
	}
	return Reason{}, false
}

// looseGap is how many other words may stand between the words of a loose term:
// "ремонт покрівлі" also finds "ремонт м'якої рулонної покрівлі".
const looseGap = 3

// in returns the indexes of the matching tokens, or nil.
func (t term) in(tokens []Token) []int {
	fits := func(w Token, tok Token) bool {
		switch t.kind {
		case prefix:
			return strings.HasPrefix(tok.Norm, t.prefix)
		case exact:
			return tok.Norm == w.Norm
		}
		return overlap(w.Keys, tok.Keys)
	}
	if t.kind == phrase || t.kind == exact || len(t.words) == 1 {
	next:
		for i := 0; i+len(t.words) <= len(tokens); i++ {
			hits := make([]int, 0, len(t.words))
			for j, w := range t.words {
				if !fits(w, tokens[i+j]) {
					continue next
				}
				hits = append(hits, i+j)
			}
			return hits
		}
		return nil
	}
	window := len(t.words) + looseGap
	for i := range tokens {
		end := min(i+window, len(tokens))
		used := make([]int, 0, len(t.words))
		for _, w := range t.words {
			for k := i; k < end; k++ {
				if !slices.Contains(used, k) && fits(w, tokens[k]) {
					used = append(used, k)
					break
				}
			}
		}
		if len(used) == len(t.words) {
			slices.Sort(used)
			return used
		}
	}
	return nil
}

func overlap(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

const snippetPad = 60 // characters kept on each side of the find

func reason(t term, f field, hits []int) Reason {
	first, last := f.tokens[hits[0]], f.tokens[hits[len(hits)-1]]
	from, to := stepBack(f.text, first.Start, snippetPad), stepForward(f.text, last.End, snippetPad)
	r := Reason{Kind: "word", Term: t.raw, Field: f.name}
	var found []string
	for _, h := range hits {
		tok := f.tokens[h]
		found = append(found, f.text[tok.Start:tok.End])
		r.Marks = append(r.Marks, Span{tok.Start - from, tok.End - from})
	}
	r.Found = strings.Join(found, " … ")
	if hits[len(hits)-1]-hits[0] == len(hits)-1 {
		r.Found = f.text[first.Start:last.End]
	}
	r.Snippet = f.text[from:to]
	if from > 0 {
		r.Snippet = "…" + r.Snippet
		for i := range r.Marks {
			r.Marks[i].Start += len("…")
			r.Marks[i].End += len("…")
		}
	}
	if to < len(f.text) {
		r.Snippet += "…"
	}
	return r
}

func stepBack(s string, i, n int) int {
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return i
}

func stepForward(s string, i, n int) int {
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return i
}

// Narrow describes a cheap database filter that never loses a tender the rule
// would accept. Any of Keys or any of Codes must be present. When Usable is
// false, the rule has a part the index cannot answer and all tenders are read.
type Narrow struct {
	Usable bool
	Keys   []string
	Codes  []string // code prefixes
}

func (c *Compiled) Narrow() Narrow {
	n := Narrow{Usable: len(c.words)+len(c.codes) > 0, Codes: c.codes}
	for _, t := range c.words {
		if t.kind == prefix {
			return Narrow{}
		}
		// Every word of a term is required, so the keys of one word are enough.
		// The longest word is usually the rarest.
		best := t.words[0]
		for _, w := range t.words[1:] {
			if len(w.Norm) > len(best.Norm) {
				best = w
			}
		}
		if t.kind == exact {
			best.Keys = c.tok.keys(best.Norm)
		}
		n.Keys = append(n.Keys, best.Keys...)
	}
	return n
}
