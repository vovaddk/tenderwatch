// Package i18n turns codes, sums, dates and changes into Ukrainian or English.
package i18n

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/safe"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Printer speaks one language and shows time in one zone.
type Printer struct {
	Lang string
	Loc  *time.Location
}

func Supported(lang string) bool { return lang == "uk" || lang == "en" }

func (p Printer) index() int {
	if p.Lang == "en" {
		return 1
	}
	return 0
}

// T translates a key. An unknown key comes back as is, which the tests catch.
func (p Printer) T(key string, args ...any) string {
	m, ok := messages[key]
	if !ok {
		return key
	}
	if len(args) == 0 {
		return m[p.index()]
	}
	return fmt.Sprintf(m[p.index()], args...)
}

// Has reports whether the key is translated.
func Has(key string) bool { _, ok := messages[key]; return ok }

// N picks the plural form. Ukrainian forms are written "тендер|тендери|тендерів",
// English ones "tender|tenders". The number itself is put in front.
func (p Printer) N(key string, n int) string {
	forms := strings.Split(p.T(key), "|")
	i := len(forms) - 1
	if p.Lang == "en" {
		if n == 1 {
			i = 0
		}
	} else {
		switch d, h := n%10, n%100; {
		case d == 1 && h != 11:
			i = 0
		case d >= 2 && d <= 4 && (h < 12 || h > 14):
			i = min(1, i)
		}
	}
	return strconv.Itoa(n) + "\u00a0" + forms[i]
}

func (p Printer) Status(code string) string { return p.coded("status.", code) }
func (p Printer) Method(code string) string { return p.coded("method.", code) }
func (p Printer) Region(name string) string {
	if p.Lang == "en" {
		return p.coded("region.", name)
	}
	if strings.HasSuffix(name, "ка") {
		return name + " обл."
	}
	return name
}

func (p Printer) coded(prefix, code string) string {
	if s := p.T(prefix + code); s != prefix+code {
		return s
	}
	return code
}

// Money prints a sum, or a dash when the buyer did not name one.
func (p Printer) Money(m *tender.Money) string {
	if m == nil {
		return "—"
	}
	group, point := "\u00a0", ","
	if p.Lang == "en" {
		group, point = ",", "."
	}
	whole := strconv.FormatInt(m.Cents/100, 10)
	var b strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteString(group)
		}
		b.WriteRune(d)
	}
	if c := m.Cents % 100; c != 0 {
		fmt.Fprintf(&b, "%s%02d", point, c)
	}
	cur := m.Currency
	if cur == "UAH" && p.Lang != "en" {
		cur = "грн"
	}
	return b.String() + "\u00a0" + cur
}

var months = [2][12]string{
	{"січ", "лют", "бер", "кві", "тра", "чер", "лип", "сер", "вер", "жов", "лис", "гру"},
	{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"},
}

// When prints a moment: "24 гру 2026, 15:00".
func (p Printer) When(t time.Time) string {
	t = t.In(p.Loc)
	return fmt.Sprintf("%d %s %d, %02d:%02d", t.Day(), months[p.index()][t.Month()-1], t.Year(), t.Hour(), t.Minute())
}

// Day prints a date without the time.
func (p Printer) Day(t time.Time) string {
	t = t.In(p.Loc)
	return fmt.Sprintf("%d %s %d", t.Day(), months[p.index()][t.Month()-1], t.Year())
}

// Left prints the time remaining, rounded down so that it never promises more
// time than there is.
func (p Printer) Left(d time.Duration) string {
	switch {
	case d <= 0:
		return p.T("left.none")
	case d >= 48*time.Hour:
		return p.N("left.days", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return p.N("left.hours", int(d/time.Hour))
	default:
		return p.N("left.minutes", max(1, int(d/time.Minute)))
	}
}

const quoteLimit = 160

// Change describes one change as a plain sentence, without any markup.
func (p Printer) Change(c diff.Change) string {
	when := func(s string) string {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return p.T("change.not_set")
		}
		return p.When(t)
	}
	subject := safe.Line(c.Subject, quoteLimit)
	switch c.Kind {
	case diff.Status:
		return p.T("change.status", p.Status(c.Old), p.Status(c.New))
	case diff.Cancelled:
		if subject == "" {
			return p.T("change.cancelled")
		}
		return p.T("change.cancelled_reason", subject)
	case diff.Cancelling:
		return p.T("change.cancelling", subject)
	case diff.LotCancelled:
		return p.T("change.lot_cancelled", subject)
	case diff.DeadlineLater, diff.DeadlineSoon, diff.EnquiryEnd, diff.Auction:
		return p.T("change."+c.Kind, when(c.Old), when(c.New))
	case diff.LotAuction:
		return p.T("change.lot_auction", subject, when(c.Old), when(c.New))
	case diff.Value:
		if a, b := c.OldMoney, c.NewMoney; a != nil && b != nil && a.Cents == b.Cents && a.Currency == b.Currency {
			if b.VAT {
				return p.T("change.vat_on", p.Money(b))
			}
			return p.T("change.vat_off", p.Money(b))
		}
		return p.T("change.value", p.Money(c.OldMoney), p.Money(c.NewMoney))
	case diff.LotValue:
		if a, b := c.OldMoney, c.NewMoney; a != nil && b != nil && a.Cents == b.Cents && a.Currency == b.Currency {
			if b.VAT {
				return p.T("change.lot_vat_on", subject, p.Money(b))
			}
			return p.T("change.lot_vat_off", subject, p.Money(b))
		}
		return p.T("change.lot_value", subject, p.Money(c.OldMoney), p.Money(c.NewMoney))
	case diff.Title:
		return p.T("change.title", safe.Line(c.New, quoteLimit))
	case diff.Description:
		return p.T("change.description")
	case diff.CancelOff:
		return p.T("change.cancel_off")
	case diff.ItemAmount, diff.ItemPlace, diff.ItemCode:
		value := func(s string) string {
			if s == "" {
				return p.T("change.not_set")
			}
			if c.Kind == diff.ItemPlace {
				return p.Region(s)
			}
			return safe.Line(s, 80)
		}
		return p.T("change."+c.Kind, subject, value(c.Old), value(c.New))
	case diff.ItemChanged:
		return p.T("change.item_changed", safe.Line(c.Old, quoteLimit), safe.Line(c.New, quoteLimit))
	default: // documents, items and lots that came or went
		return p.T("change."+c.Kind, subject)
	}
}
