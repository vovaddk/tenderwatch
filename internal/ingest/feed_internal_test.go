package ingest

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/testdb"
)

// Two readers got the same page, and the slower one saves last. It must not
// move the position back or store its page over the newer state.
func TestLateReaderDoesNotMoveThePosition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	s := &Service{DB: testdb.New(t), Now: func() time.Time { return now }, Log: slog.New(slog.DiscardHandler), Backfill: time.Hour, PageSize: 10}
	first, err := s.position(ctx)
	if err != nil {
		t.Fatal(err)
	}
	page := func(id, next string) prozorro.Page {
		return prozorro.Page{Next: next, Items: []prozorro.FeedItem{{ID: strings.Repeat(id, 32), Modified: now, Status: "active.tendering", Method: "belowThreshold"}}}
	}
	for _, p := range []struct {
		from string
		page prozorro.Page
	}{{first, page("a", "2")}, {"2", page("b", "3")}, {first, page("c", "2")}} {
		if err := s.savePage(ctx, p.from, p.page); err != nil {
			t.Fatal(err)
		}
	}
	if at, err := s.position(ctx); at != "3" || err != nil {
		t.Errorf("the position is %q, want 3; %v", at, err)
	}
	var queued int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM fetch_queue`).Scan(&queued); err != nil || queued != 2 {
		t.Errorf("%d queued, want 2; %v", queued, err)
	}
}
