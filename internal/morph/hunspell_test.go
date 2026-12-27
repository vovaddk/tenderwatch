package morph

import (
	"slices"
	"testing"
)

func TestLemmas(t *testing.T) {
	d := MustUkrainian()
	cases := map[string]string{
		"папір": "папір", "паперу": "папір", "папером": "папір",
		"меблів": "меблі", "меблями": "меблі", "ноутбуків": "ноутбук",
		"комп'ютерів": "комп'ютер", "комп'ютерної": "комп'ютерний",
		"генераторів": "генератор", "дизельного": "дизельний",
		"ремонту": "ремонт", "капітального": "капітальний", "вікон": "вікно",
		"дверей": "двері", "дощок": "дошка", "столів": "стіл", "стільців": "стілець",
		"м'яса": "м'ясо", "послуги": "послуга", "послуг": "послуга",
		"яєць": "яйце", "бензину": "бензин", "книжок": "книжка", "ліжок": "ліжко",
		"дорозі": "дорога", "дахів": "дах", "покрівлі": "покрівля",
	}
	for form, want := range cases {
		if got := d.Lemmas(form); !slices.Contains(got, want) {
			t.Errorf("Lemmas(%q) = %v, want it to contain %q", form, got, want)
		}
	}
}

func TestLemmasKeepsDifferentWordsApart(t *testing.T) {
	d := MustUkrainian()
	pairs := [][2]string{
		{"столярний", "стіл"}, {"паперовий", "папір"}, {"ремонтувати", "ремонт"},
		{"мостовий", "міст"}, {"лікарня", "ліки"}, {"дорожній", "дорога"},
	}
	for _, p := range pairs {
		if got := d.Lemmas(p[0]); slices.Contains(got, p[1]) {
			t.Errorf("Lemmas(%q) = %v, must not contain %q", p[0], got, p[1])
		}
	}
}

func TestLemmasUnknownAndEdge(t *testing.T) {
	d := MustUkrainian()
	for _, w := range []string{"", "ь", "щъыэ", "xerox", "квазібубафон"} {
		if got := d.Lemmas(w); len(got) != 0 {
			t.Errorf("Lemmas(%q) = %v, want none", w, got)
		}
	}
	if !d.IsBase("дорога") || d.IsBase("дорогою") {
		t.Error("IsBase must tell a headword from its form")
	}
}
