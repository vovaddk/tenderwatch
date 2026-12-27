package match

import (
	"errors"
	"slices"
	"testing"

	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

var tok = NewTokenizer(morph.MustUkrainian())

func paper() *tender.Tender {
	return &tender.Tender{
		ID: "a", Title: "Папір офісний А4 та канцелярські товари", Status: "active.tendering", Method: "belowThreshold",
		Description: "Закупівля без ремонту техніки",
		Buyer:       tender.Buyer{Code: "02125180", Name: "Ліцей", Region: "Львівська"},
		Value:       &tender.Money{Cents: 5_000_000, Currency: "UAH"},
		Items: []tender.Item{
			{ID: "1", Description: "Папір для друку", CPV: "30197630-1", CPVName: "Папір для друку"},
			{ID: "2", Description: "Ручки кулькові сині", CPV: "30192121-5"},
		},
	}
}

func run(t *testing.T, r Rule, x *tender.Tender) Result {
	t.Helper()
	c, err := tok.Compile(r)
	if err != nil {
		t.Fatalf("Compile(%+v): %v", r, err)
	}
	return c.Match(tok.Prepare(x))
}

func TestTokenizerSpelling(t *testing.T) {
	same := [][2]string{
		{"Cамоскид", "самоскид"},   // Latin C
		{"м’ясо", `м"ясо`},         // typographic and straight marks
		{"комп`ютер", "комп'ютер"}, //
		{"А4", "A4"},                       // Cyrillic and Latin A
		{"и\u0306од", "йод"},               // decomposed й
		{"нοутбук", "ноутбук"},             // Greek omicron
		{"laptοp", "laptop"},               //
		{"ΝΟΤΕΒΟΟΚ", "notebook"},           // Greek capitals only
		{"ΜОНІТОР", "монітор"},             // Greek capital mu
		{"5µm", "5μm"},                     // two codes of the micro sign
		{"ноу\u0335тбук", "ноутбук"},       // a decoration over a letter
		{"поста\u0301чання", "постачання"}, // stress mark
	}
	for _, p := range same {
		a, b := tok.Tokens(p[0]), tok.Tokens(p[1])
		if len(a) != 1 || len(b) != 1 || a[0].Norm != b[0].Norm {
			t.Errorf("%q and %q must be one equal word, got %+v and %+v", p[0], p[1], a, b)
		}
	}
	for _, p := range [][2]string{{"5μm", "5mm"}, {"5μm", "5мм"}, {"5μF", "5mF"}} { // micro is not milli
		if a, b := tok.Tokens(p[0]), tok.Tokens(p[1]); a[0].Norm == b[0].Norm {
			t.Errorf("%q and %q must differ", p[0], p[1])
		}
	}
	got := tok.Tokens(`Послуги "Ремонт" (дах/стіни), 2-й поверх`)
	var words []string
	for _, x := range got {
		words = append(words, x.Norm)
	}
	if want := []string{"послуги", "ремонт", "дах", "стіни", "2-й", "поверх"}; !slices.Equal(words, want) {
		t.Errorf("got %q, want %q", words, want)
	}
}

func TestWords(t *testing.T) {
	cases := []struct {
		name, title, term string
		want              bool
	}{
		{"case form", "Закупівля паперу", "папір", true},
		{"plural", "Поставка меблів для школи", "меблі", true},
		{"typed as a form", "Папір офісний", "паперу", true},
		{"other word, same root", "Паперові рушники", "папір", false},
		{"headword stays itself", "Дорогі прилади", "дорога", false},
		{"loose, any order", "Ремонт м'якої рулонної покрівлі", "покрівля ремонт", true},
		{"loose, too far", "Ремонт фасаду, вікон, дверей та ганку, фарба для покрівлі", "ремонт покрівлі", false},
		{"phrase agrees in case", "Послуги з капітального ремонту доріг", `"капітальний ремонт"`, true},
		{"phrase keeps order", "Ремонт капітальний", `"капітальний ремонт"`, false},
		{"exact form", "Сиру твердого", "=сир", false},
		{"exact form found", "Сир твердий", "=сир", true},
		{"prefix", "Електрогенераторна установка", "електрогенератор*", true},
		{"compound part", "Дизель-генератор 100 кВт", "генератор", true},
		{"unknown word by stem", "Картриджі Хрюндельборгу", "Хрюндельборг", true},
		{"one word used once", "Ремонт приміщень", "ремонт ремонт", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := run(t, Rule{Words: []string{c.term}}, &tender.Tender{Title: c.title})
			if res.OK != c.want {
				t.Errorf("term %q in %q: got %v, want %v", c.term, c.title, res.OK, c.want)
			}
		})
	}
}

func TestReasonShowsTheFind(t *testing.T) {
	res := run(t, Rule{Words: []string{"ручка"}}, paper())
	if !res.OK || len(res.Reasons) != 1 {
		t.Fatalf("got %+v", res)
	}
	r := res.Reasons[0]
	if r.Field != "item" || r.Found != "Ручки" || r.Term != "ручка" || r.Snippet[r.Marks[0].Start:r.Marks[0].End] != "Ручки" {
		t.Errorf("unexpected reason %+v", r)
	}
	long := &tender.Tender{Title: "Дуже довга назва закупівлі, яка містить багато службових слів перед головним, а саме: офісні меблі для навчального закладу і ще багато слів після нього, щоб обрізати"}
	r = run(t, Rule{Words: []string{"офісні меблі"}}, long).Reasons[0]
	if got := r.Snippet[r.Marks[1].Start:r.Marks[1].End]; got != "меблі" {
		t.Errorf("mark points at %q in %q", got, r.Snippet)
	}
}

func TestMinusAndScope(t *testing.T) {
	if run(t, Rule{Words: []string{"папір"}, Minus: []string{"канцелярський"}}, paper()).OK {
		t.Error("a minus word in the title must hide the tender")
	}
	r := Rule{Words: []string{"папір"}, Minus: []string{"ремонт"}}
	if !run(t, r, paper()).OK {
		t.Error("the long description is outside the main scope")
	}
	r.Scope = ScopeFull
	if run(t, r, paper()).OK {
		t.Error("in the full scope the minus word must work in the description")
	}
}

func TestCodes(t *testing.T) {
	cases := []struct {
		code, item string
		want       bool
	}{
		{"30190000-7", "30197630-1", true},
		{"30197630-1", "30197630-1", true},
		{"30197630-1", "30192121-5", false},
		{"30000000-9", "30197630-1", true},
		{"30000000-9", "33100000-1", false}, // the classic mistake: "3" as a prefix
		{"30000000", "30197630-1", true},
		{"90910000-9", "90911000-6", true},
	}
	for _, c := range cases {
		x := &tender.Tender{Items: []tender.Item{{CPV: c.item}}}
		if got := run(t, Rule{Codes: []string{c.code}}, x).OK; got != c.want {
			t.Errorf("rule %s, item %s: got %v", c.code, c.item, got)
		}
	}
	x := paper()
	if run(t, Rule{Words: []string{"папір"}, ExcludeCodes: []string{"30192000-1"}}, x).OK {
		t.Error("an excluded code must hide the tender")
	}
	both := Rule{Words: []string{"цемент"}, Codes: []string{"30190000-7"}}
	if !run(t, both, x).OK {
		t.Error("any: the code alone is enough")
	}
	both.Combine = CombineAll
	if run(t, both, x).OK {
		t.Error("all: the word is missing")
	}
}

func TestFilters(t *testing.T) {
	base := Rule{Words: []string{"папір"}}
	with := func(f func(*Rule)) Rule { r := base; f(&r); return r }
	cases := []struct {
		name string
		rule Rule
		want bool
	}{
		{"region", with(func(r *Rule) { r.Regions = []string{"Львівська"} }), true},
		{"other region", with(func(r *Rule) { r.Regions = []string{"Київ"} }), false},
		{"buyer", with(func(r *Rule) { r.Buyers = []string{"02125180"} }), true},
		{"other buyer", with(func(r *Rule) { r.Buyers = []string{"00000001"} }), false},
		{"procedure", with(func(r *Rule) { r.Methods = []string{"aboveThreshold"} }), false},
		{"sum on the edge", with(func(r *Rule) { r.MinCents, r.MaxCents = 5_000_000, 5_000_000 }), true},
		{"sum too small", with(func(r *Rule) { r.MinCents = 5_000_001 }), false},
		{"sum too big", with(func(r *Rule) { r.MaxCents = 4_999_999 }), false},
	}
	for _, c := range cases {
		if got := run(t, c.rule, paper()).OK; got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	x := paper()
	x.Value.Currency, x.Buyer.Region = "EUR", ""
	res := run(t, with(func(r *Rule) { r.MaxCents, r.Regions = 1, []string{"Київ"} }), x)
	if !res.OK || !slices.Equal(res.Notes, []Note{NoteNoRegion, NoteCurrency}) {
		t.Errorf("filters that cannot be checked must keep the tender and say so, got %+v", res)
	}
}

func TestCompileRefuses(t *testing.T) {
	cases := map[string]Rule{
		"words/empty":       {},
		"words/no_letters":  {Words: []string{"!!!"}},
		"words/prefix":      {Words: []string{"ка*"}},
		"codes/code":        {Codes: []string{"3019"}},
		"excludeCodes/code": {Words: []string{"папір"}, ExcludeCodes: []string{"00000000"}},
		"regions/unknown":   {Words: []string{"папір"}, Regions: []string{"Атлантида"}},
		"methods/unknown":   {Words: []string{"папір"}, Methods: []string{"reporting"}},
		"buyers/edrpou":     {Buyers: []string{"abc"}},
		"maxAmount/range":   {Words: []string{"папір"}, MinCents: 5, MaxCents: 2},
		"combine/unknown":   {Words: []string{"папір"}, Combine: "x"},
	}
	for want, r := range cases {
		_, err := tok.Compile(r)
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field+"/"+fe.Code != want {
			t.Errorf("want %s, got %v", want, err)
		}
	}
}

func TestRegionNames(t *testing.T) {
	cases := map[string]string{
		"м. Київ": "Київ", "місто Київ": "Київ", "Київ": "Київ", "Київська область": "Київська",
		"Івано-Франківська область": "Івано-Франківська", "ОДЕСЬКА ОБЛАСТЬ": "Одеська",
		"Автономна Республіка Крим": "Крим", "Львівська обл.": "Львівська", "": "", "Краків": "",
	}
	for in, want := range cases {
		if got := tender.Region(in); got != want {
			t.Errorf("Region(%q) = %q, want %q", in, got, want)
		}
	}
}
