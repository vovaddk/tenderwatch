// Package ingest copies the Prozorro change feed into the database.
//
// It works in two steps with a queue between them. The feed reader stores "this
// tender changed" together with its new position in one transaction. The
// downloader takes tenders from the queue one by one. Either can stop at any
// moment: what was not finished is still in the database.
package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// API is the part of the Prozorro client the package needs.
type API interface {
	Feed(ctx context.Context, offset string, limit int) (prozorro.Page, error)
	Tender(ctx context.Context, id string) (*tender.Tender, error)
}

type Service struct {
	DB       *pgxpool.Pool
	API      API
	Tok      *match.Tokenizer
	Rules    *rules.Service
	Planner  *notify.Planner
	Now      func() time.Time
	Log      *slog.Logger
	Backfill time.Duration // how far back the very first run looks
	PageSize int
	Poll     time.Duration // pause when there is nothing new
}

// overlap is how far reading steps back when the server refuses the saved
// position. Tenders seen twice are recognised by their version and skipped.
const overlap = time.Hour

// ReadPage reads one feed page and returns the number of changes on it.
func (s *Service) ReadPage(ctx context.Context) (int, error) {
	cursor, err := s.position(ctx)
	if err != nil {
		return 0, err
	}
	page, err := s.API.Feed(ctx, cursor, s.PageSize)
	if errors.Is(err, prozorro.ErrBadOffset) {
		s.Log.Warn("saved feed position refused, stepping back", "error", err)
		return 0, errors.Join(err, s.stepBack(ctx, cursor))
	}
	if err != nil {
		return 0, err
	}
	return len(page.Items), s.savePage(ctx, cursor, page)
}

func (s *Service) position(ctx context.Context) (string, error) {
	now := s.Now()
	start := now.Add(-s.Backfill)
	if _, err := s.DB.Exec(ctx, `INSERT INTO feed_state (cursor, started_at, updated_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		prozorro.OffsetAt(start), start, now); err != nil {
		return "", err
	}
	var cursor string
	return cursor, s.DB.QueryRow(ctx, `SELECT cursor FROM feed_state`).Scan(&cursor)
}

// savePage stores the page and moves the position in one transaction. The
// position moves only if nobody moved it meanwhile, so two readers started by
// mistake cannot push each other past unread changes.
func (s *Service) savePage(ctx context.Context, cursor string, page prozorro.Page) error {
	latest := map[string]prozorro.FeedItem{}
	var newest *time.Time
	for _, it := range page.Items {
		if have, ok := latest[it.ID]; !ok || it.Modified.After(have.Modified) {
			latest[it.ID] = it
		}
		if newest == nil || it.Modified.After(*newest) {
			newest = &it.Modified
		}
	}
	var ids, statuses []string
	var modified []time.Time
	var wanted []bool
	for id, it := range latest {
		ids = append(ids, id)
		modified = append(modified, it.Modified)
		statuses = append(statuses, it.Status)
		wanted = append(wanted, tender.OpenStatus(it.Status) && tender.CompetitiveMethod(it.Method))
	}
	now := s.Now()
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE feed_state SET cursor = $2, feed_time = greatest(feed_time, $3), updated_at = $4,
			caught_up_at = CASE WHEN $5 THEN $4 ELSE caught_up_at END, error = NULL, error_at = NULL WHERE cursor = $1`,
			cursor, page.Next, newest, now, len(page.Items) < s.PageSize)
		if err != nil || tag.RowsAffected() == 0 || len(ids) == 0 {
			return err // zero rows: another reader has already stored this page
		}
		// Download what a company can still bid on, whatever is on the board, and
		// whatever is being downloaded right now: that copy may already be old.
		if _, err := tx.Exec(ctx, `
			INSERT INTO fetch_queue AS q (tender_id, modified, next_try_at)
			SELECT f.id, f.modified, $5 FROM unnest($1::text[], $2::timestamptz[], $3::bool[], $4::text[]) f(id, modified, wanted, status)
			LEFT JOIN tenders t ON t.id = f.id
			WHERE (t.id IS NULL OR t.modified < f.modified)
			AND (f.wanted OR EXISTS (SELECT FROM board b WHERE b.tender_id = f.id) OR EXISTS (SELECT FROM fetch_queue x WHERE x.tender_id = f.id))
			ON CONFLICT (tender_id) DO UPDATE SET modified = excluded.modified, next_try_at = excluded.next_try_at, attempts = 0, misses = 0, error = NULL
			WHERE q.modified < excluded.modified`, ids, modified, wanted, statuses, now); err != nil {
			return err
		}
		// A known tender nobody needs only has to stop looking open.
		_, err = tx.Exec(ctx, `
			UPDATE tenders t SET status = f.status, doc = jsonb_set(t.doc, '{status}', to_jsonb(f.status))
			FROM unnest($1::text[], $2::timestamptz[], $3::bool[], $4::text[]) f(id, modified, wanted, status)
			WHERE t.id = f.id AND NOT f.wanted AND t.modified < f.modified AND t.status <> f.status
			AND NOT EXISTS (SELECT FROM board b WHERE b.tender_id = t.id)`, ids, modified, wanted, statuses)
		return err
	})
}

func (s *Service) stepBack(ctx context.Context, cursor string) error {
	now := s.Now()
	var from time.Time
	err := s.DB.QueryRow(ctx, `SELECT greatest(started_at, coalesce(feed_time, started_at) - $1::interval) FROM feed_state`, overlap).Scan(&from)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `UPDATE feed_state SET cursor = $2, updated_at = $3 WHERE cursor = $1`, cursor, prozorro.OffsetAt(from), now)
	return err
}

// RunFeed reads the feed until the context ends.
func (s *Service) RunFeed(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := s.ReadPage(ctx)
		if err != nil && ctx.Err() == nil {
			s.Log.Error("feed", "error", err)
			_, _ = s.DB.Exec(ctx, `UPDATE feed_state SET error = $1, error_at = $2`, short(err), s.Now())
		}
		// A short page means the end of the feed; asking again at once is pointless.
		if err != nil || n < s.PageSize {
			sleep(ctx, s.Poll)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func short(err error) string {
	r := []rune(err.Error())
	return string(r[:min(len(r), 500)])
}
