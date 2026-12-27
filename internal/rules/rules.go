// Package rules stores search rules and applies them to stored tenders.
package rules

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/store"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

var ErrNotFound = errors.New("rule not found")

// Rule is a stored rule with the channels it reports to.
type Rule struct {
	ID       int64
	Name     string
	Spec     match.Rule
	Version  int
	Active   bool
	Channels []int64
}

type Service struct {
	DB  *pgxpool.Pool
	Tok *match.Tokenizer
	Now func() time.Time

	mu    sync.Mutex
	cache map[int64]Active
}

// Active is a rule ready for matching.
type Active struct {
	ID       int64
	Version  int
	Compiled *match.Compiled
}

// LoadActive returns the active rules, compiled. The caller's transaction must
// hold store.ShareRules, so the list cannot change before it commits.
func (s *Service) LoadActive(ctx context.Context, tx pgx.Tx) ([]Active, error) {
	rows, err := tx.Query(ctx, `SELECT id, version, spec FROM rules WHERE active AND deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type raw struct {
		id      int64
		version int
		spec    match.Rule
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (raw, error) {
		var x raw
		return x, r.Scan(&x.id, &x.version, &x.spec)
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fresh := make(map[int64]Active, len(list))
	out := make([]Active, 0, len(list))
	for _, x := range list {
		a, ok := s.cache[x.id]
		if !ok || a.Version != x.version {
			c, err := s.Tok.Compile(x.spec)
			if err != nil {
				// Saved rules were checked. A failure means the checks became
				// stricter; one such rule must not stop all the others.
				continue
			}
			a = Active{x.id, x.version, c}
		}
		fresh[x.id] = a
		out = append(out, a)
	}
	s.cache = fresh
	return out, nil
}

func (s *Service) List(ctx context.Context) ([]Rule, error) {
	return s.query(ctx, `SELECT id, name, spec, version, active,
		ARRAY(SELECT channel_id FROM rule_channels WHERE rule_id = id ORDER BY 1) FROM rules WHERE deleted_at IS NULL ORDER BY name, id`)
}

func (s *Service) Get(ctx context.Context, id int64) (Rule, error) {
	list, err := s.query(ctx, `SELECT id, name, spec, version, active,
		ARRAY(SELECT channel_id FROM rule_channels WHERE rule_id = id ORDER BY 1) FROM rules WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return Rule{}, err
	}
	if len(list) == 0 {
		return Rule{}, ErrNotFound
	}
	return list[0], nil
}

func (s *Service) query(ctx context.Context, sql string, args ...any) ([]Rule, error) {
	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Rule, error) {
		var x Rule
		return x, r.Scan(&x.ID, &x.Name, &x.Spec, &x.Version, &x.Active, &x.Channels)
	})
}

// Save creates (ID 0) or replaces a rule and re-applies it to the open tenders
// already stored. Those matches go to the board quietly: the author has just
// seen them in the preview, and hundreds of messages at once would help nobody.
// It returns the rule id and the number of tenders the rule holds on the board.
func (s *Service) Save(ctx context.Context, r Rule, author int64) (id int64, matched int, err error) {
	c, err := s.Tok.Compile(r.Spec)
	if err != nil {
		return 0, 0, err
	}
	now := s.Now()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := store.OwnRules(ctx, tx); err != nil {
			return err
		}
		same := false // the conditions are as before, so all answers stay valid
		if r.ID != 0 {
			err := tx.QueryRow(ctx, `SELECT active AND $2 AND spec = $3 FROM rules WHERE id = $1 AND deleted_at IS NULL`, r.ID, r.Active, c.Rule).Scan(&same)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		if r.ID == 0 {
			err = tx.QueryRow(ctx, `INSERT INTO rules (name, spec, active, created_by, updated_at)
				VALUES ($1, $2, $3, nullif($4, 0), $5) RETURNING id`, r.Name, c.Rule, r.Active, author, now).Scan(&id)
		} else {
			err = tx.QueryRow(ctx, `UPDATE rules SET name = $2, spec = $3, active = $4, version = version + 1, updated_at = $5
				WHERE id = $1 RETURNING id`, r.ID, r.Name, c.Rule, r.Active, now).Scan(&id)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM rule_channels WHERE rule_id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rule_channels SELECT $1, id FROM channels WHERE id = ANY($2)`, id, r.Channels); err != nil {
			return err
		}
		if same {
			return tx.QueryRow(ctx, `SELECT count(*) FROM matches WHERE rule_id = $1 AND current`, id).Scan(&matched)
		}
		if err := retire(ctx, tx, id); err != nil {
			return err
		}
		if r.Active {
			matched, err = s.applyToOpen(ctx, tx, id, c, now)
			if err != nil {
				return err
			}
		}
		return dropOrphans(ctx, tx)
	})
	return id, matched, err
}

func (s *Service) Delete(ctx context.Context, id int64) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := store.OwnRules(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE rules SET deleted_at = $2, active = false WHERE id = $1 AND deleted_at IS NULL`, id, s.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := retire(ctx, tx, id); err != nil {
			return err
		}
		if err := store.ForgetRules(ctx, tx); err != nil {
			return err
		}
		return dropOrphans(ctx, tx)
	})
}

// retire withdraws the answers of a rule whose conditions changed or which was
// removed. Tenders somebody has decided about keep the link, marked as outdated:
// through it the channels still hear about changes and deadlines of the tenders
// in work.
func retire(ctx context.Context, tx pgx.Tx, id int64) error {
	// Somebody may be deciding right now. With the rows locked, that decision
	// either is already visible to the next statement or waits for this one.
	if _, err := tx.Exec(ctx, `SELECT FROM board WHERE state = 'new' AND tender_id IN (SELECT tender_id FROM matches WHERE rule_id = $1)
		ORDER BY tender_id FOR UPDATE`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM matches m USING board b WHERE m.rule_id = $1 AND b.tender_id = m.tender_id AND b.state = 'new'`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE matches SET current = false WHERE rule_id = $1`, id)
	return err
}

// dropOrphans removes undecided tenders that no rule explains any more.
func dropOrphans(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `DELETE FROM board b WHERE state = 'new'
		AND NOT EXISTS (SELECT FROM matches m WHERE m.tender_id = b.tender_id)
		AND NOT EXISTS (SELECT FROM board_log l WHERE l.tender_id = b.tender_id)`)
	return err
}

func (s *Service) applyToOpen(ctx context.Context, tx pgx.Tx, id int64, c *match.Compiled, now time.Time) (int, error) {
	type hit struct {
		id  string
		res match.Result
	}
	var hits []hit
	err := s.scan(ctx, tx, c, `status IN ('active.enquiries', 'active.tendering') AND (tender_end IS NULL OR tender_end > $1)`, now,
		func(t *tender.Tender, res match.Result) { hits = append(hits, hit{t.ID, res}) })
	if err != nil || len(hits) == 0 {
		return 0, err
	}
	b := &pgx.Batch{}
	for _, h := range hits {
		b.Queue(`INSERT INTO matches (tender_id, rule_id, result, current, matched_at) VALUES ($1, $2, $3, true, $4)
			ON CONFLICT (tender_id, rule_id) DO UPDATE SET result = excluded.result, current = true`, h.id, id, h.res, now)
		b.Queue(`INSERT INTO board (tender_id, state_at) VALUES ($1, $2) ON CONFLICT DO NOTHING`, h.id, now)
	}
	return len(hits), tx.SendBatch(ctx, b).Close()
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// scan runs the rule over stored tenders that satisfy cond, whose only argument
// is $1. The index narrows the candidates; the matcher alone decides.
func (s *Service) scan(ctx context.Context, q querier, c *match.Compiled, cond string, arg any, found func(*tender.Tender, match.Result)) error {
	sql := `SELECT doc FROM tenders WHERE ` + cond
	args := []any{arg}
	if n := c.Narrow(); n.Usable {
		sql += ` AND (keys && $2 OR EXISTS (SELECT FROM unnest(cpv) code, unnest($3::text[]) p WHERE starts_with(code, p)))`
		args = append(args, n.Keys, n.Codes)
	}
	rows, err := q.Query(ctx, sql+` ORDER BY tender_start DESC NULLS LAST, id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t tender.Tender
		if err := rows.Scan(&t); err != nil {
			return err
		}
		if res := c.Match(s.Tok.Prepare(&t)); res.OK {
			found(&t, res)
		}
	}
	return rows.Err()
}

// Preview is what a rule would have found.
type Preview struct {
	Since     time.Time // start of the period, or of the stored data when shorter
	Searched  int       // tenders published in the period
	Found     int
	Open      int // of them still open
	Tenders   []PreviewTender
	TermFound map[string]int // how many tenders each word or code brought
}

type PreviewTender struct {
	Tender *tender.Tender
	Result match.Result
}

const previewShown = 40

// Preview tries an unsaved rule on tenders published during the last weeks.
func (s *Service) Preview(ctx context.Context, spec match.Rule, weeks int) (Preview, error) {
	c, err := s.Tok.Compile(spec)
	if err != nil {
		return Preview{}, err
	}
	now := s.Now()
	p := Preview{Since: now.AddDate(0, 0, -7*weeks), TermFound: map[string]int{}}
	var oldest *time.Time
	err = s.DB.QueryRow(ctx, `SELECT count(*), min(tender_start) FROM tenders WHERE tender_start >= $1`, p.Since).Scan(&p.Searched, &oldest)
	if err != nil {
		return Preview{}, fmt.Errorf("count tenders: %w", err)
	}
	if oldest != nil {
		p.Since = *oldest
	}
	err = s.scan(ctx, s.DB, c, `tender_start >= $1`, now.AddDate(0, 0, -7*weeks), func(t *tender.Tender, res match.Result) {
		p.Found++
		if t.OpenAt(now) {
			p.Open++
		}
		for _, r := range res.Reasons {
			p.TermFound[r.Term]++
		}
		if len(p.Tenders) < previewShown {
			p.Tenders = append(p.Tenders, PreviewTender{t, res})
		}
	})
	return p, err
}
