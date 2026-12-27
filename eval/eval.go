// Command eval measures how well rules find what a person would pick by hand.
// Run it from the repository root: go run ./eval
package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

//go:embed tenders.jsonl
var tendersFile []byte

//go:embed topics.json
var topicsFile []byte

type topic struct {
	Key      string     `json:"key"`
	Need     string     `json:"need"`
	Rule     match.Rule `json:"rule"`
	Relevant []string   `json:"relevant"`
}

// score counts right finds, wrong finds and misses.
type score struct{ hit, extra, miss int }

func (s score) precision() float64 { return ratio(s.hit, s.hit+s.extra) }
func (s score) recall() float64    { return ratio(s.hit, s.hit+s.miss) }
func (s score) f1() float64        { return ratio(2*s.hit, 2*s.hit+s.extra+s.miss) }

func ratio(a, b int) float64 {
	if b == 0 {
		return 1
	}
	return float64(a) / float64(b)
}

// sameForm compares words as they are written.
type sameForm struct{}

func (sameForm) Lemmas(w string) []string { return []string{w} }
func (sameForm) IsBase(string) bool       { return false }

// noDictionary leaves every word to the rough cutting of endings.
type noDictionary struct{}

func (noDictionary) Lemmas(string) []string { return nil }
func (noDictionary) IsBase(string) bool     { return false }

type variant struct {
	Name  string
	Words match.Lexicon
	Codes bool
	Scope string
}

var variants = []variant{
	{"Exact words, no morphology", sameForm{}, false, match.ScopeMain},
	{"Cutting endings", noDictionary{}, false, match.ScopeMain},
	{"Dictionary (used by the service)", morph.MustUkrainian(), false, match.ScopeMain},
	{"Dictionary, long description too", morph.MustUkrainian(), false, match.ScopeFull},
	{"Dictionary or ДК 021 code", morph.MustUkrainian(), true, match.ScopeMain},
}

func data() ([]*tender.Tender, []topic) {
	var list []*tender.Tender
	sc := bufio.NewScanner(bytes.NewReader(tendersFile))
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		t := &tender.Tender{}
		if err := json.Unmarshal(sc.Bytes(), t); err != nil {
			panic(err)
		}
		list = append(list, t)
	}
	var topics []topic
	if err := json.Unmarshal(topicsFile, &topics); err != nil {
		panic(err)
	}
	return list, topics
}

type miss struct {
	Topic, Number, Title string
	Extra                bool
	Why                  string
}

// measure returns the score of every topic and the list of mistakes.
func measure(v variant, list []*tender.Tender, topics []topic) ([]score, []miss) {
	tok := match.NewTokenizer(v.Words)
	docs := make([]*match.Doc, len(list))
	for i, t := range list {
		docs[i] = tok.Prepare(t)
	}
	scores := make([]score, len(topics))
	var wrong []miss
	for i, tp := range topics {
		r := tp.Rule
		r.Scope = v.Scope
		if !v.Codes {
			r.Codes = nil
		}
		c, err := tok.Compile(r)
		if err != nil {
			panic(err)
		}
		for j, d := range docs {
			res := c.Match(d)
			want := slices.Contains(tp.Relevant, list[j].Number)
			switch {
			case res.OK && want:
				scores[i].hit++
			case res.OK:
				scores[i].extra++
				wrong = append(wrong, miss{tp.Key, list[j].Number, list[j].Title, true, res.Reasons[0].Term + " → " + res.Reasons[0].Found})
			case want:
				scores[i].miss++
				wrong = append(wrong, miss{tp.Key, list[j].Number, list[j].Title, false, ""})
			}
		}
	}
	return scores, wrong
}

func total(s []score) (sum score, macroF1 float64) {
	for _, x := range s {
		sum.hit += x.hit
		sum.extra += x.extra
		sum.miss += x.miss
		macroF1 += x.f1() / float64(len(s))
	}
	return sum, macroF1
}

func report(w io.Writer, mistakes bool) {
	list, topics := data()
	pairs := 0
	for _, t := range topics {
		pairs += len(t.Relevant)
	}
	fmt.Fprintf(w, "%d tenders, %d topics, %d relevant pairs\n\n", len(list), len(topics), pairs)
	fmt.Fprintln(w, "| Way of comparing | Found | Missed | Extra | Precision | Recall | F1 averaged over topics |\n|---|---:|---:|---:|---:|---:|---:|")
	for _, v := range variants {
		s, _ := measure(v, list, topics)
		sum, macro := total(s)
		fmt.Fprintf(w, "| %s | %d | %d | %d | %.0f%% | %.0f%% | %.2f |\n", v.Name, sum.hit, sum.miss, sum.extra, 100*sum.precision(), 100*sum.recall(), macro)
	}
	fmt.Fprintln(w, "\n| Topic | Relevant | Words: found / missed / extra | Words or codes: found / missed / extra |\n|---|---:|---:|---:|")
	words, wrong := measure(variants[2], list, topics)
	codes, wrongCodes := measure(variants[4], list, topics)
	for i, t := range topics {
		fmt.Fprintf(w, "| %s | %d | %d / %d / %d | %d / %d / %d |\n", t.Need, len(t.Relevant), words[i].hit, words[i].miss, words[i].extra, codes[i].hit, codes[i].miss, codes[i].extra)
	}
	if !mistakes {
		return
	}
	for name, l := range map[string][]miss{"words": wrong, "words or codes": wrongCodes} {
		fmt.Fprintf(w, "\nMistakes, %s:\n", name)
		for _, m := range l {
			kind := "missed"
			if m.Extra {
				kind = "extra (" + m.Why + ")"
			}
			fmt.Fprintf(w, "%s %s %s: %s\n", m.Topic, m.Number, kind, strings.TrimSpace(string([]rune(m.Title)[:min(len([]rune(m.Title)), 110)])))
		}
	}
}

func main() { report(os.Stdout, slices.Contains(os.Args[1:], "-mistakes")) }
