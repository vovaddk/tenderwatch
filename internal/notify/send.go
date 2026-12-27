package notify

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/i18n"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Sender delivers planned notifications.
//
// The Bot API has no request identifier, so Telegram cannot tell a repeated
// message from a new one. The sender therefore writes "sending" down and commits
// BEFORE it talks to Telegram. After a crash the row still says "sending", and
// the honest answer is "unknown": the message may already be in the chat. By
// default such a message is not repeated. It is shown on the status page, and
// the next message to the same chat mentions it.
type Sender struct {
	DB  *pgxpool.Pool
	Bot interface {
		Send(ctx context.Context, m Message) Result
	}
	Loc     *time.Location
	Now     func() time.Time
	Log     *slog.Logger
	Board   string        // public address of the web board
	Pace    time.Duration // pause between messages to one chat; Telegram allows about one a second
	Timeout time.Duration // for one attempt

	// BeforeSend, when set, runs after the row is committed as "sending" and
	// before the request. Tests use it to stop the process at the worst moment.
	BeforeSend func()
}

// abandoned is when a "sending" row is considered left behind by a dead process.
// It is far above Timeout, so a live attempt always finishes first.
func (s *Sender) abandoned() time.Duration { return 4 * s.Timeout }

type channel struct {
	id        int64
	chat      int64
	lang      string
	sched     Schedule
	onUnknown string
	streak    int
}

type outgoing struct {
	id      int64
	attempt int
	msg     Message
	doubts  []int64
	unclear int // earlier attempts without a clear answer
}

// Step does one unit of work: settles abandoned attempts, builds a due summary
// or sends one message. It returns false when there is nothing to do now.
func (s *Sender) Step(ctx context.Context) (bool, error) {
	if err := s.recover(ctx); err != nil {
		return false, err
	}
	if did, err := s.bundle(ctx); did || err != nil {
		return did, err
	}
	out, ch, err := s.claim(ctx)
	if err != nil {
		return false, err
	}
	if ch == nil {
		return false, nil
	}
	if out == nil {
		return true, nil // the event lost its meaning and was dropped
	}
	if s.BeforeSend != nil {
		s.BeforeSend()
	}
	// A request that has begun is finished even when the process is being
	// stopped: cutting it off would leave one more message in doubt.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.Timeout)
	res := s.Bot.Send(sendCtx, out.msg)
	cancel()
	// The answer must be saved even if the process is being stopped: this is the
	// only knowledge about the message we will ever have.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return true, s.settle(saveCtx, out, ch, res)
}

// recover turns attempts of dead processes into "unknown".
func (s *Sender) recover(ctx context.Context) error {
	now := s.Now()
	_, err := s.DB.Exec(ctx, `
		UPDATE notifications n SET
			state = CASE WHEN c.on_unknown = 'resend' AND n.doubts + 1 < $3 THEN 'pending' ELSE 'unknown' END,
			doubts = n.doubts + 1, settled_at = $1::timestamptz, error = 'the process stopped before Telegram answered'
		FROM channels c WHERE c.id = n.channel_id AND n.state = 'sending' AND n.sending_at < $1::timestamptz - $2::interval`,
		now, s.abandoned(), maxRepeats)
	return err
}

// maxRepeats limits attempts without a clear answer for channels that prefer a
// possible repeat to a possible loss.
const maxRepeats = 3

const channelColumns = `c.id, coalesce(c.chat_id, 0), c.lang, c.mode = 'digest', c.digest_at, c.quiet_from, c.quiet_to, c.on_unknown, c.fail_streak`

func (s *Sender) scanChannel(row pgx.Row) (*channel, error) {
	c := &channel{sched: Schedule{Loc: s.Loc}}
	err := row.Scan(&c.id, &c.chat, &c.lang, &c.sched.Digest, &c.sched.DigestAt, &c.sched.QuietFrom, &c.sched.QuietTo, &c.onUnknown, &c.streak)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func (s *Sender) writer(c *channel, now time.Time) writer {
	return writer{Printer: i18n.Printer{Lang: c.lang, Loc: s.Loc}, board: s.Board, now: now}
}

// bundle replaces due events of one channel with a summary message.
func (s *Sender) bundle(ctx context.Context) (did bool, err error) {
	now := s.Now()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := s.scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM channels c
			WHERE c.enabled AND c.chat_id IS NOT NULL AND EXISTS (SELECT FROM notifications n WHERE n.channel_id = c.id
				AND n.state = 'pending' AND n.delivery = 'digest' AND n.due_at <= $1)
			ORDER BY c.id LIMIT 1 FOR UPDATE SKIP LOCKED`, now))
		if err != nil || c == nil {
			return err
		}
		did = true
		rows, err := tx.Query(ctx, `SELECT n.id, n.kind, n.payload, t.doc, coalesce(b.state, '') FROM notifications n
			JOIN tenders t ON t.id = n.tender_id LEFT JOIN board b ON b.tender_id = t.id
			WHERE n.channel_id = $1 AND n.state = 'pending' AND n.delivery = 'digest' AND n.due_at <= $2 ORDER BY t.tender_end NULLS LAST, n.id`, c.id, now)
		if err != nil {
			return err
		}
		var items []digestItem
		var dropped []int64
		for rows.Next() {
			it := digestItem{tender: &tender.Tender{}}
			var p ChangePayload
			var state string
			if err := rows.Scan(&it.id, &it.kind, &p, it.tender, &state); err != nil {
				rows.Close()
				return err
			}
			it.changes = p.Changes
			if !stillMatters(it.kind, it.tender, state, now) {
				dropped = append(dropped, it.id)
				continue
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE notifications SET state = 'dropped', settled_at = $2 WHERE id = ANY($1)`, dropped, now); err != nil {
			return err
		}
		if len(items) == 1 {
			// A summary of one event is just that event.
			_, err := tx.Exec(ctx, `UPDATE notifications SET delivery = 'single' WHERE id = $1`, items[0].id)
			return err
		}
		for i := range items {
			if items[i].reasons, err = reasons(ctx, tx, items[i].tender.ID); err != nil {
				return err
			}
		}
		for _, part := range s.writer(c, now).digest(items) {
			var id int64
			// The first event of a part names the summary, so it cannot be made twice.
			if err := tx.QueryRow(ctx, `INSERT INTO notifications (channel_id, kind, event_key, payload, delivery, due_at, created_at)
				VALUES ($1, 'digest', 'digest:' || $2::bigint, $3, 'single', $4, $4) RETURNING id`,
				c.id, part.ids[0], digestPayload{part.text, len(part.ids)}, now).Scan(&id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE notifications SET state = 'bundled', digest_id = $2 WHERE id = ANY($1)`, part.ids, id); err != nil {
				return err
			}
		}
		return nil
	})
	return did, err
}

type digestPayload struct {
	HTML  string `json:"html"`
	Count int    `json:"count"`
}

// stillMatters checks an event once more just before it is worded: hours may
// have passed since it was planned.
func stillMatters(kind string, t *tender.Tender, state string, now time.Time) bool {
	switch kind {
	case "match":
		return t.OpenAt(now) && state == "new"
	case "change":
		return state == "new" || state == "taken"
	}
	return true
}

func reasons(ctx context.Context, tx pgx.Tx, tenderID string) ([]why, error) {
	rows, err := tx.Query(ctx, `SELECT r.name, m.result FROM matches m JOIN rules r ON r.id = m.rule_id WHERE m.tender_id = $1 AND m.current ORDER BY m.matched_at, r.id`, tenderID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (why, error) {
		var w why
		return w, r.Scan(&w.Rule, &w.Result)
	})
}

// claim picks the next message, words it and commits it as "sending". One chat
// has at most one message on its way, so messages arrive in order. A nil message
// with a channel means that an outdated event was dropped.
func (s *Sender) claim(ctx context.Context) (out *outgoing, ch *channel, err error) {
	now := s.Now()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := s.scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM channels c
			WHERE c.enabled AND c.chat_id IS NOT NULL AND c.next_send_at <= $1
			AND EXISTS (SELECT FROM notifications n WHERE n.channel_id = c.id AND n.state = 'pending' AND n.delivery = 'single' AND n.due_at <= $1)
			AND NOT EXISTS (SELECT FROM notifications n WHERE n.channel_id = c.id AND n.state = 'sending')
			ORDER BY c.next_send_at, c.id LIMIT 1 FOR UPDATE SKIP LOCKED`, now))
		if err != nil || c == nil {
			return err
		}
		// The lock was taken after the query began. Another sender may have claimed
		// a message in between, so look again now that nobody else can.
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM notifications WHERE channel_id = $1 AND state = 'sending')`, c.id).Scan(&busy); err != nil || busy {
			return err
		}
		o := &outgoing{}
		var kind, payloadHTML string
		var tenderID *string
		var changes ChangePayload
		var deadline *time.Time
		err = tx.QueryRow(ctx, `SELECT id, kind, tender_id, attempt, doubts, coalesce(payload->>'html', ''), payload, (payload->>'deadline')::timestamptz
			FROM notifications WHERE channel_id = $1 AND state = 'pending' AND delivery = 'single' AND due_at <= $2 ORDER BY due_at, id LIMIT 1`,
			c.id, now).Scan(&o.id, &kind, &tenderID, &o.attempt, &o.unclear, &payloadHTML, &changes, &deadline)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ch = c
		w := s.writer(c, now)
		o.msg.ChatID = c.chat
		_, _, quiet := c.sched.Quiet(now)
		o.msg.Silent = quiet && kind != "test"

		switch kind {
		case "digest":
			o.msg.HTML = payloadHTML
		case "test":
			o.msg.HTML = w.T("tg.test")
		default:
			var t tender.Tender
			var state string
			err := tx.QueryRow(ctx, `SELECT t.doc, coalesce(b.state, '') FROM tenders t LEFT JOIN board b ON b.tender_id = t.id WHERE t.id = $1`, tenderID).Scan(&t, &state)
			if err != nil {
				return err
			}
			moved := deadline != nil && (t.TenderEnd == nil || !t.TenderEnd.Equal(*deadline))
			if !stillMatters(kind, &t, state, now) || kind == "reminder" && (moved || !t.OpenAt(now) || state == "dismissed" || state == "") {
				_, err := tx.Exec(ctx, `UPDATE notifications SET state = 'dropped', settled_at = $2 WHERE id = $1`, o.id, now)
				return err
			}
			why, err := reasons(ctx, tx, t.ID)
			if err != nil {
				return err
			}
			switch kind {
			case "match":
				o.msg.HTML = fit(len(why), func(n int) string { return w.T("tg.match") + "\n" + w.facts(&t, why[:n]) })
			case "change":
				o.msg.HTML = fit(changesShown, func(n int) string {
					return w.T("tg.change") + "\n" + w.changes(changes.Changes, n) + "\n" + w.facts(&t, nil)
				})
			case "reminder":
				o.msg.HTML = w.T("tg.reminder", w.Left(t.TenderEnd.Sub(now))) + "\n" + w.facts(&t, nil)
			}
			o.msg.Buttons = w.buttons(&t, state)
		}
		if o.unclear > 0 {
			o.msg.HTML = w.T("tg.repeat") + "\n" + o.msg.HTML
		}

		// Mention earlier messages nobody knows the fate of.
		rows, err := tx.Query(ctx, `SELECT n.id, coalesce(t.doc->>'title', '') FROM notifications n LEFT JOIN tenders t ON t.id = n.tender_id
			WHERE n.channel_id = $1 AND n.state = 'unknown' AND n.flagged_by IS NULL ORDER BY n.id`, c.id)
		if err != nil {
			return err
		}
		var subjects []string
		for rows.Next() {
			var id int64
			var title string
			if err := rows.Scan(&id, &title); err != nil {
				rows.Close()
				return err
			}
			if title == "" {
				title = w.T("tg.digest")
			}
			o.doubts, subjects = append(o.doubts, id), append(subjects, title)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		o.msg.HTML += w.warning(subjects)

		o.attempt++
		if _, err := tx.Exec(ctx, `UPDATE notifications SET state = 'sending', attempt = $2, sending_at = $3, body = $4, error = NULL WHERE id = $1`,
			o.id, o.attempt, now, o.msg.HTML); err != nil {
			return err
		}
		out = o
		return nil
	})
	return out, ch, err
}

// settle writes down what became of the attempt. The attempt number guards
// against a process that slept through its own timeout: by then the row belongs
// to somebody else.
func (s *Sender) settle(ctx context.Context, o *outgoing, c *channel, r Result) error {
	now := s.Now()
	if r.Outcome != Delivered {
		s.Log.Warn("telegram", "notification", o.id, "outcome", r.Outcome, "error", r.Err)
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		put := func(state string, due time.Time) error {
			_, err := tx.Exec(ctx, `UPDATE notifications SET state = $3, settled_at = CASE WHEN $3 = 'pending' THEN NULL ELSE $4::timestamptz END,
				message_id = nullif($5, 0), error = nullif($6, ''), due_at = greatest(due_at, $7)
				WHERE id = $1 AND attempt = $2 AND state IN ('sending', 'unknown')`, o.id, o.attempt, state, now, r.MessageID, r.Err, due)
			return err
		}
		hold := func(pause time.Duration, streak int) error {
			_, err := tx.Exec(ctx, `UPDATE channels SET next_send_at = greatest(next_send_at, $2), fail_streak = $3 WHERE id = $1`, c.id, now.Add(pause), streak)
			return err
		}
		backoff := min(30*time.Second<<min(c.streak, 6), 15*time.Minute)

		switch r.Outcome {
		case Delivered:
			if _, err := tx.Exec(ctx, `UPDATE notifications SET flagged_by = $2 WHERE id = ANY($1)`, o.doubts, o.id); err != nil {
				return err
			}
			return errors.Join(put("sent", now), hold(s.Pace, 0))
		case NotSent:
			// This attempt did not count: nothing left our side. The channel follows
			// a moved group only if it was not linked elsewhere or cut off meanwhile.
			if _, err := tx.Exec(ctx, `UPDATE channels SET chat_id = $2 WHERE id = $1 AND chat_id = $3 AND $2 <> 0`, c.id, r.MovedTo, c.chat); err != nil {
				return err
			}
			switch {
			case r.MovedTo != 0:
				return put("pending", now)
			case r.RetryAfter > 0:
				return errors.Join(put("pending", now), hold(r.RetryAfter+time.Second, c.streak))
			}
			return errors.Join(put("pending", now), hold(backoff, c.streak+1))
		case Refused:
			return errors.Join(put("failed", now), hold(s.Pace, 0))
		case ChatGone:
			if _, err := tx.Exec(ctx, `UPDATE channels SET enabled = false, error = $2 WHERE id = $1 AND chat_id = $3`, c.id, r.Err, c.chat); err != nil {
				return err
			}
			return put("failed", now)
		case BadToken:
			// Every chat is affected, and only the owner can fix it.
			if _, err := tx.Exec(ctx, `UPDATE telegram_state SET error = $1, error_at = $2`, r.Err, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE channels SET next_send_at = $1`, now.Add(10*time.Minute)); err != nil {
				return err
			}
			return put("pending", now)
		}
		// Unknown. During an outage every message would end up here, so the pause
		// grows and only a few of them are put in doubt.
		if _, err := tx.Exec(ctx, `UPDATE notifications SET doubts = doubts + 1 WHERE id = $1 AND attempt = $2 AND state = 'sending'`, o.id, o.attempt); err != nil {
			return err
		}
		if c.onUnknown == "resend" && o.unclear+1 < maxRepeats {
			return errors.Join(put("pending", now), hold(backoff, c.streak+1))
		}
		return errors.Join(put("unknown", now), hold(backoff, c.streak+1))
	})
}

// Run sends until the context ends.
func (s *Sender) Run(ctx context.Context) {
	for ctx.Err() == nil {
		did, err := s.Step(ctx)
		if err != nil && ctx.Err() == nil {
			s.Log.Error("send", "error", err)
		}
		if err != nil || !did {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}
