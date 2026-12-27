package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// The numbers in the README are printed by this tool. If a change of the code
// moves them, this test asks to look at the change and to update the README.
func TestReadmeShowsTheseNumbers(t *testing.T) {
	var b bytes.Buffer
	report(&b, false)
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(readme), "\r\n", "\n")
	for line := range strings.SplitSeq(b.String(), "\n") {
		if strings.HasPrefix(line, "| ") && !strings.Contains(text, line) {
			t.Errorf("not in the README: %s", line)
		}
	}
}

func TestDictionaryIsWorthIt(t *testing.T) {
	list, topics := data()
	f1 := map[string]float64{}
	for _, v := range variants {
		s, _ := measure(v, list, topics)
		_, f1[v.Name] = total(s)
	}
	if f1[variants[2].Name] <= f1[variants[1].Name] || f1[variants[1].Name] <= f1[variants[0].Name] {
		t.Errorf("%v", f1)
	}
	if f1[variants[2].Name] < 0.88 {
		t.Errorf("quality fell to %.2f", f1[variants[2].Name])
	}
}

func TestLabelsPointAtTenders(t *testing.T) {
	list, topics := data()
	known := map[string]bool{}
	for _, x := range list {
		if known[x.Number] {
			t.Errorf("%s twice", x.Number)
		}
		known[x.Number] = true
	}
	for _, tp := range topics {
		for _, n := range tp.Relevant {
			if !known[n] {
				t.Errorf("%s: no tender %s", tp.Key, n)
			}
		}
	}
}
