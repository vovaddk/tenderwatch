package ingest

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/store"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// Reindex recomputes the word index of tenders stored by a version with other
// word rules. Until that is done, a search could overlook them.
func (s *Service) Reindex(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := s.reindexSome(ctx)
		total += n
		if err != nil || n == 0 {
			return total, err
		}
	}
}

func (s *Service) reindexSome(ctx context.Context) (n int, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT doc FROM tenders WHERE index_version <> $1 ORDER BY id LIMIT 200 FOR UPDATE SKIP LOCKED`, morph.Version)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (tender.Tender, error) {
			var t tender.Tender
			return t, r.Scan(&t)
		})
		if err != nil || len(list) == 0 {
			return err
		}
		b := &pgx.Batch{}
		for i := range list {
			b.Queue(`UPDATE tenders SET keys = $2, index_version = $3 WHERE id = $1`, list[i].ID, s.Tok.Prepare(&list[i]).Keys(), morph.Version)
		}
		n = len(list)
		return tx.SendBatch(ctx, b).Close()
	})
	return n, err
}

// Prune deletes what closed longer than keep ago. Tenders the team took stay
// for ever, together with their history.
func (s *Service) Prune(ctx context.Context, keep time.Duration) (int64, error) {
	before := s.Now().Add(-keep)
	tag, err := s.DB.Exec(ctx, `DELETE FROM tenders t WHERE coalesce(t.tender_end, t.modified) < $1
		AND NOT (t.tender_end IS NULL AND t.status IN ('active.enquiries', 'active.tendering'))
		AND NOT EXISTS (SELECT FROM board b WHERE b.tender_id = t.id AND b.state = 'taken')`, before)
	if err != nil {
		return 0, err
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error { return store.ForgetRules(ctx, tx) }); err != nil {
		return 0, err
	}
	_, err = s.DB.Exec(ctx, `DELETE FROM notifications WHERE tender_id IS NULL AND settled_at < $1 AND state IN ('sent', 'dropped', 'failed')`, before)
	return tag.RowsAffected(), err
}
