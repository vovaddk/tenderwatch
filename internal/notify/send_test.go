package notify_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/board"
	"github.com/vovaddk/tenderwatch/internal/fake"
	"github.com/vovaddk/tenderwatch/internal/harness"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/notify"
	"github.com/vovaddk/tenderwatch/internal/rules"
	"github.com/vovaddk/tenderwatch/internal/users"
)

var ctx = context.Background()

func rule(words ...string) match.Rule { return match.Rule{Words: words} }

// doc makes tender number i with the given title.
func doc(t *testing.T, i int, title string) map[string]any {
	d := harness.Fixture(t, "3ee56165")
	d["id"] = fmt.Sprintf("%032x", i)
	d["tenderID"] = fmt.Sprintf("UA-2026-12-20-%06d-a", i)
	d["title"] = title
	return d
}

func id(i int) string { return fmt.Sprintf("%032x", i) }

func state(w *harness.World) string {
	var s string
	if err := w.DB.QueryRow(ctx, `SELECT coalesce(string_agg(state, ',' ORDER BY id), '') FROM notifications`).Scan(&s); err != nil {
		w.T.Fatal(err)
	}
	return s
}

func texts(w *harness.World) (out []string) {
	for _, m := range w.Telegram.Messages() {
		out = append(out, m.Text)
	}
	return out
}

// found prepares a world with one planned notification.
func found(t *testing.T) *harness.World {
	t.Parallel()
	w := harness.New(t)
	w.Rule("Папір", rule("папір"), w.Channel("Команда", 100))
	w.Prozorro.Put(doc(t, 1, "Папір офісний"), harness.Noon)
	w.Sync()
	return w
}

func step(w *harness.World) {
	w.T.Helper()
	if _, err := w.Sender.Step(ctx); err != nil {
		w.T.Fatal(err)
	}
}

func TestLostAnswerIsNotRepeated(t *testing.T) {
	w := found(t)
	w.Telegram.Fail(fake.AcceptThenCut)
	step(w)
	if state(w) != "unknown" || len(texts(w)) != 1 {
		t.Fatalf("state %s, %d messages", state(w), len(texts(w)))
	}
	w.Clock.Add(time.Hour)
	w.Send()
	if len(texts(w)) != 1 {
		t.Fatal("a message without a confirmation must not be repeated")
	}
	// The next message to the chat mentions the doubt, and only once.
	w.Prozorro.Put(doc(t, 2, "Папір туалетний"), harness.Noon.Add(time.Minute))
	w.Prozorro.Put(doc(t, 3, "Папір газетний"), harness.Noon.Add(2*time.Minute))
	w.Sync()
	w.Send()
	got := texts(w)
	if len(got) != 3 || !strings.Contains(got[1], "не підтвердив попереднє повідомлення: Папір офісний") || strings.Contains(got[2], "не підтвердив") {
		t.Errorf("unexpected messages: %q", got)
	}
}

func TestLostAnswerIsRepeatedWhenAsked(t *testing.T) {
	w := found(t)
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET on_unknown = 'resend'`); err != nil {
		t.Fatal(err)
	}
	w.Telegram.Fail(fake.AcceptThenCut, fake.Gateway, fake.Gateway)
	for range 6 {
		w.Send()
		w.Clock.Add(time.Hour)
	}
	got := texts(w)
	if len(got) != 1 || state(w) != "unknown" {
		t.Fatalf("after three unclear attempts sending must stop: %s, %q", state(w), got)
	}

	w.Prozorro.Put(doc(t, 2, "Папір туалетний"), harness.Noon.Add(time.Minute))
	w.Sync()
	w.Telegram.Fail(fake.AcceptThenCut)
	w.Send()
	w.Clock.Add(time.Hour)
	w.Send()
	got = texts(w)
	if last := got[len(got)-1]; !strings.Contains(last, "Можливий повтор") {
		t.Errorf("a repeat must say so: %q", last)
	}
}

func TestOutcomes(t *testing.T) {
	cases := []struct {
		name  string
		fault fake.Fault
		first string // state after the failed attempt
		later string // state after a quiet hour
	}{
		{"rate limit", fake.TooMany, "pending", "sent"},
		{"their 500", fake.ServerError, "unknown", "unknown"},
		{"gateway page", fake.Gateway, "unknown", "unknown"},
		{"blocked", fake.Forbidden, "failed", "failed"},
		{"bad token", fake.Unauthorized, "pending", "sent"},
		{"refused text", fake.BadRequest, "failed", "failed"},
		{"group moved", fake.Migrated, "pending", "sent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := found(t)
			w.Telegram.Fail(c.fault)
			step(w)
			if got := state(w); got != c.first {
				t.Errorf("at once: %s, want %s", got, c.first)
			}
			w.Clock.Add(time.Hour)
			w.Send()
			if got := state(w); got != c.later {
				t.Errorf("later: %s, want %s", got, c.later)
			}
			switch c.fault {
			case fake.Forbidden:
				if w.Count(`SELECT count(*) FROM channels WHERE NOT enabled AND error LIKE '%blocked%'`) != 1 {
					t.Error("the channel must be switched off with an explanation")
				}
			case fake.Migrated:
				if m := w.Telegram.Messages(); len(m) != 1 || m[0].Chat != -100777 {
					t.Errorf("the message must go to the new group: %+v", m)
				}
			}
		})
	}
}

func TestRateLimitPause(t *testing.T) {
	w := found(t)
	w.Telegram.Fail(fake.TooMany) // asks for 7 seconds
	step(w)
	w.Clock.Add(6 * time.Second)
	step(w)
	if len(texts(w)) != 0 {
		t.Error("sent before the pause named by Telegram ended")
	}
	w.Clock.Add(3 * time.Second)
	step(w)
	if len(texts(w)) != 1 {
		t.Error("not sent after the pause")
	}
}

func TestNoConnectionIsSafeToRepeat(t *testing.T) {
	w := found(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	live := w.Sender.Bot
	w.Sender.Bot = notify.NewBot(dead.URL, "123:secret")
	step(w)
	if state(w) != "pending" {
		t.Fatalf("nothing left our side, so the state must be pending, got %s", state(w))
	}
	if n := w.Count(`SELECT count(*) FROM notifications WHERE error LIKE '%secret%'`); n != 0 {
		t.Error("the bot token leaked into the database")
	}
	w.Sender.Bot = live
	w.Clock.Add(time.Hour)
	w.Send()
	if len(texts(w)) != 1 {
		t.Error("the message was lost")
	}
}

func TestTwoSendersOneMessage(t *testing.T) {
	w := found(t)
	for i := range 12 {
		w.Prozorro.Put(doc(t, i+2, fmt.Sprintf("Папір %d", i)), harness.Noon.Add(time.Duration(i+1)*time.Second))
	}
	w.Sync()
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET next_send_at = '-infinity'`); err != nil {
		t.Fatal(err)
	}
	w.Sender.Pace = 0
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 60 {
				if _, err := w.Sender.Step(ctx); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	w.Send()
	seen := map[string]bool{}
	for _, m := range texts(w) {
		if seen[m] {
			t.Errorf("sent twice: %q", m)
		}
		seen[m] = true
	}
	if len(seen) != 13 {
		t.Errorf("%d different messages, want 13", len(seen))
	}
}

func TestQuietHoursGiveOneSummary(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	ch := w.Channel("Команда", 100)
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET quiet_from = 1320, quiet_to = 480`); err != nil {
		t.Fatal(err)
	}
	w.Rule("Папір", rule("папір"), ch)
	w.Clock.Set(time.Date(2026, 12, 21, 23, 30, 0, 0, w.Kyiv))
	for i := range 3 {
		w.Prozorro.Put(doc(t, i+1, fmt.Sprintf("Папір %d", i+1)), harness.Noon.Add(time.Duration(i)*time.Second))
	}
	w.Sync()
	w.Send()
	if n := len(texts(w)); n != 0 {
		t.Fatalf("%d messages in the quiet hours", n)
	}
	// One of them is taken on the web during the night.
	if _, err := w.Board.Decide(ctx, id(2), "taken", 0, 1, board.Actor{}); err != nil {
		t.Fatal(err)
	}
	w.Clock.Set(time.Date(2026, 12, 22, 8, 0, 0, 0, w.Kyiv))
	w.Send()
	got := texts(w)
	if len(got) != 1 || !strings.Contains(got[0], "Зведення") || !strings.Contains(got[0], "Папір 1") || !strings.Contains(got[0], "Папір 3") || strings.Contains(got[0], "Папір 2") {
		t.Errorf("want one summary of two tenders, got %q", got)
	}
	if s := state(w); s != "bundled,dropped,bundled,sent" {
		t.Errorf("states %s", s)
	}
}

func TestLongDigestIsSplit(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	ch := w.Channel("Команда", 100)
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET mode = 'digest', digest_at = 780`); err != nil { // 13:00
		t.Fatal(err)
	}
	w.Rule("Папір", rule("папір"), ch)
	for i := range 30 {
		w.Prozorro.Put(doc(t, i+1, fmt.Sprintf("Папір №%02d ", i+1)+strings.Repeat("<b>довга & назва</b> ", 20)), harness.Noon.Add(time.Duration(i)*time.Second))
	}
	w.Sync()
	w.Clock.Set(time.Date(2026, 12, 21, 13, 0, 0, 0, w.Kyiv))
	w.Send()
	all := strings.Join(texts(w), "\n")
	for i := range 30 {
		if n := strings.Count(all, fmt.Sprintf("Папір №%02d", i+1)); n != 1 {
			t.Errorf("tender %d is mentioned %d times", i+1, n)
		}
	}
	for _, m := range texts(w) {
		if n := len([]rune(m)); n > 4096 {
			t.Errorf("a part has %d characters", n)
		}
	}
	if !strings.Contains(all, "частина 2 з") {
		t.Error("parts are not numbered")
	}
}

func TestChangesAndReminders(t *testing.T) {
	w := found(t)
	w.Send()
	if _, err := w.Board.Decide(ctx, id(1), "taken", 0, 1, board.Actor{}); err != nil {
		t.Fatal(err)
	}
	remind := func() {
		t.Helper()
		if err := w.Planner.Remind(ctx, w.DB, w.Clock.Now()); err != nil {
			t.Fatal(err)
		}
		w.Send()
	}
	d := doc(t, 1, "Папір офісний")
	d["value"] = map[string]any{"amount": 1234567.8, "currency": "UAH"}
	harness.SetPeriod(d, harness.Noon, harness.Noon.Add(5*24*time.Hour))
	w.Clock.Add(time.Hour)
	w.Prozorro.Put(d, w.Clock.Now())
	w.Sync()
	w.Send()
	got := texts(w)
	if len(got) != 2 || !strings.Contains(got[1], "СКОРОЧЕНО") || !strings.Contains(got[1], "1 234 567,80 грн") {
		t.Fatalf("want one message about the changes, got %q", got)
	}
	remind()
	if len(texts(w)) != 2 {
		t.Fatal("reminded too early")
	}
	w.Clock.Set(harness.Noon.Add(4*24*time.Hour + time.Hour)) // 23 hours left
	remind()
	remind()
	got = texts(w)
	if len(got) != 3 || !strings.Contains(got[2], "До кінця подання: 22\u00a0години") && !strings.Contains(got[2], "До кінця подання: 23\u00a0години") {
		t.Fatalf("want exactly one reminder, got %q", got[2:])
	}
	// A longer deadline brings a new set of reminders.
	harness.SetPeriod(d, harness.Noon, harness.Noon.Add(9*24*time.Hour))
	w.Prozorro.Put(d, w.Clock.Now())
	w.Sync()
	w.Send()
	w.Clock.Set(harness.Noon.Add(8*24*time.Hour + time.Hour))
	remind()
	if got = texts(w); len(got) != 5 || !strings.Contains(got[4], "До кінця подання") {
		t.Errorf("no reminder for the new deadline: %q", got[3:])
	}
	// Cancellation is announced; reminders stop.
	d["status"] = "cancelled"
	d["cancellations"] = []any{map[string]any{"id": "c1", "status": "active", "reason": "Відсутність потреби"}}
	w.Prozorro.Put(d, w.Clock.Now())
	w.Sync()
	w.Send()
	w.Clock.Set(harness.Noon.Add(8*24*time.Hour + 22*time.Hour))
	remind()
	if got = texts(w); len(got) != 6 || !strings.Contains(got[5], "скасовано. Причина: Відсутність потреби") {
		t.Errorf("unexpected end: %q", got[5:])
	}
}

func TestButtonsAndLinking(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	var user, ch int64
	if err := w.DB.QueryRow(ctx, `INSERT INTO users (login, name, pass_hash) VALUES ('olha', 'Ольга', 'x') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	code, hash := notify.NewLinkCode()
	if err := w.DB.QueryRow(ctx, `INSERT INTO channels (name, owner_id, link_hash, link_until, quiet_from, quiet_to) VALUES ('Ольга', $1, $2, $3, 0, 0) RETURNING id`,
		user, hash, w.Clock.Now().Add(time.Hour)).Scan(&ch); err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if err := w.Poller.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	w.Telegram.Write(1, 55, "/start WRONG")
	w.Telegram.Write(2, 55, "/start "+code)
	w.Telegram.Write(3, 66, "/start "+code) // the code works once
	poll()
	if w.Count(`SELECT count(*) FROM channels WHERE chat_id = 55`) != 1 {
		t.Fatal("the chat was not linked")
	}
	w.Rule("Папір", rule("папір"), ch)
	w.Prozorro.Put(doc(t, 1, "Папір офісний"), harness.Noon)
	w.Prozorro.Put(doc(t, 2, "Папір для друку"), harness.Noon)
	w.Sync()
	w.Send()
	w.Telegram.Press(4, 77, "take:"+id(1)) // a strange chat
	w.Telegram.Press(5, 55, "take:"+id(1))
	w.Telegram.Press(5, 55, "take:"+id(1)) // Telegram delivered the update twice
	w.Telegram.Press(6, 55, "skip:"+id(1)) // too late
	w.Telegram.Press(7, 55, "skip:"+id(2))
	w.Telegram.Press(8, 55, "drop table:"+id(2))
	poll()
	e, err := w.Board.Get(ctx, id(1))
	if err != nil || e.State != "taken" || e.Name != "Ольга" {
		t.Errorf("entry %+v, %v", e, err)
	}
	if e, _ := w.Board.Get(ctx, id(2)); e.State != "dismissed" {
		t.Errorf("entry %+v", e)
	}
	want := []string{"Цей чат не привʼязано до tenderwatch", "Взято в роботу", "Уже в роботі: Ольга", "Позначено як нецікаве", "Цей чат не привʼязано до tenderwatch"}
	got := w.Telegram.Answers()
	var kept []string
	for _, a := range got {
		if a != "" {
			kept = append(kept, a)
		}
	}
	if strings.Join(kept, "|") != strings.Join(want, "|") {
		t.Errorf("answers %q, want %q", kept, want)
	}
}

func TestHostileTextInMessage(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	w.Rule("Папір", rule("папір"), w.Channel("Команда", 100))
	w.Prozorro.Put(doc(t, 1, `Папір <a href="https://evil.example">клік</a> & evil.example/x http://1.2.3.4 @spam_bot /start`+"\u202e"), harness.Noon)
	w.Sync()
	w.Send()
	m := texts(w)[0]
	for _, bad := range []string{`<a href="https://evil`, "evil.example", "http://", "@spam", " /start", "\u202e"} {
		if strings.Contains(m, bad) {
			t.Errorf("message contains %q:\n%s", bad, m)
		}
	}
	if !strings.Contains(m, "&lt;a href=&quot;") || !strings.Contains(m, " &amp; ") {
		t.Errorf("text is not escaped:\n%s", m)
	}
}

type killed struct{}

// dyingBot delivers the message and then the process "dies" before it could
// write the answer down.
type dyingBot struct{ bot *notify.Bot }

func (b dyingBot) Send(ctx context.Context, m notify.Message) notify.Result {
	b.bot.Send(ctx, m)
	panic(killed{})
}

func dieAfterDelivery(t *testing.T, w *harness.World) {
	t.Helper()
	defer func() {
		if _, ok := recover().(killed); !ok {
			t.Fatal("the process survived")
		}
	}()
	live := w.Sender.Bot
	w.Sender.Bot = dyingBot{w.Bot}
	defer func() { w.Sender.Bot = live }()
	_, _ = w.Sender.Step(ctx)
}

func TestDeathAfterDeliveryIsNotRepeated(t *testing.T) {
	w := found(t)
	dieAfterDelivery(t, w)
	step(w)
	if state(w) != "sending" {
		t.Fatalf("a live attempt was given up too early: %s", state(w))
	}
	w.Clock.Add(time.Minute)
	for range 3 {
		w.Send()
		w.Clock.Add(time.Hour)
	}
	if state(w) != "unknown" || len(texts(w)) != 1 {
		t.Errorf("state %s, %d messages: want unknown and one message", state(w), len(texts(w)))
	}
}

func TestDeathAfterDeliveryIsRepeatedWhenAsked(t *testing.T) {
	w := found(t)
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET on_unknown = 'resend'`); err != nil {
		t.Fatal(err)
	}
	dieAfterDelivery(t, w)
	w.Clock.Add(time.Minute)
	w.Send()
	if got := texts(w); state(w) != "sent" || len(got) != 2 || !strings.Contains(got[1], "Можливий повтор") {
		t.Errorf("state %s, %q: want one repeat that says so", state(w), got)
	}
}

// Stopping the program must not cut off a request that has begun.
func TestStopDuringSendingWaitsForTheAnswer(t *testing.T) {
	w := found(t)
	stopping, stop := context.WithCancel(ctx)
	w.Sender.BeforeSend = stop
	if _, err := w.Sender.Step(stopping); err != nil {
		t.Fatal(err)
	}
	if state(w) != "sent" || len(texts(w)) != 1 {
		t.Errorf("state %s, %d messages", state(w), len(texts(w)))
	}
}

// Whatever happens to the rule, people keep hearing about a tender in work.
func TestTakenTenderOutlivesItsRule(t *testing.T) {
	for name, change := range map[string]func(w *harness.World, r rules.Rule) error{
		"renamed": func(w *harness.World, r rules.Rule) error {
			r.Name = "Інша назва"
			_, n, err := w.Rules.Save(ctx, r, 0)
			if n != 2 {
				w.T.Errorf("%d tenders after a new name, want 2", n)
			}
			return err
		},
		"other words": func(w *harness.World, r rules.Rule) error {
			r.Spec = rule("цемент")
			_, _, err := w.Rules.Save(ctx, r, 0)
			return err
		},
		"paused": func(w *harness.World, r rules.Rule) error {
			r.Active = false
			_, _, err := w.Rules.Save(ctx, r, 0)
			return err
		},
		"deleted": func(w *harness.World, r rules.Rule) error { return w.Rules.Delete(ctx, r.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			w := found(t)
			w.Prozorro.Put(doc(t, 2, "Папір газетний"), harness.Noon)
			w.Sync()
			w.Send()
			if _, err := w.Board.Decide(ctx, id(1), "taken", 0, 1, board.Actor{}); err != nil {
				t.Fatal(err)
			}
			list, err := w.Rules.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := change(w, list[0]); err != nil {
				t.Fatal(err)
			}
			undecided := map[bool]int{true: 1, false: 0}[name == "renamed"]
			if n := w.Count(`SELECT count(*) FROM board WHERE state = 'new'`); n != undecided {
				t.Errorf("%d undecided tenders on the board, want %d", n, undecided)
			}
			if list, _ := w.Rules.List(ctx); name == "deleted" && len(list) != 0 {
				t.Error("the deleted rule is still listed")
			}
			before := len(texts(w))
			d := doc(t, 1, "Папір офісний")
			harness.SetPeriod(d, harness.Noon, harness.Noon.Add(5*24*time.Hour))
			w.Clock.Add(time.Hour)
			w.Prozorro.Put(d, w.Clock.Now())
			w.Sync()
			w.Send()
			w.Clock.Set(harness.Noon.Add(4*24*time.Hour + time.Hour))
			if err := w.Planner.Remind(ctx, w.DB, w.Clock.Now()); err != nil {
				t.Fatal(err)
			}
			w.Send()
			got := texts(w)[before:]
			if len(got) != 2 || !strings.Contains(got[0], "СКОРОЧЕНО") || !strings.Contains(got[1], "До кінця подання") {
				t.Errorf("want the change and the reminder, got %q", got)
			}
		})
	}
}

// The buyer moves the deadline and at once renames everything to long emoji
// strings. The deadline must arrive, not be refused for its length.
func TestLongChangeFitsIntoAMessage(t *testing.T) {
	w := found(t)
	w.Send()
	if _, err := w.Board.Decide(ctx, id(1), "taken", 0, 1, board.Actor{}); err != nil {
		t.Fatal(err)
	}
	fill := func(letter string) map[string]any {
		d := doc(t, 1, "Папір "+strings.Repeat(letter, 400))
		item := d["items"].([]any)[0].(map[string]any)
		var items []any
		for i := range 12 {
			it := maps.Clone(item)
			it["id"], it["description"] = fmt.Sprint("i", i), strings.Repeat(letter, 900)
			items = append(items, it)
		}
		d["items"] = items
		return d
	}
	w.Clock.Add(time.Minute)
	w.Prozorro.Put(fill("🧻"), w.Clock.Now())
	w.Sync()
	w.Clock.Add(time.Minute)
	d := fill("📎")
	harness.SetPeriod(d, harness.Noon, harness.Noon.Add(5*24*time.Hour))
	w.Prozorro.Put(d, w.Clock.Now())
	w.Sync()
	w.Send()
	got := texts(w)
	if last := got[len(got)-1]; len(got) != 3 || !strings.Contains(last, "СКОРОЧЕНО") || !strings.Contains(last, "і ще") {
		t.Errorf("states %s, %d messages, the last: %.300q", state(w), len(got), last)
	}
}

func TestStrangeUpdatesDoNotBlockTheBot(t *testing.T) {
	t.Parallel()
	w := harness.New(t)
	code, hash := notify.NewLinkCode()
	if _, err := w.DB.Exec(ctx, `INSERT INTO channels (name, link_hash, link_until) VALUES ('Ольга', $1, $2)`, hash, w.Clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.Telegram.Press(1, 55, "take:\x00")
	w.Telegram.Press(2, 55, "take:"+strings.Repeat("я", 32))
	w.Telegram.Write(3, 55, "/start \x00")
	w.Telegram.Write(4, 55, "/start "+code)
	if err := w.Poller.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if w.Count(`SELECT count(*) FROM channels WHERE chat_id = 55`) != 1 {
		t.Error("the chat was not linked")
	}
	// After a week of silence the numbers may start lower.
	if n := w.Count(`SELECT next_update FROM telegram_state`); n != 5 {
		t.Errorf("the position is %d", n)
	}
	if err := w.Poller.Step(ctx); err != nil { // confirms the last one
		t.Fatal(err)
	}
	w.Clock.Add(7 * 24 * time.Hour)
	w.Telegram.Write(2, 55, "hello")
	if err := w.Poller.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if n := w.Count(`SELECT next_update FROM telegram_state`); n != 3 {
		t.Errorf("the position is %d", n)
	}
}

func TestOneMessageOnItsWayPerChat(t *testing.T) {
	w := found(t)
	for i := range 40 {
		w.Prozorro.Put(doc(t, i+2, fmt.Sprintf("Папір %d", i)), harness.Noon.Add(time.Duration(i+1)*time.Second))
	}
	w.Sync()
	w.Sender.Pace = 0
	w.Sender.BeforeSend = func() {
		if n := w.Count(`SELECT count(*) FROM notifications WHERE state = 'sending'`); n > 1 {
			t.Errorf("%d messages are on their way at once", n)
		}
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 40 {
				if _, err := w.Sender.Step(ctx); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

func TestDeletedPersonsChatFallsSilent(t *testing.T) {
	w := found(t)
	people := &users.Service{DB: w.DB, Now: w.Clock.Now}
	owner, err := people.Create(ctx, "olha", "Ольга", "long enough", "uk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET owner_id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if err := people.Delete(ctx, "olha"); err != nil {
		t.Fatal(err)
	}
	w.Send()
	w.Telegram.Press(5, 100, "take:"+id(1))
	if err := w.Poller.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if e, err := w.Board.Get(ctx, id(1)); err != nil || e.State != "new" || len(texts(w)) != 0 {
		t.Errorf("the chat got %d messages and moved the tender to %q (%v)", len(texts(w)), e.State, err)
	}
}

// The channel changes hands while a message is on its way. The late answer is
// about the old chat and must not touch the new one, or bring the old one back.
func TestLateAnswerDoesNotTouchANewChat(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault fake.Fault
		chat  string
	}{
		{"group moved, channel cut off", fake.Migrated, "NULL"},
		{"group moved, channel linked elsewhere", fake.Migrated, "200"},
		{"old chat blocked the bot, channel linked elsewhere", fake.Forbidden, "200"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := found(t)
			w.Telegram.Fail(c.fault)
			w.Sender.BeforeSend = func() {
				if _, err := w.DB.Exec(ctx, `UPDATE channels SET chat_id = `+c.chat); err != nil {
					t.Error(err)
				}
			}
			step(w)
			if w.Count(`SELECT count(*) FROM channels WHERE enabled AND error IS NULL AND chat_id IS NOT DISTINCT FROM `+c.chat) != 1 {
				t.Error("the answer about the old chat changed the channel")
			}
		})
	}
}

func TestSwitchedOffChannelDoesNotDecide(t *testing.T) {
	w := found(t)
	w.Send()
	if _, err := w.DB.Exec(ctx, `UPDATE channels SET enabled = false`); err != nil {
		t.Fatal(err)
	}
	w.Telegram.Press(5, 100, "take:"+id(1))
	if err := w.Poller.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if e, err := w.Board.Get(ctx, id(1)); err != nil || e.State != "new" {
		t.Errorf("the tender moved to %q (%v)", e.State, err)
	}
}

// Somebody presses "take" in the middle of a rule's removal. Whichever comes
// first, a taken tender must keep its link to the rule: alerts travel by it.
func TestTakenWhileItsRuleIsDeleted(t *testing.T) {
	w := found(t)
	w.Prozorro.Put(doc(t, 2, "Папір газетний"), harness.Noon)
	w.Sync()
	w.Send()
	list, err := w.Rules.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := w.DB.Begin(ctx) // stops the removal between its first steps
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(ctx) }()
	if _, err := gate.Exec(ctx, `SELECT FROM matches WHERE tender_id = $1 FOR UPDATE`, id(1)); err != nil {
		t.Fatal(err)
	}
	waiting := func() {
		t.Helper()
		for range 500 {
			var now int
			if err := w.DB.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&now); err != nil {
				t.Fatal(err)
			}
			if now > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the removal never waited")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := w.Rules.Delete(ctx, list[0].ID); err != nil {
			t.Error(err)
		}
	})
	waiting()
	pressed := make(chan error, 1)
	wg.Go(func() {
		_, err := w.Board.Decide(ctx, id(2), "taken", 0, 1, board.Actor{})
		pressed <- err
	})
	select {
	case <-pressed:
		t.Error("the decision did not wait for the removal")
	case <-time.After(300 * time.Millisecond):
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if n := w.Count(`SELECT count(*) FROM board b WHERE state = 'taken' AND NOT EXISTS (SELECT FROM matches m WHERE m.tender_id = b.tender_id)`); n != 0 {
		t.Errorf("%d taken tenders lost their rule", n)
	}
}
