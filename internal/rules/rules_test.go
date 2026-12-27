package rules_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/harness"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

// load stores the 240 real tenders of the evaluation set, as if they had been
// announced during the last days.
func load(t *testing.T, w *harness.World) []*tender.Tender {
	t.Helper()
	f, err := os.Open("../../eval/tenders.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var list []*tender.Tender
	b := &pgx.Batch{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		x := &tender.Tender{}
		if err := json.Unmarshal(sc.Bytes(), x); err != nil {
			t.Fatal(err)
		}
		start, end := harness.Noon.Add(-time.Duration(len(list))*2*time.Hour), harness.Noon.Add(48*time.Hour)
		x.TenderStart, x.TenderEnd, x.Status = &start, &end, "active.tendering"
		if x.ID == "" {
			x.ID = x.Number
		}
		x.Buyer = tender.Buyer{Name: "Покупець", Code: fmt.Sprintf("9%07d", len(list)%9), Region: []string{"Львівська область", "м. Київ", ""}[len(list)%3]}
		cpv := x.CPVs()
		if cpv == nil {
			cpv = []string{}
		}
		list = append(list, x)
		b.Queue(`INSERT INTO tenders (id, number, status, method, tender_start, tender_end, modified, first_seen_at, doc, keys, cpv, index_version)
			VALUES ($1, $2, $3, $4, $5, $6, $5, $5, $7, $8, $9, $10)`, x.ID, x.Number, x.Status, x.Method, start, end, x, w.Rules.Tok.Prepare(x).Keys(), cpv, morph.Version)
	}
	if err := w.DB.SendBatch(context.Background(), b).Close(); err != nil {
		t.Fatal(err)
	}
	return list
}

type topic struct {
	Key  string
	Rule match.Rule
}

// The index only speeds the search up. Asked through the database, every rule
// must find exactly what the matcher finds when it reads all tenders.
func TestIndexLosesNothing(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	list := load(t, w)
	raw, err := os.ReadFile("../../eval/topics.json")
	if err != nil {
		t.Fatal(err)
	}
	var topics []topic
	if err := json.Unmarshal(raw, &topics); err != nil {
		t.Fatal(err)
	}
	more := []match.Rule{
		{Words: []string{"елект*"}}, {Words: []string{"=UPS"}}, {Words: []string{"«електрична енергія»"}}, {Codes: []string{"30000000-9"}},
		{Words: []string{"папір", "ремонт"}, Codes: []string{"09000000-3"}}, {Words: []string{"ремонт"}, Codes: []string{"45000000-7"}, Combine: match.CombineAll},
		{Buyers: []string{list[0].Buyer.Code}, Words: []string{"послуга"}}, {Words: []string{"закупівля"}, Scope: match.ScopeFull}, {Words: []string{"послуга"}, Minus: []string{"ремонт"}, Regions: []string{"Київ", "Львівська"}},
		{Words: []string{"xyzневідоме"}},
	}
	for i, r := range more {
		topics = append(topics, topic{string(rune('a' + i)), r})
	}
	found := 0
	for _, tp := range topics {
		c, err := w.Rules.Tok.Compile(tp.Rule)
		if err != nil {
			t.Fatalf("%s: %v", tp.Key, err)
		}
		n := 0
		for _, x := range list {
			if c.Match(w.Rules.Tok.Prepare(x)).OK {
				n++
			}
		}
		p, err := w.Rules.Preview(context.Background(), tp.Rule, 8)
		if err != nil {
			t.Fatal(err)
		}
		if p.Found != n || p.Searched != len(list) {
			t.Errorf("%s: the database finds %d of %d, the matcher %d", tp.Key, p.Found, p.Searched, n)
		}
		found += n
	}
	if found < 200 {
		t.Errorf("only %d finds: the rules test nothing", found)
	}
}

func TestPreviewPeriod(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	list := load(t, w)
	p, err := w.Rules.Preview(context.Background(), match.Rule{Words: []string{"електрична енергія"}}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if p.Searched != 7*12+1 || p.Found == 0 || p.Found != p.Open || p.TermFound["електрична енергія"] != p.Found {
		t.Errorf("%d searched of %d, %d found, %d open", p.Searched, len(list), p.Found, p.Open)
	}
	if !slices.IsSortedFunc(p.Tenders, func(a, b rules.PreviewTender) int { return b.Tender.TenderStart.Compare(*a.Tender.TenderStart) }) {
		t.Error("the newest must come first")
	}
}

func TestReindexAndPrune(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	list := load(t, w)
	ctx := context.Background()
	if _, err := w.DB.Exec(ctx, `UPDATE tenders SET keys = '{}', index_version = 0`); err != nil {
		t.Fatal(err)
	}
	n, err := w.Ingest.Reindex(ctx)
	if err != nil || n != len(list) {
		t.Fatalf("%d renewed, %v", n, err)
	}
	if p, err := w.Rules.Preview(ctx, match.Rule{Words: []string{"електрична енергія"}}, 8); err != nil || p.Found == 0 {
		t.Errorf("%+v %v", p, err)
	}
	if n, err := w.Ingest.Reindex(ctx); n != 0 || err != nil {
		t.Errorf("again: %d %v", n, err)
	}

	for i, state := range []string{"taken", "dismissed", "new"} {
		if _, err := w.DB.Exec(ctx, `INSERT INTO board (tender_id, state, state_at) VALUES ($1, $2, now())`, list[i].ID, state); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := w.Ingest.Prune(ctx, 30*24*time.Hour); n != 0 || err != nil {
		t.Errorf("deleted too early: %d %v", n, err)
	}
	// Open without an end date: old, but an offer can still be made.
	if _, err := w.DB.Exec(ctx, `UPDATE tenders SET tender_end = NULL WHERE id = $1`, list[3].ID); err != nil {
		t.Fatal(err)
	}
	// A removed rule is kept only for the sake of the tenders it brought.
	if _, err := w.DB.Exec(ctx, `WITH r AS (INSERT INTO rules (name, spec, active, updated_at, deleted_at) VALUES ('стара', '{}', false, now(), now()) RETURNING id)
		INSERT INTO matches (tender_id, rule_id, result, current, matched_at) SELECT $1, id, '{}', false, now() FROM r`, list[1].ID); err != nil {
		t.Fatal(err)
	}
	w.Clock.Add(33 * 24 * time.Hour)
	if n, err := w.Ingest.Prune(ctx, 30*24*time.Hour); int(n) != len(list)-2 || err != nil {
		t.Errorf("deleted %d %v", n, err)
	}
	if w.Count(`SELECT count(*) FROM board WHERE state = 'taken'`) != 1 {
		t.Error("a taken tender was deleted")
	}
	if w.Count(`SELECT count(*) FROM rules`) != 0 {
		t.Error("a removed rule stays for ever")
	}
}
