// Package match decides whether a tender fits a search rule and explains why.
package match

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vovaddk/tenderwatch/internal/tender"
)

// How words and ДК 021 codes work together when a rule has both.
const (
	CombineAny = "any" // a word or a code is enough
	CombineAll = "all" // a word and a code are both needed
)

// Where words are searched.
const (
	ScopeMain = "main" // title, lot titles and item names
	ScopeFull = "full" // the long description as well
)

// Rule is what a person fills in. An empty filter means "any".
type Rule struct {
	Words        []string `json:"words"`
	Minus        []string `json:"minus,omitempty"`
	Codes        []string `json:"codes,omitempty"`
	ExcludeCodes []string `json:"excludeCodes,omitempty"`
	Combine      string   `json:"combine"`
	Scope        string   `json:"scope"`
	Regions      []string `json:"regions,omitempty"`
	Buyers       []string `json:"buyers,omitempty"` // EDRPOU codes
	Methods      []string `json:"methods,omitempty"`
	MinCents     int64    `json:"minCents,omitempty"`
	MaxCents     int64    `json:"maxCents,omitempty"`
}

// FieldError points at the form field to fix. Code is translated by the caller.
type FieldError struct {
	Field, Code, Value string
}

func (e *FieldError) Error() string { return fmt.Sprintf("%s: %s %q", e.Field, e.Code, e.Value) }

const (
	maxTerms   = 100
	maxTermLen = 120
	minPrefix  = 3
)

type termKind int

const (
	loose  termKind = iota // all words close to each other, any order
	phrase                 // "in quotes": side by side, this order
	exact                  // =word: only this form
	prefix                 // word*: anything that starts this way
)

type term struct {
	raw    string
	kind   termKind
	words  []Token
	prefix string
}

// Compiled is a rule ready to be applied.
type Compiled struct {
	Rule  Rule
	tok   *Tokenizer
	words []term
	minus []term
	codes []string
	notIn []string
}

// Compile checks a rule and prepares it. Errors are of type *FieldError.
func (z *Tokenizer) Compile(r Rule) (*Compiled, error) {
	if r.Combine == "" {
		r.Combine = CombineAny
	}
	if r.Scope == "" {
		r.Scope = ScopeMain
	}
	if r.Combine != CombineAny && r.Combine != CombineAll {
		return nil, &FieldError{"combine", "unknown", r.Combine}
	}
	if r.Scope != ScopeMain && r.Scope != ScopeFull {
		return nil, &FieldError{"scope", "unknown", r.Scope}
	}
	c := &Compiled{Rule: r, tok: z}
	var err error
	if c.words, err = z.terms("words", r.Words); err != nil {
		return nil, err
	}
	if c.minus, err = z.terms("minus", r.Minus); err != nil {
		return nil, err
	}
	if c.codes, err = codePrefixes("codes", r.Codes); err != nil {
		return nil, err
	}
	if c.notIn, err = codePrefixes("excludeCodes", r.ExcludeCodes); err != nil {
		return nil, err
	}
	if len(c.words) == 0 && len(c.codes) == 0 && len(r.Buyers) == 0 {
		return nil, &FieldError{"words", "empty", ""}
	}
	for _, v := range r.Regions {
		if !slices.Contains(tender.RegionNames, v) {
			return nil, &FieldError{"regions", "unknown", v}
		}
	}
	for _, v := range r.Methods {
		if !tender.CompetitiveMethod(v) {
			return nil, &FieldError{"methods", "unknown", v}
		}
	}
	for _, v := range r.Buyers {
		if len(v) < 6 || len(v) > 10 || strings.Trim(v, "0123456789") != "" {
			return nil, &FieldError{"buyers", "edrpou", v}
		}
	}
	if r.MinCents < 0 || r.MaxCents < 0 || r.MaxCents > 0 && r.MinCents > r.MaxCents {
		return nil, &FieldError{"maxAmount", "range", ""}
	}
	return c, nil
}

func (z *Tokenizer) terms(field string, raw []string) ([]term, error) {
	if len(raw) > maxTerms {
		return nil, &FieldError{field, "too_many", ""}
	}
	var out []term
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if utf8.RuneCountInString(s) > maxTermLen {
			return nil, &FieldError{field, "too_long", s}
		}
		t := term{raw: s}
		body := s
		switch {
		case strings.HasSuffix(s, "*"):
			t.kind = prefix
			body = strings.TrimSuffix(s, "*")
		case strings.HasPrefix(s, "="):
			t.kind = exact
			body = s[1:]
		case len(s) > 1 && strings.ContainsAny(s[:1], `"`) || strings.HasPrefix(s, "«") || strings.HasPrefix(s, "“"):
			t.kind = phrase
		}
		t.words = z.Tokens(body)
		if len(t.words) == 0 {
			return nil, &FieldError{field, "no_letters", s}
		}
		if t.kind == prefix {
			if len(t.words) != 1 || utf8.RuneCountInString(t.words[0].Norm) < minPrefix {
				return nil, &FieldError{field, "prefix", s}
			}
			t.prefix = t.words[0].Norm
		}
		// A person who types a dictionary form means that word. "дорога" then
		// stays a road and does not also become "дорогий" (expensive).
		for i, w := range t.words {
			if z.dict.IsBase(w.Norm) {
				t.words[i].Keys = []string{w.Norm}
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// codePrefixes turns ДК 021 codes into prefixes that include all subdivisions.
// The code is a tree written as eight digits: 30000000 is a division, 30190000 a
// class inside it. Trailing zeros mean "everything below", but a division always
// keeps two digits: 30000000 must not become "3" and swallow 33, 34 and 39.
func codePrefixes(field string, raw []string) ([]string, error) {
	if len(raw) > maxTerms {
		return nil, &FieldError{field, "too_many", ""}
	}
	var out []string
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		code, check, dashed := strings.Cut(s, "-")
		if len(code) != 8 || strings.Trim(code, "0123456789") != "" || dashed && (len(check) != 1 || strings.Trim(check, "0123456789") != "") {
			return nil, &FieldError{field, "code", s}
		}
		p := strings.TrimRight(code, "0")
		if len(p) < 2 {
			p = code[:2]
		}
		if p == "00" {
			return nil, &FieldError{field, "code", s}
		}
		out = append(out, p)
	}
	return out, nil
}
