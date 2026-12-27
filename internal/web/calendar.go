package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/ics"
	"github.com/vovaddk/tenderwatch/internal/safe"
	"github.com/vovaddk/tenderwatch/internal/tender"
	"github.com/vovaddk/tenderwatch/internal/users"
)

type calEvent struct {
	T    *tender.Tender
	Kind string // deadline or auction
	At   time.Time
	Who  string
	New  bool // not decided yet
}

type calDay struct {
	Date    time.Time
	Outside bool // belongs to a neighbouring month
	Today   bool
	Events  []calEvent
}

type calBody struct {
	Title      string
	Month      string // 2026-12
	Prev, Next string
	Scope      string // taken, mine, all
	Weekdays   []string
	Weeks      [][]calDay
	Busy       []calDay // days with events, for narrow screens
}

func calScope(v string) string {
	if v == "mine" || v == "all" {
		return v
	}
	return "taken"
}

// events returns submission deadlines and auctions in [from, to).
func (s *Server) events(ctx context.Context, scope string, me int64, from, to time.Time) ([]calEvent, error) {
	rows, err := s.DB.Query(ctx, `SELECT t.doc - 'description' - 'documents' - 'items', coalesce(u.name, ''), b.state = 'new'
		FROM board b JOIN tenders t ON t.id = b.tender_id LEFT JOIN users u ON u.id = b.assignee_id
		WHERE (b.state = 'taken' AND ($1 <> 'mine' OR b.assignee_id = $2) OR b.state = 'new' AND $1 = 'all' AND t.status IN ('active.enquiries', 'active.tendering'))
		AND (t.tender_end >= $3 AND t.tender_end < $4 OR (t.doc->>'auctionStart')::timestamptz >= $3 AND (t.doc->>'auctionStart')::timestamptz < $4)
		ORDER BY t.tender_end, t.id`, scope, me, from, to)
	if err != nil {
		return nil, err
	}
	var out []calEvent
	for rows.Next() {
		var t tender.Tender
		var who string
		var fresh bool
		if err := rows.Scan(&t, &who, &fresh); err != nil {
			rows.Close()
			return nil, err
		}
		for _, x := range []struct {
			kind string
			at   *time.Time
		}{{"deadline", t.TenderEnd}, {"auction", t.AuctionStart}} {
			if x.at != nil && !x.at.Before(from) && x.at.Before(to) {
				out = append(out, calEvent{&t, x.kind, *x.at, who, fresh})
			}
		}
	}
	return out, rows.Err()
}

func (s *Server) calendarPage(q *request) {
	now := s.Now().In(q.Loc)
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, q.Loc)
	if m, err := time.ParseInLocation("2006-01", q.r.URL.Query().Get("month"), q.Loc); err == nil && m.Year() >= 2015 && m.Year() < 2100 {
		first = m
	}
	b := calBody{Scope: calScope(q.r.URL.Query().Get("scope")), Month: first.Format("2006-01"),
		Prev: first.AddDate(0, -1, 0).Format("2006-01"), Next: first.AddDate(0, 1, 0).Format("2006-01"),
		Title: q.T("month."+strconv.Itoa(int(first.Month()))) + " " + strconv.Itoa(first.Year())}
	// Weeks begin on Monday.
	start := first.AddDate(0, 0, -(int(first.Weekday())+6)%7)
	end := first.AddDate(0, 1, 0)
	for end.Weekday() != time.Monday {
		end = end.AddDate(0, 0, 1)
	}
	list, err := s.events(q.ctx, b.Scope, q.user.ID, start, end)
	if err != nil {
		q.broken(err)
		return
	}
	byDay := map[string][]calEvent{}
	for _, e := range list {
		key := e.At.In(q.Loc).Format(time.DateOnly)
		byDay[key] = append(byDay[key], e)
	}
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Monday {
			b.Weeks = append(b.Weeks, nil)
		}
		if len(b.Weeks) == 1 {
			b.Weekdays = append(b.Weekdays, q.T("weekday."+strconv.Itoa(int(d.Weekday()))))
		}
		day := calDay{Date: d, Outside: d.Month() != first.Month(), Today: d.Format(time.DateOnly) == now.Format(time.DateOnly), Events: byDay[d.Format(time.DateOnly)]}
		b.Weeks[len(b.Weeks)-1] = append(b.Weeks[len(b.Weeks)-1], day)
		if len(day.Events) > 0 && !day.Outside {
			b.Busy = append(b.Busy, day)
		}
	}
	q.render(http.StatusOK, "calendar", "calendar", q.T("nav.calendar"), b)
}

// export builds a calendar: recent past, so that yesterday does not vanish, and
// everything ahead.
func (s *Server) export(ctx context.Context, u users.User, scope string) (string, error) {
	p := i18n.Printer{Lang: u.Lang, Loc: s.Loc}
	now := s.Now()
	list, err := s.events(ctx, scope, u.ID, now.AddDate(0, -1, 0), now.AddDate(2, 0, 0))
	if err != nil {
		return "", err
	}
	var out []ics.Event
	for _, e := range list {
		x := ics.Event{
			UID: e.T.ID + "-" + e.Kind + "@tenderwatch", Start: e.At, End: e.At.Add(time.Hour), Modified: e.T.Modified,
			Cancelled: e.T.Status == "cancelled",
			Summary:   p.T("ics."+e.Kind) + ": " + safe.Line(e.T.Title, 200),
			Alarms:    []time.Duration{time.Hour},
		}
		if e.Kind == "deadline" {
			// The entry ends at the deadline, so nobody reads its end as extra time.
			x.Start, x.End = e.At.Add(-30*time.Minute), e.At
			x.Alarms = []time.Duration{24 * time.Hour, 3 * time.Hour}
		}
		lines := []string{p.T("tg.buyer") + ": " + safe.Line(e.T.Buyer.Name, 200), p.T("tg.value") + ": " + p.Money(e.T.Value), e.T.Number}
		if e.Who != "" {
			lines = append(lines, p.T("tender.assignee")+": "+e.Who)
		}
		if s.PublicURL != "" {
			x.URL = strings.TrimRight(s.PublicURL, "/") + "/tenders/" + e.T.ID
			lines = append(lines, x.URL)
		}
		x.Description = strings.Join(lines, "\n")
		out = append(out, x)
	}
	return ics.Calendar(p.T("ics.name"), out), nil
}

func sendCalendar(w http.ResponseWriter, body string, download bool) {
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	if download {
		w.Header().Set("Content-Disposition", `attachment; filename="tenderwatch.ics"`)
	}
	_, _ = w.Write([]byte(body)) //nolint:gosec // text/calendar with nosniff, not a page
}

func (s *Server) calendarFile(q *request) {
	body, err := s.export(q.ctx, q.user, calScope(q.r.URL.Query().Get("scope")))
	if err != nil {
		q.broken(err)
		return
	}
	sendCalendar(q.w, body, true)
}

// calendarFeed answers calendar programs, which cannot sign in: the address
// itself is the secret.
func (s *Server) calendarFeed(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutSuffix(r.PathValue("file"), ".ics")
	if !ok || len(token) != 43 {
		http.NotFound(w, r)
		return
	}
	u, err := s.Users.ByCalendar(r.Context(), token)
	if errors.Is(err, users.ErrDenied) {
		http.NotFound(w, r)
		return
	}
	var body string
	if err == nil {
		body, err = s.export(r.Context(), u, calScope(r.URL.Query().Get("scope")))
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.Log.Error("calendar feed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sendCalendar(w, body, false)
}
