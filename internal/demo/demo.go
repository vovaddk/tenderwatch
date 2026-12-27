// Package demo runs the real service against pretend servers with invented
// tenders. Nothing leaves the computer.
package demo

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vovaddk/tenderwatch/internal/app"
	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/fake"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/store"
)

// schema holds the demo's tables. It is deleted at every start, so the demo can
// share a database with a real installation without touching it.
const schema = "tenderwatch_demo"

const chatID = 1001

func Run(ctx context.Context, log *slog.Logger, databaseURL, listen, chatListen string) error {
	if databaseURL == "" {
		return errors.New("DATABASE_URL is not set; the demo needs a PostgreSQL database too")
	}
	if err := fresh(ctx, databaseURL); err != nil {
		return err
	}
	db, err := store.Open(ctx, databaseURL, schema)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := store.Migrate(ctx, db); err != nil {
		return err
	}

	api, tg := fake.NewProzorro(), &fake.Telegram{}
	apiURL, closeAPI, err := listenAndServe("127.0.0.1:0", api)
	if err != nil {
		return err
	}
	defer closeAPI()
	tgURL, closeTG, err := listenAndServe("127.0.0.1:0", tg)
	if err != nil {
		return err
	}
	defer closeTG()
	chatURL, closeChat, err := listenAndServe(chatListen, chatPage(tg))
	if err != nil {
		return err
	}
	defer closeChat()

	raw := make([]byte, 10)
	_, _ = rand.Read(raw)
	password := strings.ToLower(base32.StdEncoding.EncodeToString(raw))
	cfg := app.Config{
		Listen: listen, PublicURL: "http://" + strings.Replace(listen, "127.0.0.1", "localhost", 1), Token: "1:demo",
		Backfill: 14 * day, Keep: 180 * day, ProzorroURL: apiURL + "/api/2.5", TelegramURL: tgURL, Interval: 5 * time.Millisecond, Poll: 2 * time.Second,
		DemoText: "Demo · login: demo · password: " + password,
	}
	a, err := app.New(cfg, db, log)
	if err != nil {
		return err
	}
	me, err := a.Users.Create(ctx, "demo", "Олена Вигадана", password, "uk")
	if err != nil {
		return err
	}
	other, err := a.Users.Create(ctx, "colleague", "Тарас Неіснуючий", password, "en")
	if err != nil {
		return err
	}

	start := time.Now()
	docs := make([]map[string]any, len(samples))
	for i, s := range samples {
		docs[i] = s.doc(i+1, start)
		api.Put(docs[i], start.Add(-time.Duration(len(samples)-i)*7*hour))
	}
	go func() {
		if err := play(ctx, a, api, tg, docs, start, me, other); err != nil && ctx.Err() == nil {
			log.Error("demo", "error", err)
		}
	}()
	fmt.Printf("\n  Board:         %s   login demo, password %s\n  Pretend chat:  %s\n\n", cfg.PublicURL, password, strings.Replace(chatURL, "127.0.0.1", "localhost", 1))
	return a.Run(ctx)
}

func fresh(ctx context.Context, url string) error {
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer c.Close(ctx)
	_, err = c.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema)
	return err
}

func listenAndServe(addr string, h http.Handler) (url string, stop func(), err error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug)}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// play is the story of the demo: a team that already works with the board, and
// a few events that arrive while somebody is looking.
func play(ctx context.Context, a *app.App, api *fake.Prozorro, tg *fake.Telegram, docs []map[string]any, start time.Time, me, other int64) error {
	for {
		var n int
		if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM tenders`).Scan(&n); err != nil {
			return err
		}
		if n == len(samples) {
			break
		}
		if !pause(ctx, 100*time.Millisecond) {
			return nil
		}
	}
	var channel int64
	if err := a.DB.QueryRow(ctx, `INSERT INTO channels (name, chat_id, quiet_from, quiet_to, follow) VALUES ('Відділ продажу', $1, 0, 0, 'all') RETURNING id`, chatID).Scan(&channel); err != nil {
		return err
	}
	for _, r := range []rules.Rule{
		{Name: "Компʼютери та сервери", Spec: match.Rule{Words: []string{"ноутбук", "сервер", "монітор", "=UPS"}, Codes: []string{"30210000-4"}}},
		{Name: "Папір і канцелярія", Spec: match.Rule{Words: []string{"офісний папір", "папір А4", "канцелярський"}, Codes: []string{"30190000-7"}, Minus: []string{"туалетний"}}},
		{Name: "Друк", Spec: match.Rule{Words: []string{"картридж", "багатофункціональний пристрій"}}},
	} {
		r.Active, r.Channels = true, []int64{channel}
		if _, _, err := a.Rules.Save(ctx, r, me); err != nil {
			return err
		}
	}
	id := func(n int) string { return docs[n]["id"].(string) }
	decide := func(n int, state string, who int64, by int64) error {
		_, err := a.Board.Decide(ctx, id(n), state, who, 1, board.Actor{User: by})
		return err
	}
	if err := errors.Join(
		decide(1, "taken", me, me), decide(4, "taken", other, me), decide(6, "taken", me, me), decide(3, "dismissed", 0, other),
		a.Board.Note(ctx, id(1), "Постачальник підтвердив ціну на картриджі. Чекаю на лист про гарантію.", board.Actor{User: me}),
		a.Board.Note(ctx, id(4), "Потрібен авторизаційний лист від виробника, запит надіслано.", board.Actor{User: other}),
	); err != nil {
		return err
	}

	// A buyer edits a tender the team has taken: first a detail, then the terms.
	d := docs[4]
	d["description"] = d["description"].(string) + "\nОбладнання має бути новим."
	api.Put(d, time.Now())
	if !pause(ctx, 6*time.Second) {
		return nil
	}
	period := d["tenderPeriod"].(map[string]any)
	if end, err := time.Parse(time.RFC3339, period["endDate"].(string)); err == nil {
		period["endDate"] = end.Add(3 * day).Format(time.RFC3339)
	}
	d["value"].(map[string]any)["amount"] = 3_620_000.0
	d["documents"] = append(d["documents"].([]any), map[string]any{"id": fmt.Sprintf("%032x", 77), "title": "Зміни до документації.pdf", "documentType": "biddingDocuments",
		"dateModified": time.Now().Format(time.RFC3339), "url": "https://public-docs.prozorro.gov.ua/get/demo-changes"})
	api.Put(d, time.Now())
	if !pause(ctx, 8*time.Second) {
		return nil
	}
	for i, s := range later {
		if i == 1 {
			tg.Fail(fake.AcceptThenCut) // shows what happens when Telegram's answer is lost
		}
		api.Put(s.doc(100+i, start), time.Now())
		if !pause(ctx, 12*time.Second) {
			return nil
		}
	}
	return nil
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
