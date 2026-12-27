package i18n

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

func printers(t *testing.T) (uk, en Printer) {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	return Printer{"uk", loc}, Printer{"en", loc}
}

func TestPlurals(t *testing.T) {
	uk, en := printers(t)
	for n, want := range map[int]string{0: "0 днів", 1: "1 день", 2: "2 дні", 5: "5 днів", 11: "11 днів", 12: "12 днів", 21: "21 день", 22: "22 дні", 111: "111 днів", 114: "114 днів"} {
		if got := strings.ReplaceAll(uk.N("left.days", n), "\u00a0", " "); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
	if got := en.N("left.days", 1) + en.N("left.days", 2); got != "1\u00a0day2\u00a0days" {
		t.Errorf("got %q", got)
	}
}

func TestMoneyAndLeft(t *testing.T) {
	uk, en := printers(t)
	m := &tender.Money{Cents: 173064960, Currency: "UAH"}
	if got := uk.Money(m); got != "1\u00a0730\u00a0649,60\u00a0грн" {
		t.Errorf("got %q", got)
	}
	if got := en.Money(m); got != "1,730,649.60\u00a0UAH" {
		t.Errorf("got %q", got)
	}
	if got := en.Money(&tender.Money{Cents: 5_00, Currency: "EUR"}); got != "5\u00a0EUR" {
		t.Errorf("got %q", got)
	}
	for d, want := range map[time.Duration]string{-1: "time is up", time.Second: "1\u00a0minute", 47 * time.Hour: "47\u00a0hours", 71 * time.Hour: "2\u00a0days"} {
		if got := en.Left(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// Both languages must take the same arguments, or a sentence breaks in one.
func TestSamePlaceholders(t *testing.T) {
	verb := regexp.MustCompile(`%[a-z]`)
	for key, m := range messages {
		a, b := verb.FindAllString(m[0], -1), verb.FindAllString(m[1], -1)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			t.Errorf("%s: %v and %v", key, a, b)
		}
		if m[1] == "" || m[0] == "" && !strings.HasPrefix(key, "region.") {
			t.Errorf("%s: a text is missing", key)
		}
	}
}

func TestEveryCodeHasAText(t *testing.T) {
	uk, en := printers(t)
	for _, m := range tender.Methods {
		if uk.Method(m) == m || en.Method(m) == m {
			t.Errorf("method %s has no text", m)
		}
	}
	for _, r := range tender.RegionNames {
		if en.Region(r) == r {
			t.Errorf("region %s has no English name", r)
		}
	}
	for _, k := range []string{diff.Status, diff.Cancelled, diff.Cancelling, diff.LotCancelled, diff.DeadlineLater, diff.DeadlineSoon, diff.EnquiryEnd,
		diff.Auction, diff.Value, diff.LotValue, diff.Title, diff.Description, diff.DocAdded, diff.DocReplaced, diff.DocRemoved,
		diff.ItemAdded, diff.ItemRemoved, diff.ItemChanged, diff.ItemAmount, diff.ItemPlace, diff.ItemCode, diff.CancelOff, diff.LotAuction, diff.LotAdded, diff.LotRemoved} {
		if got := uk.Change(diff.Change{Kind: k, Subject: "x", Old: "a", New: "b"}); strings.Contains(got, "change.") || strings.Contains(got, "%!") {
			t.Errorf("%s: %q", k, got)
		}
	}
}

func TestVATAlone(t *testing.T) {
	uk, en := printers(t)
	without, with := &tender.Money{Cents: 10000, Currency: "UAH"}, &tender.Money{Cents: 10000, Currency: "UAH", VAT: true}
	for _, k := range []string{diff.Value, diff.LotValue} {
		on, off := diff.Change{Kind: k, Subject: "Лот 1", OldMoney: without, NewMoney: with}, diff.Change{Kind: k, Subject: "Лот 1", OldMoney: with, NewMoney: without}
		if a, b := uk.Change(on), uk.Change(off); !strings.HasSuffix(a, " з ПДВ") || !strings.HasSuffix(b, "без ПДВ") {
			t.Errorf("%q, %q", a, b)
		}
		if a, b := en.Change(on), en.Change(off); !strings.HasSuffix(a, "includes VAT") || !strings.HasSuffix(b, "excludes VAT") {
			t.Errorf("%q, %q", a, b)
		}
	}
}
