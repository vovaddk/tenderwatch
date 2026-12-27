// Package app puts the parts of the service together and runs them.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // the zone is known even where the system has no list

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/ingest"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/morph"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/prozorro"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/users"
	"github.com/vovaddk/tenderwatch/internal/web"
)

// Config comes from the environment, see Load.
type Config struct {
	DatabaseURL string
	Listen      string
	PublicURL   string
	Token       string // Telegram; without it nothing is sent
	BehindProxy bool   // the visitor's address comes from X-Forwarded-For
	Backfill    time.Duration
	Keep        time.Duration

	// The rest is only changed by the demo.
	ProzorroURL string
	TelegramURL string
	Interval    time.Duration
	Poll        time.Duration
	DemoText    string
}

// Load reads the settings and explains what is wrong with them.
func Load(env func(string) string) (Config, error) {
	c := Config{
		DatabaseURL: env("DATABASE_URL"), Listen: env("LISTEN"), PublicURL: strings.TrimRight(env("PUBLIC_URL"), "/"), Token: strings.TrimSpace(env("TELEGRAM_TOKEN")),
		ProzorroURL: env("PROZORRO_URL"), TelegramURL: env("TELEGRAM_URL"), Poll: time.Minute,
	}
	if c.DatabaseURL == "" {
		return c, errors.New("DATABASE_URL is not set; example: postgres://user:password@localhost:5432/tenderwatch")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.PublicURL == "" {
		c.PublicURL = "http://" + strings.Replace(c.Listen, "127.0.0.1", "localhost", 1)
	}
	if u, err := url.Parse(c.PublicURL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return c, fmt.Errorf("PUBLIC_URL must look like https://tenders.example, without a path; got %q", c.PublicURL)
	}
	switch v := env("BEHIND_PROXY"); v {
	case "":
		// Guessing wrong here either lets visitors forge their address or makes
		// them all share one limit of login attempts.
		if strings.HasPrefix(c.PublicURL, "https://") {
			return c, errors.New("PUBLIC_URL is https, so say whether a proxy that sets X-Forwarded-For stands in front: BEHIND_PROXY=1 or BEHIND_PROXY=0")
		}
	case "0":
	case "1":
		c.BehindProxy = true
	default:
		return c, fmt.Errorf("BEHIND_PROXY must be 1 or 0; got %q", v)
	}
	days := func(name string, standard, least, most int) (time.Duration, error) {
		v := env(name)
		if v == "" {
			v = strconv.Itoa(standard)
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < least || n > most {
			return 0, fmt.Errorf("%s must be a number of days from %d to %d; got %q", name, least, most, v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	var err1, err2 error
	c.Backfill, err1 = days("BACKFILL_DAYS", 7, 1, 60)
	c.Keep, err2 = days("KEEP_DAYS", 180, 30, 3650)
	return c, errors.Join(err1, err2)
}

// App is the assembled service.
type App struct {
	Config  Config
	DB      *pgxpool.Pool
	Log     *slog.Logger
	Users   *users.Service
	Rules   *rules.Service
	Board   *board.Service
	Ingest  *ingest.Service
	Planner *notify.Planner
	Bot     *notify.Bot
	Web     http.Handler

	botName atomic.Pointer[string]
}

func New(c Config, db *pgxpool.Pool, log *slog.Logger) (*App, error) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		return nil, err
	}
	dict, err := morph.Ukrainian()
	if err != nil {
		return nil, err
	}
	tok := match.NewTokenizer(dict)
	a := &App{Config: c, DB: db, Log: log}
	a.Users = &users.Service{DB: db, Now: time.Now}
	a.Rules = &rules.Service{DB: db, Tok: tok, Now: time.Now}
	a.Board = &board.Service{DB: db, Now: time.Now}
	a.Planner = &notify.Planner{Loc: kyiv}
	a.Ingest = &ingest.Service{
		DB: db, Tok: tok, Rules: a.Rules, Planner: a.Planner, Now: time.Now, Log: log,
		API:      prozorro.New(prozorro.Options{BaseURL: c.ProzorroURL, Interval: c.Interval}),
		Backfill: c.Backfill, PageSize: 1000, Poll: c.Poll,
	}
	if c.Token != "" {
		a.Bot = notify.NewBot(c.TelegramURL, c.Token)
	}
	site, err := web.New(web.Options{
		DB: db, Users: a.Users, Rules: a.Rules, Board: a.Board, Tok: tok, Loc: kyiv, Now: time.Now, Log: log, PublicURL: c.PublicURL, Demo: c.DemoText, BehindProxy: c.BehindProxy,
		BotName: func() string {
			if p := a.botName.Load(); p != nil {
				return *p
			}
			return ""
		},
	})
	if err != nil {
		return nil, err
	}
	a.Web, err = site.Handler()
	return a, err
}

// Run works until the context ends, then finishes what is under way.
func (a *App) Run(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", a.Config.Listen)
	if err != nil {
		return err
	}
	// A failure of the web server has to stop the rest too.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	if n, err := a.Ingest.Reindex(ctx); err != nil {
		_ = ln.Close()
		return fmt.Errorf("reindex: %w", err)
	} else if n > 0 {
		a.Log.Info("word index renewed", "tenders", n)
	}

	var wg sync.WaitGroup
	wg.Go(func() { a.Ingest.RunFeed(ctx) })
	wg.Go(func() { a.Ingest.RunFetch(ctx) })
	wg.Go(func() { a.every(ctx, time.Hour, a.upkeep) })
	if a.Bot != nil {
		sender := &notify.Sender{DB: a.DB, Bot: a.Bot, Loc: a.Planner.Loc, Now: time.Now, Log: a.Log, Board: a.Config.PublicURL, Pace: 1100 * time.Millisecond, Timeout: 20 * time.Second}
		poller := &notify.Poller{DB: a.DB, Bot: a.Bot, Now: time.Now, Log: a.Log, Wait: 25 * time.Second}
		wg.Go(func() { sender.Run(ctx) })
		wg.Go(func() { poller.Run(ctx) })
		wg.Go(func() { a.learnBotName(ctx) })
		wg.Go(func() {
			a.every(ctx, time.Minute, func(ctx context.Context) error { return a.Planner.Remind(ctx, a.DB, time.Now()) })
		})
	} else {
		a.Log.Warn("TELEGRAM_TOKEN is not set: the board works, alerts are not sent")
	}

	srv := &http.Server{Handler: a.Web, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: time.Minute, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(a.Log.Handler(), slog.LevelDebug)}
	wg.Go(func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			stop(err)
		}
	})
	a.Log.Info("ready", "address", a.Config.PublicURL)
	<-ctx.Done()
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(closing)
	wg.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (a *App) upkeep(ctx context.Context) error {
	n, err := a.Ingest.Prune(ctx, a.Config.Keep)
	if n > 0 {
		a.Log.Info("old tenders deleted", "tenders", n)
	}
	return errors.Join(err, a.Users.Prune(ctx))
}

func (a *App) every(ctx context.Context, pause time.Duration, do func(context.Context) error) {
	for {
		if err := do(ctx); err != nil && ctx.Err() == nil {
			a.Log.Error("periodic work", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

func (a *App) learnBotName(ctx context.Context) {
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, 20*time.Second)
		name, err := a.Bot.Username(call)
		cancel()
		if err == nil {
			a.botName.Store(&name)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
}
