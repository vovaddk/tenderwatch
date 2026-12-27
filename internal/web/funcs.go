package web

import (
	"fmt"
	"html/template"
	"time"

	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/safe"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// piece is a part of a snippet. The template marks the found ones; the text
// itself is escaped there like any other.
type piece struct {
	Text string
	Hit  bool
}

func pieces(r match.Reason) []piece {
	if r.Snippet == "" {
		return []piece{{r.Found, true}}
	}
	var out []piece
	pos := 0
	for _, m := range r.Marks {
		if m.Start < pos || m.End > len(r.Snippet) || m.End <= m.Start {
			continue
		}
		if m.Start > pos {
			out = append(out, piece{r.Snippet[pos:m.Start], false})
		}
		out = append(out, piece{r.Snippet[m.Start:m.End], true})
		pos = m.End
	}
	if pos < len(r.Snippet) {
		out = append(out, piece{r.Snippet[pos:], false})
	}
	return out
}

// urgency drives the colour of a deadline. Colour never stands alone: the time
// left is always written next to it.
func urgency(end *time.Time, now time.Time) string {
	switch {
	case end == nil || !end.After(now):
		return "past"
	case end.Sub(now) < 24*time.Hour:
		return "hot"
	case end.Sub(now) < 72*time.Hour:
		return "warm"
	}
	return "calm"
}

func (s *Server) funcs(p i18n.Printer) template.FuncMap {
	return template.FuncMap{
		"t":      p.T,
		"n":      p.N,
		"money":  p.Money,
		"when":   func(t time.Time) string { return p.When(t) },
		"whenp":  func(t *time.Time) string { return orDash(t, p.When) },
		"clock":  func(t time.Time) string { return t.In(p.Loc).Format("15:04") },
		"day":    p.Day,
		"ahead":  func(minutes int) string { return p.Left(time.Duration(minutes) * time.Minute) },
		"sub":    func(a, b int) int { return a - b },
		"iso":    func(t time.Time) string { return t.In(p.Loc).Format(time.RFC3339) },
		"left":   func(t *time.Time) string { return p.Left(until(t, s.Now())) },
		"urgent": func(t *time.Time) string { return urgency(t, s.Now()) },
		"status": p.Status,
		"method": p.Method,
		"region": p.Region,
		"change": func(c diff.Change) string { return p.Change(c) },
		"pieces": pieces,
		// line and text clean strangers' texts from invisible characters.
		"line":      func(n int, v string) string { return safe.Line(v, n) },
		"text":      safe.Text,
		"docurl":    safe.DocumentURL,
		"tenderurl": safe.TenderURL,
		"regions":   func(t *tender.Tender) []string { return t.Regions() },
		// invalid marks a field that was filled in wrongly and puts the cursor there.
		// name always comes from a template, never from a person.
		"invalid": func(wrong, name string) template.HTMLAttr {
			if wrong != name {
				return template.HTMLAttr(`aria-describedby="` + name + `-hint"`) //nolint:gosec // see above
			}
			return template.HTMLAttr(`aria-describedby="` + name + `-hint ` + name + `-err" aria-invalid="true" autofocus`) //nolint:gosec // see above
		},
		"asset": func(name string) (string, error) {
			if u, ok := s.assets[name]; ok {
				return u, nil
			}
			return "", fmt.Errorf("no asset %q", name)
		},
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: odd number of arguments")
			}
			m := map[string]any{}
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %v", kv[i])
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
	}
}

func orDash(t *time.Time, f func(time.Time) string) string {
	if t == nil {
		return "—"
	}
	return f(*t)
}

func until(t *time.Time, now time.Time) time.Duration {
	if t == nil {
		return 0
	}
	return t.Sub(now)
}
