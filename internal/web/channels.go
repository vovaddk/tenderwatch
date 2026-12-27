package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/users"
)

type channel struct {
	ID                 int64
	Name, Lang, Mode   string
	Owner              int64
	Linked, Enabled    bool
	DigestAt           string // HH:MM
	QuietFrom, QuietTo string
	Reminders          []int
	Follow, OnUnknown  string
	Error              string
	Rules              int
	Waiting, Unclear   int
	ErrField, ErrText  string
}

func (c channel) HasReminder(m int) bool { return slices.Contains(c.Reminders, m) }
func (c channel) Quiet() bool            { return c.QuietFrom != c.QuietTo }

// reminderChoices are minutes before the deadline.
var reminderChoices = []int{7 * 24 * 60, 3 * 24 * 60, 24 * 60, 6 * 60, 3 * 60, 60}

type channelBody struct {
	C       channel
	Choices []int
	People  []users.User
	Code    string // a fresh linking code, shown once
	Bot     string
	Until   time.Time
}

func hhmm(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

func parseTime(s string) (int, bool) {
	t, err := time.Parse("15:04", s)
	return t.Hour()*60 + t.Minute(), err == nil
}

func (q *request) channels(where string, args ...any) ([]channel, error) {
	rows, err := q.s.DB.Query(q.ctx, `SELECT c.id, c.name, c.lang, c.mode, coalesce(c.owner_id, 0), c.chat_id IS NOT NULL, c.enabled, c.digest_at, c.quiet_from, c.quiet_to,
		c.reminders, c.follow, c.on_unknown, coalesce(c.error, ''),
		(SELECT count(*) FROM rule_channels rc JOIN rules r ON r.id = rc.rule_id WHERE rc.channel_id = c.id AND r.deleted_at IS NULL),
		(SELECT count(*) FROM notifications n WHERE n.channel_id = c.id AND n.state IN ('pending', 'sending')),
		(SELECT count(*) FROM notifications n WHERE n.channel_id = c.id AND n.state = 'unknown')
		FROM channels c `+where+` ORDER BY c.name, c.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (channel, error) {
		var c channel
		var digest, from, to int
		err := r.Scan(&c.ID, &c.Name, &c.Lang, &c.Mode, &c.Owner, &c.Linked, &c.Enabled, &digest, &from, &to, &c.Reminders, &c.Follow, &c.OnUnknown, &c.Error, &c.Rules, &c.Waiting, &c.Unclear)
		c.DigestAt, c.QuietFrom, c.QuietTo = hhmm(digest), hhmm(from), hhmm(to)
		return c, err
	})
}

func (s *Server) channelsPage(q *request) {
	list, err := q.channels("")
	if err != nil {
		q.broken(err)
		return
	}
	q.render(http.StatusOK, "channels", "channels", q.T("nav.channels"), list)
}

func (q *request) showChannel(status int, b channelBody) {
	var err error
	if b.People, err = q.s.Users.List(q.ctx); err != nil {
		q.broken(err)
		return
	}
	b.Choices = reminderChoices
	title := b.C.Name
	if b.C.ID == 0 {
		title = q.T("channels.new")
	}
	q.render(status, "channel", "channels", title, b)
}

func (s *Server) newChannel(q *request) {
	q.showChannel(http.StatusOK, channelBody{C: channel{Lang: q.Lang, Mode: "instant", DigestAt: "09:00", QuietFrom: "22:00", QuietTo: "08:00",
		Reminders: []int{3 * 24 * 60, 24 * 60, 3 * 60}, Follow: "taken", OnUnknown: "hold", Enabled: true}})
}

func (q *request) storedChannel() (channel, bool) {
	list, err := q.channels("WHERE c.id = $1", q.pathID())
	if err != nil {
		q.broken(err)
		return channel{}, false
	}
	if len(list) == 0 {
		q.fail(http.StatusNotFound)
		return channel{}, false
	}
	return list[0], true
}

func (s *Server) editChannel(q *request) {
	if c, ok := q.storedChannel(); ok {
		q.showChannel(http.StatusOK, channelBody{C: c})
	}
}

func (s *Server) saveChannel(q *request) {
	c := channel{Name: q.form("name"), Lang: q.form("lang"), Mode: q.form("mode"), DigestAt: q.form("digestAt"), QuietFrom: q.form("quietFrom"), QuietTo: q.form("quietTo"),
		Follow: q.form("follow"), OnUnknown: q.form("onUnknown"), Enabled: q.form("enabled") == "1", Reminders: []int{}}
	c.ID, _ = strconv.ParseInt(q.form("id"), 10, 64)
	c.Owner, _ = strconv.ParseInt(q.form("owner"), 10, 64)
	for _, v := range q.r.PostForm["reminders"] {
		if m, err := strconv.Atoi(v); err == nil && slices.Contains(reminderChoices, m) && !slices.Contains(c.Reminders, m) {
			c.Reminders = append(c.Reminders, m)
		}
	}
	if !i18n.Supported(c.Lang) || !slices.Contains([]string{"instant", "digest"}, c.Mode) || !slices.Contains([]string{"taken", "all"}, c.Follow) || !slices.Contains([]string{"hold", "resend"}, c.OnUnknown) {
		q.fail(http.StatusBadRequest)
		return
	}
	var times [3]int
	if n := len([]rune(c.Name)); n == 0 || n > 100 {
		c.ErrField, c.ErrText = "name", q.T("channel.err.name")
	}
	for i, f := range []struct{ name, value string }{{"digestAt", c.DigestAt}, {"quietFrom", c.QuietFrom}, {"quietTo", c.QuietTo}} {
		var ok bool
		if times[i], ok = parseTime(f.value); !ok && c.ErrField == "" {
			c.ErrField, c.ErrText = f.name, q.T("channel.err.time")
		}
	}
	if c.ErrField != "" {
		q.showChannel(http.StatusUnprocessableEntity, channelBody{C: c})
		return
	}
	args := []any{c.Name, c.Lang, c.Mode, c.Owner, times[0], times[1], times[2], c.Reminders, c.Follow, c.OnUnknown, c.Enabled}
	var err error
	if c.ID == 0 {
		err = s.DB.QueryRow(q.ctx, `INSERT INTO channels (name, lang, mode, owner_id, digest_at, quiet_from, quiet_to, reminders, follow, on_unknown, enabled)
			VALUES ($1, $2, $3, (SELECT id FROM users WHERE id = $4), $5, $6, $7, $8, $9, $10, $11) RETURNING id`, args...).Scan(&c.ID)
	} else {
		// Switching a refused chat back on gives it a clean start.
		err = s.DB.QueryRow(q.ctx, `UPDATE channels SET name = $1, lang = $2, mode = $3, owner_id = (SELECT id FROM users WHERE id = $4), digest_at = $5, quiet_from = $6, quiet_to = $7,
			reminders = $8, follow = $9, on_unknown = $10, error = CASE WHEN $11 AND NOT enabled THEN NULL ELSE error END, enabled = $11 WHERE id = $12 RETURNING id`, append(args, c.ID)...).Scan(&c.ID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		q.fail(http.StatusNotFound)
		return
	}
	if err != nil {
		q.broken(err)
		return
	}
	q.done("/channels/"+strconv.FormatInt(c.ID, 10), "channel")
}

const linkTime = 30 * time.Minute

// linkChannel makes a one-time code. It is shown in the answer itself and never
// travels in an address, where histories and logs would keep it.
func (s *Server) linkChannel(q *request) {
	c, ok := q.storedChannel()
	if !ok {
		return
	}
	code, hash := notify.NewLinkCode()
	until := s.Now().Add(linkTime)
	if _, err := s.DB.Exec(q.ctx, `UPDATE channels SET link_hash = $2, link_until = $3 WHERE id = $1`, c.ID, hash, until); err != nil {
		q.broken(err)
		return
	}
	b := channelBody{C: c, Code: code, Until: until}
	if s.BotName != nil {
		b.Bot = s.BotName()
	}
	q.showChannel(http.StatusOK, b)
}

func (s *Server) testChannel(q *request) {
	c, ok := q.storedChannel()
	if !ok {
		return
	}
	to := "/channels/" + strconv.FormatInt(c.ID, 10)
	if !c.Linked || !c.Enabled {
		q.done(to, "test_impossible")
		return
	}
	now := s.Now()
	if _, err := s.DB.Exec(q.ctx, `INSERT INTO notifications (channel_id, kind, event_key, delivery, due_at, created_at) VALUES ($1, 'test', $2, 'single', $3, $3) ON CONFLICT DO NOTHING`,
		c.ID, fmt.Sprintf("test:%d", now.Unix()), now); err != nil {
		q.broken(err)
		return
	}
	q.done(to, "test")
}

func (s *Server) deleteChannel(q *request) {
	tag, err := s.DB.Exec(q.ctx, `DELETE FROM channels WHERE id = $1`, q.pathID())
	switch {
	case err != nil:
		q.broken(err)
	case tag.RowsAffected() == 0:
		q.fail(http.StatusNotFound)
	default:
		q.done("/channels", "channel_deleted")
	}
}
