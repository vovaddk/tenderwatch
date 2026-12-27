// Package board keeps the team's decisions about found tenders.
package board

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("tender is not on the board")
	// ErrConflict means somebody else changed the tender after the page was opened.
	ErrConflict = errors.New("the tender was changed by somebody else")
	ErrInvalid  = errors.New("invalid value")
)

// Entry is the state of one tender on the board.
type Entry struct {
	State    string
	Assignee int64  // 0: nobody
	Name     string // of the assignee
	Version  int
}

// Actor is who decides: a user on the web or a chat through a button.
type Actor struct {
	User, Channel int64
}

type Service struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

func (s *Service) Get(ctx context.Context, tenderID string) (Entry, error) {
	return get(ctx, s.DB, tenderID, "")
}

func get(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id, lock string) (Entry, error) {
	var e Entry
	err := q.QueryRow(ctx, `SELECT b.state, coalesce(b.assignee_id, 0), coalesce((SELECT name FROM users u WHERE u.id = b.assignee_id), ''), b.version
		FROM board b WHERE b.tender_id = $1 `+lock, id).Scan(&e.State, &e.Assignee, &e.Name, &e.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

// Decide moves a tender to another state. version is the one the person saw; 0
// means "only while it is still undecided", which is what a chat button offers.
// The returned entry is the present one, also together with ErrConflict.
func (s *Service) Decide(ctx context.Context, tenderID, state string, assignee int64, version int, by Actor) (Entry, error) {
	if state != "new" && state != "taken" && state != "dismissed" {
		return Entry{}, ErrInvalid
	}
	if state != "taken" {
		assignee = 0
	}
	var e Entry
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) (err error) {
		e, err = Decide(ctx, tx, s.Now(), tenderID, state, assignee, version, by)
		return err
	})
	return e, err
}

// Decide is the same step inside the caller's transaction.
func Decide(ctx context.Context, tx pgx.Tx, now time.Time, tenderID, state string, assignee int64, version int, by Actor) (Entry, error) {
	e, err := get(ctx, tx, tenderID, "FOR UPDATE")
	if err != nil {
		return e, err
	}
	if version == 0 && e.State != "new" || version != 0 && e.Version != version {
		return e, ErrConflict
	}
	if e.State == state && e.Assignee == assignee {
		return e, nil
	}
	action, detail := state, ""
	if e.State == state {
		action = "assigned"
	}
	// state_at starts the reminder clock, so handing over does not touch it.
	if _, err := tx.Exec(ctx, `UPDATE board SET state = $2, assignee_id = nullif($3, 0), version = version + 1,
		state_at = CASE WHEN state = $2 THEN state_at ELSE $4 END WHERE tender_id = $1`, tenderID, state, assignee, now); err != nil {
		return e, err
	}
	if e, err = get(ctx, tx, tenderID, ""); err != nil {
		return e, err
	}
	if assignee != 0 {
		detail = e.Name
	}
	return e, log(ctx, tx, now, tenderID, action, detail, by)
}

const MaxNote = 4000

// Note adds a note. Notes are never edited, so they need no version.
func (s *Service) Note(ctx context.Context, tenderID, text string, by Actor) error {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > MaxNote || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := get(ctx, tx, tenderID, "FOR UPDATE"); err != nil {
			return err
		}
		return log(ctx, tx, s.Now(), tenderID, "note", text, by)
	})
}

func log(ctx context.Context, tx pgx.Tx, now time.Time, tenderID, action, detail string, by Actor) error {
	_, err := tx.Exec(ctx, `INSERT INTO board_log (tender_id, user_id, channel_id, action, detail, at) VALUES ($1, nullif($2, 0), nullif($3, 0), $4, $5, $6)`,
		tenderID, by.User, by.Channel, action, detail, now)
	return err
}

// Record is one line of the board's own history.
type Record struct {
	Action, Detail, Who string
	At                  time.Time
}

func (s *Service) Log(ctx context.Context, tenderID string) ([]Record, error) {
	rows, err := s.DB.Query(ctx, `SELECT l.action, l.detail, coalesce(u.name, c.name, '—'), l.at FROM board_log l
		LEFT JOIN users u ON u.id = l.user_id LEFT JOIN channels c ON c.id = l.channel_id WHERE l.tender_id = $1 ORDER BY l.id DESC`, tenderID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Record, error) {
		var x Record
		return x, r.Scan(&x.Action, &x.Detail, &x.Who, &x.At)
	})
}
