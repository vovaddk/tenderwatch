package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/users"
)

type doubt struct {
	ID                   int64
	Kind, State, Channel string
	Title, TenderID      string
	At                   *time.Time
	Error                string
	Attempts             int
}

type statusBody struct {
	Started     bool // the feed has been read at least once
	From        *time.Time
	FeedTime    *time.Time
	CaughtUp    *time.Time
	Updated     *time.Time
	FeedError   string
	FeedErrorAt *time.Time
	Fresh       bool

	Queue, QueueFailing int
	QueueError          string
	Tenders, Open       int
	Changes             int // stored during the last day
	Sent, Waiting       int
	TelegramError       string
	TelegramErrorAt     *time.Time
	Unclear, Failed     []doubt
}

// lagLimit is how long without a finished reading of the feed looks wrong.
const lagLimit = 15 * time.Minute

func (s *Server) statusPage(q *request) {
	var b statusBody
	now := s.Now()
	err := s.DB.QueryRow(q.ctx, `SELECT started_at, feed_time, caught_up_at, updated_at, coalesce(error, ''), error_at FROM feed_state`).
		Scan(&b.From, &b.FeedTime, &b.CaughtUp, &b.Updated, &b.FeedError, &b.FeedErrorAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		q.broken(err)
		return
	}
	b.Started = err == nil
	b.Fresh = b.CaughtUp != nil && now.Sub(*b.CaughtUp) < lagLimit
	if err := s.DB.QueryRow(q.ctx, `SELECT
		(SELECT count(*) FROM fetch_queue), (SELECT count(*) FROM fetch_queue WHERE error IS NOT NULL),
		coalesce((SELECT error FROM fetch_queue WHERE error IS NOT NULL ORDER BY attempts DESC LIMIT 1), ''),
		(SELECT count(*) FROM tenders), (SELECT count(*) FROM tenders t WHERE `+openNow+`),
		(SELECT count(*) FROM changes WHERE modified > @day),
		(SELECT count(*) FROM notifications WHERE state = 'sent' AND settled_at > @day), (SELECT count(*) FROM notifications WHERE state IN ('pending', 'sending')),
		coalesce((SELECT error FROM telegram_state), ''), (SELECT error_at FROM telegram_state)`, pgx.NamedArgs{"now": now, "day": now.AddDate(0, 0, -1)}).
		Scan(&b.Queue, &b.QueueFailing, &b.QueueError, &b.Tenders, &b.Open, &b.Changes, &b.Sent, &b.Waiting, &b.TelegramError, &b.TelegramErrorAt); err != nil {
		q.broken(err)
		return
	}
	rows, err := s.DB.Query(q.ctx, `SELECT n.id, n.kind, n.state, c.name, coalesce(t.doc->>'title', ''), coalesce(n.tender_id, ''), n.settled_at, coalesce(n.error, ''), n.attempt
		FROM notifications n JOIN channels c ON c.id = n.channel_id LEFT JOIN tenders t ON t.id = n.tender_id
		WHERE n.state IN ('unknown', 'failed') ORDER BY n.settled_at DESC, n.id DESC LIMIT 100`)
	if err != nil {
		q.broken(err)
		return
	}
	var d doubt
	if _, err := pgx.ForEachRow(rows, []any{&d.ID, &d.Kind, &d.State, &d.Channel, &d.Title, &d.TenderID, &d.At, &d.Error, &d.Attempts}, func() error {
		if d.State == "failed" {
			b.Failed = append(b.Failed, d)
		} else {
			b.Unclear = append(b.Unclear, d)
		}
		return nil
	}); err != nil {
		q.broken(err)
		return
	}
	q.render(http.StatusOK, "status", "status", q.T("nav.status"), b)
}

// settleDoubt lets a person, who can look into the chat, say what Telegram did
// not: the message arrived, or it has to be sent again.
func (s *Server) settleDoubt(q *request) {
	var sql, message string
	switch q.r.PathValue("action") {
	case "arrived":
		sql, message = `UPDATE notifications SET state = 'sent', error = NULL, settled_at = $2 WHERE id = $1 AND state IN ('unknown', 'failed')`, "doubt_arrived"
	case "again":
		sql, message = `UPDATE notifications SET state = 'pending', settled_at = NULL, flagged_by = NULL, due_at = $2 WHERE id = $1 AND state IN ('unknown', 'failed')`, "doubt_again"
	default:
		q.fail(http.StatusNotFound)
		return
	}
	tag, err := s.DB.Exec(q.ctx, sql, q.pathID(), s.Now())
	if err != nil {
		q.broken(err)
		return
	}
	if tag.RowsAffected() == 0 {
		message = "doubt_gone" // somebody was faster
	}
	q.done("/status", message)
}

// ---- personal settings ----

type settingsBody struct {
	MinPassword int
	Feed        string // a fresh calendar address, shown once
	ErrField    string
	ErrText     string
}

func (q *request) showSettings(status int, b settingsBody) {
	b.MinPassword = users.MinPassword
	q.render(status, "settings", "settings", q.T("nav.settings"), b)
}

func (s *Server) settingsPage(q *request) { q.showSettings(http.StatusOK, settingsBody{}) }

func (s *Server) setLang(q *request) {
	lang := q.form("lang")
	if !i18n.Supported(lang) {
		q.fail(http.StatusBadRequest)
		return
	}
	if err := s.Users.SetLang(q.ctx, q.user.ID, lang); err != nil {
		q.broken(err)
		return
	}
	q.done("/settings", "lang")
}

func (s *Server) setPassword(q *request) {
	fresh := q.r.PostForm.Get("new")
	if fresh != q.r.PostForm.Get("repeat") {
		q.showSettings(http.StatusUnprocessableEntity, settingsBody{ErrField: "repeat", ErrText: q.T("settings.err.repeat")})
		return
	}
	err := s.Users.ChangePassword(q.ctx, q.user.ID, q.r.PostForm.Get("old"), fresh, q.token)
	switch {
	case errors.Is(err, users.ErrDenied):
		q.showSettings(http.StatusUnprocessableEntity, settingsBody{ErrField: "old", ErrText: q.T("settings.err.old")})
	case errors.Is(err, users.ErrWait):
		q.showSettings(http.StatusTooManyRequests, settingsBody{ErrField: "old", ErrText: q.T("login.wait")})
	case errors.Is(err, users.ErrPassword):
		q.showSettings(http.StatusUnprocessableEntity, settingsBody{ErrField: "new", ErrText: q.T("settings.err.new", users.MinPassword)})
	case err != nil:
		q.broken(err)
	default:
		q.done("/settings", "password")
	}
}

func (s *Server) setCalendar(q *request) {
	if q.form("action") == "off" {
		if err := s.Users.DropCalendar(q.ctx, q.user.ID); err != nil {
			q.broken(err)
			return
		}
		q.done("/settings", "calendar_off")
		return
	}
	token, err := s.Users.NewCalendar(q.ctx, q.user.ID)
	if err != nil {
		q.broken(err)
		return
	}
	q.user.Calendar = true
	q.showSettings(http.StatusOK, settingsBody{Feed: s.PublicURL + "/calendar/feed/" + token + ".ics"})
}
