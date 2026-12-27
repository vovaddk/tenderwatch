package ingest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/diff"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/store"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// leaseTime exceeds an ordinary download with all its retries. If the server
// asks for longer pauses, the lease may run out and somebody else may repeat the
// work; the lease number makes sure that only one result is stored.
const leaseTime = 15 * time.Minute

// errStale: the server answered with an older version than its own feed named.
// The API has several database replicas, and one may lag behind.
var errStale = errors.New("server returned an older version than announced")

// missTries is how often such an answer, or "no such tender", is refused before
// it is believed. With the growing pauses that takes about a day.
const missTries = 12

type job struct {
	id       string
	modified time.Time
	lease    int64
	attempts int
	misses   int
}

// FetchOne downloads and stores one queued tender. It returns false when the
// queue has nothing ready.
func (s *Service) FetchOne(ctx context.Context) (bool, error) {
	now := s.Now()
	var j job
	err := s.DB.QueryRow(ctx, `
		UPDATE fetch_queue SET leased_until = $1::timestamptz + $2::interval, lease = lease + 1, attempts = attempts + 1
		WHERE tender_id = (
			SELECT tender_id FROM fetch_queue
			WHERE next_try_at <= $1 AND (leased_until IS NULL OR leased_until <= $1)
			ORDER BY modified DESC LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING tender_id, modified, lease, attempts, misses`, now, leaseTime).Scan(&j.id, &j.modified, &j.lease, &j.attempts, &j.misses)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	t, err := s.API.Tender(ctx, j.id)
	missed := errors.Is(err, prozorro.ErrNotFound) || err == nil && t.Modified.Before(j.modified)
	switch {
	case missed && j.misses < missTries:
		// The feed has just named this version, so it exists: another copy of
		// their database has not received it yet.
		err = errors.Join(errStale, err)
	case missed && t == nil:
		s.Log.Warn("announced tender does not exist", "tender", j.id)
		_, err = s.DB.Exec(ctx, `DELETE FROM fetch_queue WHERE tender_id = $1 AND lease = $2 AND modified = $3`, j.id, j.lease, j.modified)
		if err == nil {
			_, err = s.DB.Exec(ctx, `UPDATE fetch_queue SET leased_until = NULL WHERE tender_id = $1 AND lease = $2`, j.id, j.lease)
		}
		return true, err
	case err == nil:
		err = s.save(ctx, j, t)
	}
	if err == nil {
		return true, nil
	}
	// The process is stopping: hand the tender back at once, without a penalty.
	if ctx.Err() != nil {
		free, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.DB.Exec(free, `UPDATE fetch_queue SET leased_until = NULL, attempts = greatest(attempts - 1, 0) WHERE tender_id = $1 AND lease = $2`, j.id, j.lease)
		return true, ctx.Err()
	}
	miss, tries := 0, j.attempts-1
	if missed { // counted apart: an outage before says nothing about a late copy
		miss, tries = 1, j.misses
	}
	pause := min(30*time.Second<<min(max(tries, 0), 10), 6*time.Hour)
	if _, dbErr := s.DB.Exec(ctx, `UPDATE fetch_queue SET leased_until = NULL, next_try_at = $3, error = $4, misses = misses + $5 WHERE tender_id = $1 AND lease = $2`,
		j.id, j.lease, s.Now().Add(pause), short(err), miss); dbErr != nil {
		return true, errors.Join(err, dbErr)
	}
	return true, fmt.Errorf("tender %s: %w", j.id, err)
}

// save stores a downloaded version with everything that follows from it: the
// history, the matches, the board and the planned notifications. All of it
// commits together with the removal from the queue, so a crash repeats the whole
// step and never half of it.
func (s *Service) save(ctx context.Context, j job, t *tender.Tender) error {
	doc := s.Tok.Prepare(t)
	keys, cpv := doc.Keys(), t.CPVs()
	if cpv == nil {
		cpv = []string{}
	}
	now := s.Now()
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// A worker whose lease ran out may find another one here; the row lock
		// makes them take turns, and the version check stops the second.
		tag, err := tx.Exec(ctx, `DELETE FROM fetch_queue WHERE tender_id = $1 AND lease = $2 AND modified <= $3`,
			j.id, j.lease, later(t.Modified, j.modified))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Changed again while we were downloading: keep the entry, free it.
			if _, err := tx.Exec(ctx, `UPDATE fetch_queue SET leased_until = NULL WHERE tender_id = $1 AND lease = $2`, j.id, j.lease); err != nil {
				return err
			}
		}
		if err := store.ShareRules(ctx, tx); err != nil {
			return err
		}

		var old tender.Tender
		err = tx.QueryRow(ctx, `SELECT doc FROM tenders WHERE id = $1 FOR UPDATE`, t.ID).Scan(&old)
		isNew := errors.Is(err, pgx.ErrNoRows)
		if err != nil && !isNew {
			return err
		}
		if isNew {
			if !t.OpenAt(now) || !tender.CompetitiveMethod(t.Method) {
				return nil // closed before we got to it
			}
			tag, err := tx.Exec(ctx, `INSERT INTO tenders (id, number, status, method, tender_start, tender_end, modified, first_seen_at, doc, keys, cpv, index_version)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT (id) DO NOTHING`,
				t.ID, t.Number, t.Status, t.Method, t.TenderStart, t.TenderEnd, t.Modified, now, t, keys, cpv, morph.Version)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errors.New("another worker has just stored this tender")
			}
		} else {
			if !t.Modified.After(old.Modified) {
				return nil // this version is already stored
			}
			if _, err := tx.Exec(ctx, `UPDATE tenders SET number = $2, status = $3, method = $4, tender_start = $5, tender_end = $6,
				modified = $7, doc = $8, keys = $9, cpv = $10, index_version = $11 WHERE id = $1`,
				t.ID, t.Number, t.Status, t.Method, t.TenderStart, t.TenderEnd, t.Modified, t, keys, cpv, morph.Version); err != nil {
				return err
			}
		}

		var changes []diff.Change
		if !isNew {
			changes = diff.Between(&old, t)
			b := &pgx.Batch{}
			for i, c := range changes {
				b.Queue(`INSERT INTO changes (tender_id, modified, ordinal, important, data) VALUES ($1, $2, $3, $4, $5)`, t.ID, t.Modified, i, c.Important, c)
			}
			if b.Len() > 0 {
				if err := tx.SendBatch(ctx, b).Close(); err != nil {
					return err
				}
			}
		}
		if err := s.applyRules(ctx, tx, now, t, doc); err != nil {
			return err
		}
		return s.Planner.Changed(ctx, tx, now, t.ID, t.Modified, changes)
	})
}

// applyRules compares one tender with all rules. Only an open tender can be
// found; one that is already on the board keeps its place when a rule stops
// fitting, marked as such, because somebody may be working on it.
func (s *Service) applyRules(ctx context.Context, tx pgx.Tx, now time.Time, t *tender.Tender, doc *match.Doc) error {
	active, err := s.Rules.LoadActive(ctx, tx)
	if err != nil {
		return err
	}
	var found []int64
	for _, a := range active {
		res := a.Compiled.Match(doc)
		if !res.OK || !t.OpenAt(now) {
			if _, err := tx.Exec(ctx, `UPDATE matches SET current = $3 WHERE tender_id = $1 AND rule_id = $2`, t.ID, a.ID, res.OK); err != nil {
				return err
			}
			continue
		}
		// xmax is zero only for a row inserted right now. A match that already
		// existed was either announced or put on the board quietly by a saved rule.
		var isNew bool
		if err := tx.QueryRow(ctx, `INSERT INTO matches (tender_id, rule_id, result, current, matched_at) VALUES ($1, $2, $3, true, $4)
			ON CONFLICT (tender_id, rule_id) DO UPDATE SET result = excluded.result, current = true RETURNING xmax = 0`,
			t.ID, a.ID, res, now).Scan(&isNew); err != nil {
			return err
		}
		if isNew {
			found = append(found, a.ID)
		}
	}
	if len(found) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO board (tender_id, state_at) VALUES ($1, $2) ON CONFLICT DO NOTHING`, t.ID, now); err != nil {
		return err
	}
	var state string
	if err := tx.QueryRow(ctx, `SELECT state FROM board WHERE tender_id = $1`, t.ID).Scan(&state); err != nil || state != "new" {
		return err // somebody has already decided about this tender
	}
	return s.Planner.Matched(ctx, tx, now, t.ID, found)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// RunFetch downloads queued tenders until the context ends.
func (s *Service) RunFetch(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := s.FetchOne(ctx)
		if err != nil && ctx.Err() == nil {
			s.Log.Warn("download", "error", err)
		}
		if !worked {
			sleep(ctx, 2*time.Second)
		} else if err != nil {
			sleep(ctx, time.Second)
		}
	}
}
