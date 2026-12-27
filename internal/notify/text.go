package notify

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/safe"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// maxMessage is Telegram's limit, counted in UTF-16 units after the markup is
// removed. Counting the markup as well only makes our messages a bit shorter.
const maxMessage = 4096

func length(s string) int { return len(utf16.Encode([]rune(s))) }

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// Telegram turns addresses, @names and /commands in plain text into links by
// itself, even in HTML mode. A buyer could so place any link in our message. An
// invisible joiner inside breaks the recognition and leaves the text readable.
var (
	autoLinkDot  = regexp.MustCompile(`([\p{L}\p{N}_-])\.(\p{L})`)
	address      = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	autoLinkSign = regexp.MustCompile(`://|[@/#$][\p{L}\p{N}_]`)
)

const joiner = "\u2060"

// esc prepares a stranger's text for a message.
func esc(s string) string {
	s = safe.Text(s)
	for range 2 { // neighbouring dots share a letter: a.b.c
		s = autoLinkDot.ReplaceAllString(s, "$1."+joiner+"$2")
	}
	s = address.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, ".", "."+joiner) })
	s = autoLinkSign.ReplaceAllStringFunc(s, func(m string) string { return m[:1] + joiner + m[1:] })
	return escaper.Replace(s)
}

func bold(s string) string { return "<b>" + s + "</b>" }

func link(url, text string) string {
	if url == "" {
		return text
	}
	return `<a href="` + escaper.Replace(url) + `">` + text + `</a>`
}

// why is one matched rule in a message.
type why struct {
	Rule   string
	Result match.Result
}

type writer struct {
	i18n.Printer
	board string // public address of the web board, may be empty
	now   time.Time
}

func (w writer) boardURL(id string) string {
	if w.board == "" {
		return ""
	}
	return w.board + "/tenders/" + id
}

// facts lists what a person needs for the first decision.
func (w writer) facts(t *tender.Tender, reasons []why) string {
	var b strings.Builder
	b.WriteString(bold(esc(safe.Line(t.Title, 300))) + "\n\n")
	line := func(key, value string) { b.WriteString(w.T(key) + ": " + value + "\n") }
	region := ""
	if len(t.Regions()) > 0 {
		region = ", " + esc(w.Region(t.Regions()[0]))
	}
	line("tg.buyer", esc(safe.Line(t.Buyer.Name, 150))+region)
	line("tg.value", bold(esc(w.Money(t.Value))))
	if t.TenderEnd != nil {
		line("tg.deadline", bold(w.When(*t.TenderEnd))+" ("+w.Left(t.TenderEnd.Sub(w.now))+")")
	}
	for i, r := range reasons {
		if i == 3 {
			break
		}
		line("tg.why", w.reason(r))
	}
	b.WriteString("\n" + link(safe.TenderURL(t.Number), esc(t.Number)))
	return b.String()
}

func (w writer) reason(r why) string {
	var found []string
	for i, x := range r.Result.Reasons {
		if i == 4 {
			break
		}
		found = append(found, "«"+esc(safe.Line(x.Found, 60))+"»")
	}
	return strings.Join(found, ", ") + " (" + w.T("tg.rule", esc(r.Rule)) + ")"
}

const changesShown = 8

func (w writer) changes(list []diff.Change, limit int) string {
	var b strings.Builder
	for i, c := range list {
		if i == limit {
			b.WriteString("• " + w.T("tg.more_changes", len(list)-limit) + "\n")
			break
		}
		b.WriteString("• " + esc(w.Change(c)) + "\n")
	}
	return b.String()
}

func (w writer) buttons(t *tender.Tender, state string) [][]Button {
	var rows [][]Button
	if state == "new" {
		rows = append(rows, []Button{{Text: w.T("tg.take"), Data: "take:" + t.ID}, {Text: w.T("tg.dismiss"), Data: "skip:" + t.ID}})
	}
	// Telegram refuses buttons with addresses such as http://localhost.
	if u := w.boardURL(t.ID); strings.HasPrefix(u, "https://") {
		rows = append(rows, []Button{{Text: w.T("tg.board"), URL: u}})
	}
	return rows
}

// digestItem is one event inside a summary.
type digestItem struct {
	id      int64
	kind    string
	tender  *tender.Tender
	reasons []why
	changes []diff.Change
}

type digestPart struct {
	text string
	ids  []int64
}

// digest words a summary, new tenders first, split so that each part fits.
func (w writer) digest(items []digestItem) []digestPart {
	var parts []digestPart
	cur := digestPart{}
	section := ""
	for _, kind := range []string{"match", "change"} {
		title := w.T(map[string]string{"match": "tg.digest_new", "change": "tg.digest_changed"}[kind])
		for _, it := range items {
			if it.kind != kind {
				continue
			}
			text := w.digestLine(it)
			head := ""
			if section != kind || cur.text == "" {
				head = bold(title) + "\n\n"
			}
			// 300 units are left for the heading and a possible warning line.
			if cur.text != "" && length(cur.text)+length(head)+length(text) > maxMessage-300-warningRoom {
				parts = append(parts, cur)
				cur, head = digestPart{}, bold(title)+"\n\n"
			}
			cur.text += head + text + "\n\n"
			cur.ids = append(cur.ids, it.id)
			section = kind
		}
	}
	if cur.text != "" {
		parts = append(parts, cur)
	}
	for i := range parts {
		head := w.T("tg.digest")
		if len(parts) > 1 {
			head = w.T("tg.digest_part", i+1, len(parts))
		}
		parts[i].text = bold(head) + "\n\n" + strings.TrimSpace(parts[i].text)
	}
	return parts
}

func (w writer) digestLine(it digestItem) string {
	t := it.tender
	url := safe.TenderURL(t.Number)
	if u := w.boardURL(t.ID); strings.HasPrefix(u, "https://") {
		url = u
	}
	s := "• " + link(url, esc(safe.Line(t.Title, 140))) + "\n"
	if it.kind == "change" {
		return s + strings.TrimRight(w.changes(it.changes, 3), "\n")
	}
	s += esc(w.Money(t.Value))
	if t.TenderEnd != nil {
		s += ", " + w.T("tg.deadline") + " " + w.When(*t.TenderEnd)
	}
	if len(it.reasons) > 0 {
		s += "\n" + w.T("tg.why") + ": " + w.reason(it.reasons[0])
	}
	return s
}

// warningRoom is kept free for warning, the line about an unconfirmed message.
const warningRoom = 400

func (w writer) warning(subjects []string) string {
	switch len(subjects) {
	case 0:
		return ""
	case 1:
		return "\n\n" + w.T("tg.doubt", esc(safe.Line(subjects[0], 100)))
	}
	return "\n\n" + w.T("tg.doubt_many", len(subjects))
}

// fit shortens a message until Telegram accepts it. A buyer decides how long the
// names in it are, and a refused message would hide a moved deadline.
func fit(details int, text func(details int) string) string {
	for ; ; details-- {
		if s := text(details); details <= 0 || length(s) <= maxMessage-warningRoom-100 {
			return s
		}
	}
}
