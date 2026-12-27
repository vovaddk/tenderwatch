package notify

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/diff"
)

// Planner writes notifications down. It never talks to Telegram: a notification
// is stored in the same transaction as the event behind it, so neither can exist
// without the other.
type Planner struct {
	Loc *time.Location
}

type target struct {
	id    int64
	sched Schedule
}

func (p *Planner) targets(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]target, error) {
	rows, err := tx.Query(ctx, `SELECT c.id, c.mode = 'digest', c.digest_at, c.quiet_from, c.quiet_to FROM channels c WHERE c.enabled AND c.chat_id IS NOT NULL AND `+sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (target, error) {
		t := target{sched: Schedule{Loc: p.Loc}}
		return t, r.Scan(&t.id, &t.sched.Digest, &t.sched.DigestAt, &t.sched.QuietFrom, &t.sched.QuietTo)
	})
}

func (p *Planner) add(ctx context.Context, tx pgx.Tx, channel int64, kind, key, tenderID string, payload any, delivery string, due, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO notifications (channel_id, kind, event_key, tender_id, payload, delivery, due_at, created_at)
		VALUES ($1, $2, $3, nullif($4, ''), $5, $6, $7, $8) ON CONFLICT (channel_id, event_key) DO NOTHING`,
		channel, kind, key, tenderID, payload, delivery, due, now)
	return err
}

// Matched announces a tender found by the given rules. A channel hears about a
// tender once, however many rules find it and whenever they do.
func (p *Planner) Matched(ctx context.Context, tx pgx.Tx, now time.Time, tenderID string, ruleIDs []int64) error {
	list, err := p.targets(ctx, tx, `EXISTS (SELECT FROM rule_channels rc WHERE rc.channel_id = c.id AND rc.rule_id = ANY($1))`, ruleIDs)
	if err != nil {
		return err
	}
	for _, t := range list {
		delivery, due := t.sched.Plan(now)
		if err := p.add(ctx, tx, t.id, "match", "match:"+tenderID, tenderID, struct{}{}, delivery, due, now); err != nil {
			return err
		}
	}
	return nil
}

// ChangePayload is stored with a "change" notification.
type ChangePayload struct {
	Changes []diff.Change `json:"changes"`
}

// Changed announces important changes to the channels that follow the tender:
// those whose rules found it, for tenders in work and, if the channel asks, for
// undecided ones too.
func (p *Planner) Changed(ctx context.Context, tx pgx.Tx, now time.Time, tenderID string, modified time.Time, changes []diff.Change) error {
	var important []diff.Change
	for _, c := range changes {
		if c.Important {
			important = append(important, c)
		}
	}
	if len(important) == 0 {
		return nil
	}
	list, err := p.targets(ctx, tx, `EXISTS (SELECT FROM matches m JOIN rule_channels rc USING (rule_id) JOIN board b USING (tender_id)
		WHERE rc.channel_id = c.id AND m.tender_id = $1 AND (b.state = 'taken' OR b.state = 'new' AND c.follow = 'all'))`, tenderID)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("change:%s:%d", tenderID, modified.UnixMicro())
	for _, t := range list {
		delivery, due := t.sched.Plan(now)
		if err := p.add(ctx, tx, t.id, "change", key, tenderID, ChangePayload{important}, delivery, due, now); err != nil {
			return err
		}
	}
	return nil
}

// ReminderPayload is stored with a "reminder" notification.
type ReminderPayload struct {
	Deadline time.Time `json:"deadline"`
}

// Remind plans the deadline reminders that are due now. The key contains the
// deadline itself, so a moved deadline earns new reminders.
func (p *Planner) Remind(ctx context.Context, db *pgxpool.Pool, now time.Time) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT c.id, c.quiet_from, c.quiet_to, c.reminders, t.id, t.tender_end, b.state_at
			FROM board b JOIN tenders t ON t.id = b.tender_id JOIN matches m ON m.tender_id = t.id
			JOIN rule_channels rc ON rc.rule_id = m.rule_id JOIN channels c ON c.id = rc.channel_id
			WHERE c.enabled AND c.chat_id IS NOT NULL AND cardinality(c.reminders) > 0
			AND t.status IN ('active.enquiries', 'active.tendering') AND t.tender_end > $1 AND t.tender_end < $1 + interval '31 days'
			AND (b.state = 'taken' OR b.state = 'new' AND c.follow = 'all')`, now)
		if err != nil {
			return err
		}
		type cand struct {
			channel    int64
			sched      Schedule
			offsets    []int
			tender     string
			end, since time.Time
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			c := cand{sched: Schedule{Loc: p.Loc}}
			return c, r.Scan(&c.channel, &c.sched.QuietFrom, &c.sched.QuietTo, &c.offsets, &c.tender, &c.end, &c.since)
		})
		if err != nil {
			return err
		}
		for _, c := range list {
			offset, due := c.sched.Remind(now, c.end, c.since, c.offsets)
			if !due {
				continue
			}
			// Found late, already inside the quiet hours: wait for their end if the
			// deadline allows it, otherwise the message goes out without a sound.
			at := now
			if _, to, quiet := c.sched.Quiet(now); quiet && to.Add(30*time.Minute).Before(c.end) {
				at = to
			}
			key := fmt.Sprintf("remind:%s:%d:%d", c.tender, c.end.Unix(), offset)
			if err := p.add(ctx, tx, c.channel, "reminder", key, c.tender, ReminderPayload{c.end}, "single", at, now); err != nil {
				return err
			}
		}
		return nil
	})
}
