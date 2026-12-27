package ingest_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/fake"
	"github.com/vovaddk/tenderwatch/internal/harness"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/tender"
)

var ctx = context.Background()

func power() match.Rule { return match.Rule{Words: []string{"електрична енергія"}} }

func TestFeedToMessage(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Rule("Енергія", power(), w.Channel("Команда", 100))
	for i, f := range []string{"3ee56165", "7bdb374c", "210b14ed", "4a3177c6"} {
		w.Prozorro.Put(harness.Fixture(t, f), harness.Noon.Add(-time.Duration(i)*time.Minute))
	}
	w.Sync()
	w.Send()
	got := w.Telegram.Messages()
	if len(got) != 1 {
		t.Fatalf("want one message, got %d: %+v", len(got), got)
	}
	m := got[0]
	for _, part := range []string{"Новий тендер", "Електрична енергія для потреб гуртожитка", "правило «Енергія»", "https://prozorro.gov.ua/tender/UA-", "take:"} {
		if !strings.Contains(m.Text+string(m.Markup), part) {
			t.Errorf("message lacks %q:\n%s\n%s", part, m.Text, m.Markup)
		}
	}
	if m.Chat != 100 || m.Mode != "HTML" || !m.Preview.Disabled {
		t.Errorf("unexpected request %+v", m)
	}
	// Three of the four are competitive; the asset manager selection is not.
	if n := w.Count(`SELECT count(*) FROM tenders`); n != 3 {
		t.Errorf("stored %d tenders, want 3", n)
	}
	// Reading everything again changes nothing.
	if _, err := w.DB.Exec(ctx, `UPDATE feed_state SET cursor = $1`, prozorro.OffsetAt(harness.Noon.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	w.Sync()
	w.Send()
	if n := len(w.Telegram.Messages()); n != 1 {
		t.Errorf("a repeated read sent %d messages in total", n)
	}
	for a := range w.Prozorro.Agents {
		if !strings.HasPrefix(a, "tenderwatch/") || strings.Contains(a, "@") {
			t.Errorf("unexpected User-Agent %q", a)
		}
	}
}

// make copies a fixture under a new id and title.
func copyOf(t *testing.T, i int, title string) map[string]any {
	d := harness.Fixture(t, "3ee56165")
	d["id"] = fmt.Sprintf("%032x", i+1)
	d["tenderID"] = fmt.Sprintf("UA-2026-12-20-%06d-a", i+1)
	d["title"] = title
	return d
}

func TestFeedPagesWithEqualTimes(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Ingest.PageSize = 3
	for i := range 20 {
		// Whole groups are saved in the same millisecond.
		w.Prozorro.Put(copyOf(t, i, "Електрична енергія"), harness.Noon.Add(-time.Duration(i/7)*time.Minute))
	}
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders`); n != 20 {
		t.Errorf("stored %d tenders, want 20", n)
	}
}

func TestClientSurvivesFaults(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Prozorro.Put(copyOf(t, 1, "Електрична енергія"), harness.Noon)
	w.Prozorro.Fail(fake.CutBody, fake.ServerError, fake.CutBody, fake.None, fake.None, fake.ServerError, fake.CutBody)
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders`); n != 1 {
		t.Errorf("stored %d tenders", n)
	}
}

func TestRetryAfterIsRespected(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Prozorro.Fail(fake.TooMany)
	start := time.Now()
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < time.Second {
		t.Errorf("asked again after %v although the server named one second", d)
	}
}

func TestRefusedPositionStepsBack(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Prozorro.Put(copyOf(t, 1, "Електрична енергія"), harness.Noon.Add(-time.Hour))
	w.Sync()
	if _, err := w.DB.Exec(ctx, `UPDATE feed_state SET cursor = 'broken.position'`); err != nil {
		t.Fatal(err)
	}
	// Announced before the refusal: jumping to "now" would lose it.
	w.Prozorro.Put(copyOf(t, 2, "Електрична енергія"), harness.Noon.Add(-30*time.Minute))
	if _, err := w.Ingest.ReadPage(ctx); err == nil {
		t.Error("a refused position must be reported")
	}
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders`); n != 2 {
		t.Errorf("stored %d tenders, want 2", n)
	}
}

func TestStaleAnswerIsNotAccepted(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	d := copyOf(t, 1, "Електрична енергія")
	w.Prozorro.Put(d, harness.Noon.Add(-time.Minute))
	w.Sync()
	d["title"] = "Електрична енергія, нова назва"
	w.Prozorro.Put(d, harness.Noon)
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	w.Prozorro.Fail(fake.Stale)
	if _, err := w.Ingest.FetchOne(ctx); err == nil || !strings.Contains(err.Error(), "older version") {
		t.Fatalf("want a stale version error, got %v", err)
	}
	w.Clock.Add(time.Minute)
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders WHERE doc->>'title' LIKE '%нова назва'`); n != 1 {
		t.Error("the new version was lost")
	}
}

// The answers may be late for hours, also after an outage of another kind.
func TestLateAnswersAreAwaited(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	d := copyOf(t, 1, "Електрична енергія")
	w.Prozorro.Put(d, harness.Noon.Add(-time.Minute))
	w.Sync()
	d["title"] = "Електрична енергія, нова назва"
	w.Prozorro.Put(d, harness.Noon)
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(ctx, `UPDATE fetch_queue SET attempts = 40`); err != nil {
		t.Fatal(err)
	}
	start := w.Clock.Now()
	for i := range 12 {
		w.Prozorro.Fail(fake.Stale)
		if did, err := w.Ingest.FetchOne(ctx); !did || err == nil {
			t.Fatalf("try %d: the old copy was taken for the new one", i)
		}
		if i == 0 && w.Count(`SELECT count(*) FROM fetch_queue WHERE next_try_at <= $1`, start.Add(time.Minute)) != 1 {
			t.Error("the first late answer must be repeated soon")
		}
		w.Clock.Add(6 * time.Hour)
	}
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders WHERE doc->>'title' LIKE '%нова назва'`); n != 1 {
		t.Error("the new version was lost")
	}
}

// missing answers "no such tender" the first few times.
type missing struct {
	apiLike
	times int
}

func (m *missing) Tender(ctx context.Context, id string) (*tender.Tender, error) {
	if m.times--; m.times >= 0 {
		return nil, prozorro.ErrNotFound
	}
	return m.apiLike.Tender(ctx, id)
}

func TestTenderNotFoundAtFirst(t *testing.T) {
	t.Parallel()
	for times, stored := range map[int]int{1: 1, 12: 1, 1000: 0} {
		w := harness.New(t)
		w.Ingest.API = &missing{w.Ingest.API, times}
		w.Prozorro.Put(copyOf(t, 1, "Електрична енергія"), harness.Noon)
		if _, err := w.Ingest.ReadPage(ctx); err != nil {
			t.Fatal(err)
		}
		for range 20 {
			_, _ = w.Ingest.FetchOne(ctx)
			w.Clock.Add(6 * time.Hour)
		}
		if n := w.Count(`SELECT count(*) FROM tenders`); n != stored {
			t.Errorf("%d refusals: %d tenders stored, want %d", times, n, stored)
		}
		if n := w.Count(`SELECT count(*) FROM fetch_queue`); n != 0 {
			t.Errorf("%d refusals: the queue never ends", times)
		}
	}
}

// A slow worker comes back with the first version when the second is stored.
func TestOldVersionDoesNotReplaceNew(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	d := copyOf(t, 1, "Електрична енергія")
	w.Prozorro.Put(d, harness.Noon.Add(-time.Minute))
	d["title"] = "Електрична енергія, нова назва"
	w.Prozorro.Put(d, harness.Noon)
	w.Sync()
	if _, err := w.DB.Exec(ctx, `INSERT INTO fetch_queue (tender_id, modified, next_try_at) SELECT id, $1, $1 FROM tenders`, harness.Noon.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	w.Prozorro.Fail(fake.Stale)
	if did, err := w.Ingest.FetchOne(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	if w.Count(`SELECT count(*) FROM tenders WHERE doc->>'title' LIKE '%нова назва'`) != 1 || w.Count(`SELECT count(*) FROM changes`) != 0 {
		t.Error("an old version replaced the new one")
	}
}

// Stopping while a changed tender is being downloaded must not leave a counter
// below zero: the next failure would crash the program.
func TestStopThenFailure(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Prozorro.Put(copyOf(t, 1, "Електрична енергія"), harness.Noon)
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	api := w.Ingest.API
	stopping, stop := context.WithCancel(ctx)
	w.Ingest.API = hook{api, func(*tender.Tender) {
		if _, err := w.DB.Exec(ctx, `UPDATE fetch_queue SET attempts = 0`); err != nil {
			t.Error(err)
		}
		stop()
	}}
	if _, err := w.Ingest.FetchOne(stopping); err == nil {
		t.Fatal("stopped, yet no error")
	}
	w.Ingest.API = &missing{api, 1}
	if _, err := w.Ingest.FetchOne(ctx); err == nil {
		t.Fatal("no error")
	}
	w.Clock.Add(time.Hour)
	w.Sync()
	if w.Count(`SELECT count(*) FROM tenders`) != 1 {
		t.Error("the tender was lost")
	}
}

// One word too long for a database index must not keep the tender out.
func TestEndlessWord(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Rule("Енергія", power(), w.Channel("Команда", 100))
	d := copyOf(t, 1, "Електрична енергія")
	var long strings.Builder
	rnd := rand.New(rand.NewPCG(1, 1))
	for range 20_000 {
		long.WriteByte("abcdefghijklmnopqrstuvwxyz0123456789"[rnd.IntN(36)])
	}
	d["description"] = long.String()
	w.Prozorro.Put(d, harness.Noon)
	w.Sync()
	w.Send()
	if len(w.Telegram.Messages()) != 1 {
		t.Error("the tender was lost")
	}
}

func TestBrokenTenderDoesNotStopOthers(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	bad := copyOf(t, 1, "Електрична енергія")
	bad["items"] = "not a list"
	w.Prozorro.Put(bad, harness.Noon)
	w.Prozorro.Put(copyOf(t, 2, "Електрична енергія"), harness.Noon.Add(-time.Minute))
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Ingest.FetchOne(ctx); err == nil {
		t.Error("the broken tender must be reported")
	}
	if ok, err := w.Ingest.FetchOne(ctx); !ok || err != nil {
		t.Fatalf("the next tender must be stored, got %v %v", ok, err)
	}
	if n := w.Count(`SELECT count(*) FROM fetch_queue WHERE error IS NOT NULL AND next_try_at > $1`, w.Clock.Now()); n != 1 {
		t.Error("the broken tender must wait for its next try")
	}
}

// A tender that closes while its first copy is being downloaded must not stay
// open in our database for ever.
func TestClosedDuringDownload(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	d := copyOf(t, 1, "Електрична енергія")
	w.Prozorro.Put(d, harness.Noon.Add(-time.Minute))
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	inner := w.Ingest.API
	w.Ingest.API = hook{inner, func(x *tender.Tender) {
		// Between the download and the saving the tender is cancelled, and the
		// feed reader sees that first.
		d["status"] = "cancelled"
		w.Prozorro.Put(d, harness.Noon)
		if _, err := w.Ingest.ReadPage(ctx); err != nil {
			t.Error(err)
		}
	}}
	if _, err := w.Ingest.FetchOne(ctx); err != nil {
		t.Fatal(err)
	}
	w.Ingest.API = inner
	w.Sync()
	if n := w.Count(`SELECT count(*) FROM tenders WHERE status = 'active.tendering'`); n != 0 {
		t.Error("a cancelled tender still looks open")
	}
}

type hook struct {
	apiLike
	after func(*tender.Tender)
}

type apiLike interface {
	Feed(context.Context, string, int) (prozorro.Page, error)
	Tender(context.Context, string) (*tender.Tender, error)
}

func (h hook) Tender(ctx context.Context, id string) (*tender.Tender, error) {
	t, err := h.apiLike.Tender(ctx, id)
	if err == nil {
		h.after(t)
	}
	return t, err
}

// A rule saved at the same moment as a tender must still meet it, whichever
// commits first.
func TestRuleAndTenderNeverMissEachOther(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	ch := w.Channel("Команда", 100)
	const n = 25
	for i := range n {
		w.Prozorro.Put(copyOf(t, i, fmt.Sprintf("Електрична енергія мітка%02d", i)), harness.Noon.Add(-time.Duration(n-i)*time.Second))
	}
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				more, err := w.Ingest.FetchOne(ctx)
				if err != nil {
					t.Error(err)
				}
				if !more {
					return
				}
			}
		})
	}
	for i := range 12 {
		w.Rule(fmt.Sprintf("r%d", i), power(), ch)
	}
	wg.Wait()
	if got := w.Count(`SELECT count(*) FROM matches`); got != n*12 {
		t.Errorf("got %d matches, want %d", got, n*12)
	}
}

// The worst moment of the race above, made certain: the tender has already been
// compared with the rules and is not committed yet when a new rule arrives.
func TestRuleSavedWhileATenderIsBeingStored(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Rule("перше", power())
	w.Prozorro.Put(copyOf(t, 1, "Електрична енергія"), harness.Noon)
	if _, err := w.Ingest.ReadPage(ctx); err != nil {
		t.Fatal(err)
	}
	gate, err := w.DB.Begin(ctx) // stops the download just before its last step
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(ctx) }()
	if _, err := gate.Exec(ctx, `LOCK TABLE board IN EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	waiting := func(n int) {
		t.Helper()
		for range 500 {
			var now int
			if err := gate.QueryRow(ctx, `SELECT count(DISTINCT pid) FROM pg_locks WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&now); err != nil {
				t.Fatal(err)
			}
			if now == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%d transactions never waited", n)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := w.Ingest.FetchOne(ctx); err != nil {
			t.Error(err)
		}
	})
	waiting(1)
	wg.Go(func() {
		if _, _, err := w.Rules.Save(ctx, rules.Rule{Name: "друге", Spec: power(), Active: true}, 0); err != nil {
			t.Error(err)
		}
	})
	waiting(2)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if n := w.Count(`SELECT count(*) FROM matches`); n != 2 {
		t.Errorf("%d matches, want 2: the new rule and the tender missed each other", n)
	}
}

// The main promise: whatever breaks and whenever the process dies, every
// tender arrives and no message is sent twice.
func TestChaos(t *testing.T) {
	t.Parallel()
	// Without this the test could pass because nothing bad ever happened. How
	// often one seed dies depends on the speed of the machine, so all count together.
	var after, before atomic.Int64
	t.Cleanup(func() {
		if after.Load() == 0 || before.Load() == 0 {
			t.Errorf("the process died %d times after a delivery and %d times before a request", after.Load(), before.Load())
		}
	})
	for seed := range uint64(6) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			delivered, early := chaos(t, rand.New(rand.NewPCG(seed, 7)))
			after.Add(int64(delivered))
			before.Add(int64(early))
		})
	}
}

type killed struct{}

type deadlyBot struct {
	bot    *notify.Bot
	rnd    *rand.Rand
	kill   bool
	deaths int
}

func (b *deadlyBot) Send(ctx context.Context, m notify.Message) notify.Result {
	r := b.bot.Send(ctx, m)
	if b.kill && b.rnd.IntN(4) == 0 {
		b.deaths++
		panic(killed{}) // Telegram has the message, we have not written it down
	}
	return r
}

// chaos returns how many times the process died after a delivery and before a request.
func chaos(t *testing.T, rnd *rand.Rand) (int, int) {
	w := harness.New(t)
	w.Ingest.PageSize = 4
	w.Rule("Енергія", power(), w.Channel("Перший", 100), w.Channel("Другий", 200))
	bot := &deadlyBot{bot: w.Bot, rnd: rnd, kill: true}
	w.Sender.Bot = bot
	early := 0
	w.Sender.BeforeSend = func() {
		if bot.kill && rnd.IntN(6) == 0 {
			early++
			panic(killed{}) // written down as "sending", never sent
		}
	}
	const n = 15
	docs := map[int]map[string]any{}
	at := harness.Noon.Add(-time.Hour)
	put := func(i int) {
		at = at.Add(time.Duration(rnd.IntN(3)) * time.Second)
		w.Prozorro.Put(docs[i], at)
	}
	next := 0
	feedFaults := []fake.Fault{fake.None, fake.None, fake.CutBody, fake.ServerError, fake.Garbage, fake.Stale}
	sendFaults := []fake.Fault{fake.None, fake.None, fake.None, fake.AcceptThenCut, fake.Gateway, fake.TooMany}

	// step runs one action that may be cut off at a random moment.
	step := func(f func(ctx context.Context)) {
		c, cancel := context.WithTimeout(ctx, time.Duration(500<<rnd.IntN(10))*time.Microsecond)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(killed); !ok {
					panic(r)
				}
			}
		}()
		f(c)
	}
	for range 600 {
		switch rnd.IntN(4) {
		case 0:
			if next < n && rnd.IntN(3) == 0 {
				docs[next] = copyOf(t, next, fmt.Sprintf("Електрична енергія, закупівля %d", next))
				put(next)
				next++
			}
		case 1:
			w.Prozorro.Fail(feedFaults[rnd.IntN(len(feedFaults))])
			step(func(c context.Context) { _, _ = w.Ingest.ReadPage(c) })
		case 2:
			step(func(c context.Context) { _, _ = w.Ingest.FetchOne(c) })
		case 3:
			w.Telegram.Fail(sendFaults[rnd.IntN(len(sendFaults))])
			step(func(c context.Context) { _, _ = w.Sender.Step(c) })
		}
		w.Clock.Add(time.Duration(rnd.IntN(60)) * time.Second)
	}
	for ; next < n; next++ {
		docs[next] = copyOf(t, next, fmt.Sprintf("Електрична енергія, закупівля %d", next))
		put(next)
	}
	// Peace returns. Leases and pauses run out, and everything must settle.
	bot.kill = false
	w.Prozorro.Fail() // leftovers of planned faults may still fire below
	for range 60 {
		_, _ = w.Ingest.ReadPage(ctx)
		_, _ = w.Ingest.FetchOne(ctx)
		w.Clock.Add(3 * time.Minute)
	}
	w.Clock.Add(7 * time.Hour)
	w.Sync()
	for range 80 { // the longest pause after failures is a quarter of an hour
		w.Send()
		if w.Count(`SELECT count(*) FROM notifications WHERE state IN ('pending', 'sending')`) == 0 {
			break
		}
		w.Clock.Add(16 * time.Minute)
	}

	if got := w.Count(`SELECT count(*) FROM tenders`); got != n {
		t.Errorf("stored %d tenders, want %d", got, n)
	}
	arrived := map[string]int{}
	for _, m := range w.Telegram.Messages() {
		_, rest, _ := strings.Cut(m.Text, "закупівля ")
		num, _, _ := strings.Cut(rest, "<")
		arrived[fmt.Sprint(m.Chat, "/", num)]++
	}
	for k, c := range maps.All(arrived) {
		if c > 1 {
			t.Errorf("event %s was delivered %d times", k, c)
		}
	}
	unknown := w.Count(`SELECT count(*) FROM notifications WHERE state = 'unknown'`)
	sent := w.Count(`SELECT count(*) FROM notifications WHERE state = 'sent'`)
	if sent+unknown != 2*n {
		t.Errorf("sent %d + unknown %d, want %d in total: an event vanished", sent, unknown, 2*n)
	}
	if len(arrived) < sent {
		t.Errorf("%d marked as sent, only %d arrived", sent, len(arrived))
	}
	t.Logf("sent %d, unknown %d, really arrived %d; deaths after delivery %d, before a request %d", sent, unknown, len(arrived), bot.deaths, early)
	return bot.deaths, early
}
