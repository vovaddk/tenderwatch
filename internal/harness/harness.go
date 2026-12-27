// Package harness wires the whole service to fake servers and a movable clock.
// Only tests import it.
package harness

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/fake"
	"github.com/vovaddk/tenderwatch/internal/ingest"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/testdb"
)

// Clock is a clock that moves only when told to.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *Clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *Clock) Set(t time.Time)     { c.mu.Lock(); defer c.mu.Unlock(); c.t = t }
func (c *Clock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

type World struct {
	T        testing.TB
	DB       *pgxpool.Pool
	Clock    *Clock
	Kyiv     *time.Location
	Prozorro *fake.Prozorro
	Telegram *fake.Telegram
	Bot      *notify.Bot
	Rules    *rules.Service
	Ingest   *ingest.Service
	Sender   *notify.Sender
	Poller   *notify.Poller
	Planner  *notify.Planner
	Board    *board.Service
}

// Noon is when every test world begins: a working day, outside quiet hours.
var Noon = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) // 12:00 in Kyiv

func New(t testing.TB) *World {
	t.Helper()
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	w := &World{T: t, DB: testdb.New(t), Clock: &Clock{t: Noon}, Kyiv: kyiv, Prozorro: fake.NewProzorro(), Telegram: &fake.Telegram{}}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ps := httptest.NewUnstartedServer(w.Prozorro)
	ps.Config.ErrorLog = slog.NewLogLogger(quiet.Handler(), slog.LevelDebug)
	ps.Start()
	ts := httptest.NewUnstartedServer(w.Telegram)
	ts.Config.ErrorLog = ps.Config.ErrorLog
	ts.Start()
	t.Cleanup(ps.Close)
	t.Cleanup(ts.Close)

	tok := match.NewTokenizer(morph.MustUkrainian())
	w.Planner = &notify.Planner{Loc: kyiv}
	w.Rules = &rules.Service{DB: w.DB, Tok: tok, Now: w.Clock.Now}
	w.Board = &board.Service{DB: w.DB, Now: w.Clock.Now}
	w.Ingest = &ingest.Service{
		DB: w.DB, Tok: tok, Rules: w.Rules, Planner: w.Planner, Now: w.Clock.Now, Log: quiet,
		API:      prozorro.New(prozorro.Options{BaseURL: ps.URL + "/api/2.5", Interval: time.Microsecond, Backoff: time.Millisecond, Timeout: 2 * time.Second}),
		Backfill: 7 * 24 * time.Hour, PageSize: 100, Poll: time.Millisecond,
	}
	w.Bot = notify.NewBot(ts.URL, "123:secret")
	w.Sender = &notify.Sender{DB: w.DB, Bot: w.Bot, Loc: kyiv, Now: w.Clock.Now, Log: quiet, Pace: time.Second, Timeout: 2 * time.Second, Board: "https://board.example"}
	w.Poller = &notify.Poller{DB: w.DB, Bot: w.Bot, Now: w.Clock.Now, Log: quiet}
	return w
}

// Fixture loads a saved real answer of the API by the start of its id and moves
// its dates so that offers are accepted for the next ten days.
func Fixture(t testing.TB, prefix string) map[string]any {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../testdata/prozorro", prefix+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Data map[string]any }
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	SetPeriod(env.Data, Noon.Add(-24*time.Hour), Noon.Add(10*24*time.Hour))
	return env.Data
}

func SetPeriod(doc map[string]any, start, end time.Time) {
	doc["tenderPeriod"] = map[string]any{"startDate": start.Format(time.RFC3339), "endDate": end.Format(time.RFC3339)}
}

// Channel creates a linked chat without quiet hours.
func (w *World) Channel(name string, chat int64) int64 {
	w.T.Helper()
	var id int64
	err := w.DB.QueryRow(context.Background(), `INSERT INTO channels (name, chat_id, quiet_from, quiet_to) VALUES ($1, $2, 0, 0) RETURNING id`, name, chat).Scan(&id)
	if err != nil {
		w.T.Fatal(err)
	}
	return id
}

func (w *World) Rule(name string, spec match.Rule, channels ...int64) int64 {
	w.T.Helper()
	id, _, err := w.Rules.Save(context.Background(), rules.Rule{Name: name, Spec: spec, Active: true, Channels: channels}, 0)
	if err != nil {
		w.T.Fatal(err)
	}
	return id
}

// Sync reads the whole feed and downloads the whole queue.
func (w *World) Sync() {
	w.T.Helper()
	ctx := context.Background()
	for {
		n, err := w.Ingest.ReadPage(ctx)
		if err != nil {
			w.T.Fatalf("ReadPage: %v", err)
		}
		if n == 0 {
			break
		}
	}
	for {
		more, err := w.Ingest.FetchOne(ctx)
		if err != nil {
			w.T.Fatalf("FetchOne: %v", err)
		}
		if !more {
			return
		}
	}
}

// Send delivers everything due, moving the clock past the pauses.
func (w *World) Send() {
	w.T.Helper()
	idle := 0
	for i := 0; idle < 2; i++ {
		if i > 500 {
			w.T.Fatal("sending does not end")
		}
		did, err := w.Sender.Step(context.Background())
		if err != nil {
			w.T.Fatalf("Step: %v", err)
		}
		if did {
			idle = 0
		} else {
			idle++
			w.Clock.Add(2 * time.Second)
		}
	}
}

// Count runs a counting query.
func (w *World) Count(sql string, args ...any) int {
	w.T.Helper()
	var n int
	if err := w.DB.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.T.Fatalf("%s: %v", sql, err)
	}
	return n
}
