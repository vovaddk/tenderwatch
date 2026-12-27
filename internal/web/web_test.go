package web_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vovaddk/tenderwatch/internal/harness"
	"github.com/vovaddk/tenderwatch/internal/match"
	"github.com/vovaddk/tenderwatch/internal/users"
	"github.com/vovaddk/tenderwatch/internal/web"
)

const password = "correct horse battery"

type site struct {
	*harness.World
	users *users.Service
	url   string
}

func open(t *testing.T, change ...func(*web.Options)) *site {
	t.Helper()
	t.Parallel()
	w := harness.New(t)
	s := &site{World: w, users: &users.Service{DB: w.DB, Now: w.Clock.Now}}
	o := web.Options{DB: w.DB, Users: s.users, Rules: w.Rules, Board: w.Board, Tok: w.Rules.Tok, Loc: w.Kyiv, Now: w.Clock.Now,
		Log: slog.New(slog.DiscardHandler), PublicURL: "http://board.example", BotName: func() string { return "some_bot" }}
	for _, f := range change {
		f(&o)
	}
	srv, err := web.New(o)
	if err != nil {
		t.Fatal(err)
	}
	h, err := srv.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	s.url = ts.URL
	return s
}

func (s *site) user(login, name string) int64 {
	s.T.Helper()
	id, err := s.users.Create(context.Background(), login, name, password, "uk")
	if err != nil {
		s.T.Fatal(err)
	}
	return id
}

// browser keeps cookies and does not follow redirects, so tests see them.
type browser struct {
	s *site
	c *http.Client
}

type answer struct {
	status int
	to     string
	body   string
	header http.Header
}

func (s *site) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{s, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s *site) signedIn(login string) *browser {
	s.T.Helper()
	b := s.browser()
	if a := b.post("/login", "login", login, "password", password); a.status != 303 {
		s.T.Fatalf("login of %s: %d", login, a.status)
	}
	return b
}

func (b *browser) do(r *http.Request) answer {
	b.s.T.Helper()
	res, err := b.c.Do(r)
	if err != nil {
		b.s.T.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		b.s.T.Fatal(err)
	}
	return answer{res.StatusCode, res.Header.Get("Location"), string(raw), res.Header}
}

func (b *browser) get(path string) answer {
	b.s.T.Helper()
	r, err := http.NewRequest("GET", b.s.url+path, nil)
	if err != nil {
		b.s.T.Fatal(err)
	}
	return b.do(r)
}

func (b *browser) request(path string, kv ...string) *http.Request {
	b.s.T.Helper()
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	r, err := http.NewRequest("POST", b.s.url+path, strings.NewReader(v.Encode()))
	if err != nil {
		b.s.T.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func (b *browser) post(path string, kv ...string) answer {
	b.s.T.Helper()
	return b.do(b.request(path, kv...))
}

func want(t *testing.T, a answer, status int, parts ...string) {
	t.Helper()
	if a.status != status {
		t.Errorf("status %d, want %d", a.status, status)
	}
	for _, p := range parts {
		if !strings.Contains(a.body, p) {
			t.Errorf("no %q on the page", p)
		}
	}
}

const laptops = "08daa31d" // a real tender for computer equipment

func id(prefix string, t *testing.T) string {
	return harness.Fixture(t, prefix)["id"].(string)
}

func TestGuestsSeeNothing(t *testing.T) {
	s := open(t)
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Sync()
	tid := id(laptops, t)
	b := s.browser()
	for _, path := range []string{"/", "/tenders/" + tid, "/calendar", "/calendar.ics", "/rules", "/rules/new", "/rules/1", "/channels", "/channels/1", "/channels/new", "/status", "/settings", "/nothing"} {
		if a := b.get(path); a.status != 303 || !strings.HasPrefix(a.to, "/login") {
			t.Errorf("GET %s: %d %s", path, a.status, a.to)
		}
	}
	for _, path := range []string{"/tenders/" + tid + "/decide", "/tenders/" + tid + "/note", "/rules/check", "/rules/save", "/rules/1/delete", "/channels/save", "/channels/1/link",
		"/channels/1/test", "/channels/1/delete", "/status/1/again", "/settings/lang", "/settings/password", "/settings/calendar", "/logout"} {
		if a := b.post(path); a.status != 303 || a.to != "/login" {
			t.Errorf("POST %s: %d %s", path, a.status, a.to)
		}
	}
}

func TestSigningIn(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	b := s.browser()
	want(t, b.post("/login", "login", "olena", "password", "wrong"), 422, "role=\"alert\"")
	want(t, b.post("/login", "login", "nobody", "password", password), 422, "role=\"alert\"")

	// The page to return to must be ours.
	for next, to := range map[string]string{"/calendar": "/calendar", "//evil.example": "/", "https://evil.example": "/", `/\evil.example`: "/", "/..//evil.example": "/", "": "/"} {
		if a := s.browser().post("/login", "login", " Olena ", "password", password, "next", next); a.status != 303 || a.to != to {
			t.Errorf("next=%q leads to %q", next, a.to)
		}
	}
	// Five tries a minute, even with the right password at the end.
	for range 5 {
		b.post("/login", "login", "olena", "password", "wrong")
	}
	want(t, b.post("/login", "login", "olena", "password", password), 429)
	s.Clock.Add(time.Minute)
	a := b.post("/login", "login", "olena", "password", password)
	want(t, a, 303)
	cookie := a.header.Get("Set-Cookie")
	for _, p := range []string{"HttpOnly", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(cookie, p) {
			t.Errorf("no %s in %s", p, cookie)
		}
	}
	want(t, b.get("/"), 200)
	s.Clock.Add(users.SessionTime)
	want(t, b.get("/"), 303)

	b = s.signedIn("olena")
	stolen := *b.c // a copy of the cookie made before signing out
	u, _ := url.Parse(s.url)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, b.c.Jar.Cookies(u))
	stolen.Jar = jar
	want(t, b.post("/logout"), 303)
	want(t, (&browser{s, &stolen}).get("/"), 303)
}

func TestOtherSitesCannotAct(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	b := s.signedIn("olena")
	for _, h := range [][2]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "https://evil.example"}, {"Origin", "null"}} {
		r := b.request("/settings/lang", "lang", "en")
		r.Header.Set(h[0], h[1])
		if a := b.do(r); a.status != 403 {
			t.Errorf("%s: %s gave %d", h[0], h[1], a.status)
		}
	}
	if n := s.Count(`SELECT count(*) FROM users WHERE lang = 'en'`); n != 0 {
		t.Error("a foreign form changed the settings")
	}
	r := b.request("/settings/lang", "lang", "en")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	want(t, b.do(r), 303)
	csp := b.get("/").header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src") || strings.Contains(csp, "unsafe") {
		t.Errorf("policy: %s", csp)
	}
}

// Whatever strangers and colleagues write must stay text on every page.
func TestHostileTexts(t *testing.T) {
	s := open(t)
	evil := `"><script>alert(1)</script><img src=x onerror=alert(2)>`
	uid := s.user("olena", "Олена "+evil[:40])
	doc := harness.Fixture(t, laptops)
	doc["title"] = "Ноутбук " + evil
	doc["description"] = "Ноутбук " + evil
	pe := doc["procuringEntity"].(map[string]any)
	pe["name"] = evil
	pe["identifier"].(map[string]any)["legalName"] = evil
	doc["items"].([]any)[0].(map[string]any)["description"] = "ноутбук " + evil
	docs := doc["documents"].([]any)
	docs[0].(map[string]any)["title"] = evil
	docs[0].(map[string]any)["url"] = "javascript:alert(3)"
	docs[1].(map[string]any)["url"] = "https://public-docs.prozorro.gov.ua.evil.example/x"
	doc["tenderID"] = "UA-" + evil
	s.Prozorro.Put(doc, harness.Noon.Add(-time.Hour))
	ch := s.Channel("Канал "+evil, 5)
	rule := s.Rule("Правило "+evil, match.Rule{Words: []string{"ноутбук"}, Scope: match.ScopeFull}, ch)
	s.Sync()
	b := s.signedIn("olena")
	tid := id(laptops, t)
	want(t, b.post("/tenders/"+tid+"/note", "text", "Нотатка "+evil), 303)
	want(t, b.post("/tenders/"+tid+"/decide", "state", "taken", "who", fmt.Sprint(uid), "version", "1"), 303)
	doc["title"] = "Ноутбук інший " + evil
	s.Prozorro.Put(doc, harness.Noon.Add(-time.Minute))
	s.Sync()

	pages := map[string]string{}
	for _, p := range []string{"/?tab=all&q=" + url.QueryEscape(evil), "/?tab=taken", "/tenders/" + tid, "/rules", fmt.Sprintf("/rules/%d", rule), "/channels", fmt.Sprintf("/channels/%d", ch),
		"/status", "/calendar?month=2026-12", "/settings", "/login?next=" + url.QueryEscape(evil)} {
		a := b.get(p)
		if a.status != 200 {
			t.Errorf("%s: %d", p, a.status)
		}
		pages[p] = a.body
	}
	pages["preview"] = b.post("/rules/check", "name", evil, "words", "ноутбук", "weeks", "4").body
	pages["mistake"] = b.post("/rules/check", "name", evil, "codes", evil).body
	pages["login"] = s.browser().post("/login", "login", evil, "password", "x", "next", evil).body
	tag := regexp.MustCompile(`(?i)<(script|img)|javascript:|evil\.example`)
	for p, body := range pages {
		if m := tag.FindString(body); m != "" {
			t.Errorf("%s contains %q", p, m)
		}
	}
	want(t, answer{200, "", pages["/tenders/"+tid], nil}, 200, "&lt;script&gt;", "посилання веде не на Prozorro")
	if !strings.Contains(pages["preview"], "&lt;script&gt;") {
		t.Error("the preview does not show the tender")
	}
}

func TestTwoPeopleDecide(t *testing.T) {
	s := open(t)
	first, second := s.user("olena", "Олена"), s.user("taras", "Тарас")
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Rule("Компʼютери", match.Rule{Words: []string{"компʼютерний"}})
	s.Sync()
	tid := id(laptops, t)
	a, b := s.signedIn("olena"), s.signedIn("taras")
	want(t, b.get("/"), 200, tid, "Компʼютери")
	if r := a.post("/tenders/"+tid+"/decide", "state", "taken", "who", fmt.Sprint(first), "version", "1", "back", "/?tab=new&q=x"); r.status != 303 || r.to != "/?q=x&ok=taken" {
		t.Errorf("%d %s", r.status, r.to)
	}
	// Taras still looks at the old page.
	want(t, b.post("/tenders/"+tid+"/decide", "state", "dismissed", "version", "1"), 409, "колега вже змінив рішення", "Олена")
	want(t, b.post("/tenders/"+tid+"/decide", "state", "taken", "who", fmt.Sprint(second), "version", "1"), 409)
	if n := s.Count(`SELECT count(*) FROM board WHERE state = 'taken' AND assignee_id = $1 AND version = 2`, first); n != 1 {
		t.Error("the first decision was overwritten")
	}
	want(t, b.post("/tenders/"+tid+"/decide", "state", "taken", "who", fmt.Sprint(second), "version", "2"), 303)
	want(t, b.get("/tenders/"+tid), 200, "Новий відповідальний", "Тарас")

	for _, bad := range [][]string{{"state", "sold", "version", "3"}, {"state", "taken", "version", "x"}, {"state", "taken", "version", "3", "who", "999"}} {
		want(t, a.post("/tenders/"+tid+"/decide", bad...), 400)
	}
	want(t, a.post("/tenders/"+strings.Repeat("0", 32)+"/decide", "state", "taken", "version", "1"), 404)
	want(t, a.post("/tenders/"+tid+"/note", "text", "  "), 422)
	long := strings.Repeat("ї", 4001)
	want(t, a.post("/tenders/"+tid+"/note", "text", long), 422, long) // nothing typed is lost
}

func TestWayBackIsAlwaysOurs(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Rule("r", match.Rule{Words: []string{"компʼютерний"}})
	s.Sync()
	b, tid := s.signedIn("olena"), id(laptops, t)
	version := 1
	for i, back := range []string{"https://evil.example/", "//evil.example/?tab=taken", "/?tab=//evil.example", "%zz"} {
		state := []string{"dismissed", "new"}[i%2]
		a := b.post("/tenders/"+tid+"/decide", "state", state, "version", fmt.Sprint(version), "back", back)
		if a.status != 303 || !strings.HasPrefix(a.to, "/?") {
			t.Errorf("back=%q leads to %q (%d)", back, a.to, a.status)
		}
		version++
	}
}

var hiddenChecked = regexp.MustCompile(`name="checked" value="([^"]*)"`)

func TestRuleIsShownBeforeItIsSaved(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Sync()
	b := s.signedIn("olena")
	page := b.get("/rules/new")
	if strings.Contains(page.body, "/rules/save") {
		t.Error("a new rule can be saved without a check")
	}
	form := []string{"name", "Компʼютери", "words", "компʼютерний\r\nневідомеслово", "minus", "", "codes", "", "combine", "any", "scope", "main", "active", "1", "weeks", "2"}
	// Straight to saving: the check is shown instead.
	want(t, b.post("/rules/save", form...), 200, "Умови змінилися після перевірки")
	if s.Count(`SELECT count(*) FROM rules`) != 0 {
		t.Fatal("an unchecked rule was saved")
	}
	checked := b.post("/rules/check", form...)
	want(t, checked, 200, "обладнання та запчастини", "/rules/save", `class="zero"`)
	print := hiddenChecked.FindStringSubmatch(checked.body)[1]

	// Edited after the check.
	edited := append([]string{"checked", print}, form...)
	edited[5] = "папір"
	want(t, b.post("/rules/save", edited...), 200, "Умови змінилися після перевірки")
	if s.Count(`SELECT count(*) FROM rules`) != 0 {
		t.Fatal("a rule edited after its check was saved")
	}
	if a := b.post("/rules/save", append([]string{"checked", print}, form...)...); a.to != "/rules?ok=rule" {
		t.Errorf("%d %s", a.status, a.to)
	}
	want(t, b.get("/"), 200, id(laptops, t))
	if s.Count(`SELECT count(*) FROM notifications`) != 0 {
		t.Error("saving a rule must not send messages")
	}

	// A renamed rule needs no new check, because the conditions are the same.
	var rid int
	if err := s.DB.QueryRow(context.Background(), `SELECT id FROM rules`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	stored := hiddenChecked.FindStringSubmatch(b.get(fmt.Sprintf("/rules/%d", rid)).body)[1]
	form[1] = "Нова назва"
	if a := b.post("/rules/save", append([]string{"checked", stored, "id", fmt.Sprint(rid)}, form...)...); a.status != 303 {
		t.Errorf("rename: %d", a.status)
	}
	want(t, b.get("/rules"), 200, "Нова назва")
	want(t, b.post(fmt.Sprintf("/rules/%d/delete", rid)), 303)
	want(t, b.post(fmt.Sprintf("/rules/%d/delete", rid)), 404)
	if s.Count(`SELECT count(*) FROM board`) != 0 {
		t.Error("undecided tenders of a deleted rule stay on the board")
	}
}

func TestRuleMistakesPointAtTheField(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	b := s.signedIn("olena")
	base := map[string]string{"name": "Правило", "words": "папір", "combine": "any", "scope": "main"}
	for field, value := range map[string]string{"name": "", "words": "", "minus": "!!!", "codes": "3019", "excludeCodes": "abc", "buyers": "12", "minAmount": "-5", "maxAmount": "1.234"} {
		kv := []string{field, value}
		for k, v := range base {
			if k != field {
				kv = append(kv, k, v)
			}
		}
		a := b.post("/rules/check", kv...)
		want(t, a, 422, `id="`+field+`-err"`, `aria-describedby="`+field+`-hint `+field+`-err" aria-invalid="true"`)
	}
	want(t, b.post("/rules/check", "name", "x", "words", "папір", "minAmount", "200", "maxAmount", "100"), 422, `id="maxAmount-err"`)
	want(t, b.post("/rules/check", "name", "x", "words", "папір", "minAmount", "1 000 000,50", "maxAmount", "2\u00a0000\u00a0000"), 200)
}

func TestChannelFromCreationToMessage(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	b := s.signedIn("olena")
	form := []string{"name", "Продаж", "lang", "uk", "mode", "instant", "digestAt", "09:00", "quietFrom", "00:00", "quietTo", "00:00", "follow", "taken", "onUnknown", "hold", "enabled", "1", "reminders", "60", "reminders", "777"}
	a := b.post("/channels/save", form...)
	want(t, a, 303)
	page := strings.TrimSuffix(a.to, "?ok=channel")
	if s.Count(`SELECT count(*) FROM channels WHERE reminders = '{60}'`) != 1 {
		t.Error("an invented reminder time was accepted")
	}
	if a := b.post(page + "/test"); !strings.HasSuffix(a.to, "test_impossible") {
		t.Errorf("a test without a chat: %s", a.to)
	}
	a = b.post(page + "/link")
	want(t, a, 200, "https://t.me/some_bot?start=")
	code := regexp.MustCompile(`/start ([A-Z2-7]+)`).FindStringSubmatch(a.body)[1]
	if strings.Contains(b.get(page).body, code) {
		t.Error("the code is shown twice")
	}
	s.Telegram.Write(1, 42, "/start "+code)
	if err := s.Poller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := b.post(page + "/test"); !strings.HasSuffix(a.to, "ok=test") {
		t.Errorf("%s", a.to)
	}
	s.Send()
	msgs := s.Telegram.Messages()
	if len(msgs) != 2 || msgs[1].Chat != 42 || !strings.Contains(msgs[1].Text, "Перевірка") {
		t.Errorf("%+v", msgs)
	}
	if _, err := s.DB.Exec(context.Background(), `WITH r AS (INSERT INTO rules (name, spec, active, updated_at, deleted_at)
		VALUES ('жива', '{}', true, now(), NULL), ('стерта', '{}', false, now(), now()) RETURNING id) INSERT INTO rule_channels SELECT r.id, c.id FROM r, channels c`); err != nil {
		t.Fatal(err)
	}
	want(t, b.get("/channels"), 200, "1\u00a0правило")
	form[7] = "25:00"
	want(t, b.post("/channels/save", form...), 422, `id="digestAt-err"`)
	form[7], form[3] = "09:00", "xx"
	want(t, b.post("/channels/save", form...), 400)
	want(t, b.post(page+"/delete"), 303)
	want(t, b.get(page), 404)
}

func TestUnclearMessageIsSettledByAPerson(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	b := s.signedIn("olena")
	ch := s.Channel("Продаж", 42)
	add := func(state string) int64 {
		var id int64
		if err := s.DB.QueryRow(context.Background(), `INSERT INTO notifications (channel_id, kind, event_key, delivery, due_at, created_at, state, attempt, doubts, settled_at, error)
			VALUES ($1, 'test', $2, 'single', $3, $3, $2, 1, 1, $3, 'cut') RETURNING id`, ch, state, s.Clock.Now()).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	one, two := add("unknown"), add("failed")
	want(t, b.get("/status"), 200, "Невідомо, чи дійшло", "Telegram відмовив", "Дійшло")
	if a := b.post(fmt.Sprintf("/status/%d/arrived", one)); a.to != "/status?ok=doubt_arrived" {
		t.Error(a.to)
	}
	if a := b.post(fmt.Sprintf("/status/%d/again", one)); a.to != "/status?ok=doubt_gone" {
		t.Error("a settled message was sent again: " + a.to)
	}
	if a := b.post(fmt.Sprintf("/status/%d/again", two)); a.to != "/status?ok=doubt_again" {
		t.Error(a.to)
	}
	s.Send()
	if m := s.Telegram.Messages(); len(m) != 1 || !strings.Contains(m[0].Text, "Можливий повтор") {
		t.Errorf("%+v", m)
	}
	want(t, b.post(fmt.Sprintf("/status/%d/explode", one)), 404)
}

func TestCalendar(t *testing.T) {
	s := open(t)
	me := s.user("olena", "Олена")
	s.user("taras", "Тарас")
	doc := harness.Fixture(t, laptops)
	// 22:30 UTC is already the next day in Kyiv.
	harness.SetPeriod(doc, harness.Noon.Add(-24*time.Hour), time.Date(2026, 12, 30, 22, 30, 0, 0, time.UTC))
	s.Prozorro.Put(doc, harness.Noon.Add(-time.Hour))
	s.Rule("r", match.Rule{Words: []string{"компʼютерний"}})
	s.Sync()
	tid := id(laptops, t)
	b := s.signedIn("olena")
	if strings.Contains(b.get("/calendar").body, tid) {
		t.Error("an undecided tender is among the taken ones")
	}
	want(t, b.get("/calendar?scope=all"), 200, tid)
	want(t, b.post("/tenders/"+tid+"/decide", "state", "taken", "who", fmt.Sprint(me), "version", "1"), 303)
	a := b.get("/calendar")
	want(t, a, 200, tid, "Грудень 2026")
	cell := a.body[strings.Index(a.body, `datetime="2026-12-31">31`):]
	if !strings.Contains(cell[:strings.Index(cell, "</td>")], tid) {
		t.Error("the deadline is not on 31 December, its day in Kyiv")
	}
	for _, m := range []string{"2027-03", "2027-10", "9999-01", "x"} {
		want(t, b.get("/calendar?month="+m), 200)
	}
	want(t, s.signedIn("taras").get("/calendar?scope=mine"), 200, "строків немає")

	file := b.get("/calendar.ics")
	want(t, file, 200, "BEGIN:VCALENDAR", "DTEND:20261230T223000Z", "UID:"+tid+"-deadline@tenderwatch")
	if !strings.HasPrefix(file.header.Get("Content-Type"), "text/calendar") {
		t.Error(file.header.Get("Content-Type"))
	}

	a = b.post("/settings/calendar", "action", "new")
	link := regexp.MustCompile(`http://board\.example(/calendar/feed/[\w-]+\.ics)`).FindStringSubmatch(a.body)
	if link == nil {
		t.Fatal("no address")
	}
	phone := s.browser() // no session, as calendar programs have none
	want(t, phone.get(link[1]), 200, tid)
	want(t, phone.get("/calendar/feed/"+strings.Repeat("A", 43)+".ics"), 404)
	want(t, phone.get("/calendar/feed/x.ics"), 404)
	b.post("/settings/calendar", "action", "new")
	want(t, phone.get(link[1]), 404)
}

func TestBoardFilters(t *testing.T) {
	s := open(t)
	me := s.user("olena", "Олена")
	s.Rule("Усе", match.Rule{Codes: []string{"30000000-9"}})
	for i := range 55 {
		doc := harness.Fixture(t, laptops)
		doc["id"] = fmt.Sprintf("%032x", i+1)
		doc["title"] = fmt.Sprintf("Закупівля %d", i)
		doc["tenderID"] = fmt.Sprintf("UA-2026-12-15-%06d-a", i)
		if i == 0 {
			doc["title"] = "Послуги з перевезення серверів"
			doc["procuringEntity"].(map[string]any)["identifier"] = map[string]any{"id": "90000009", "legalName": "Ліцей «Їжачок»"}
		}
		harness.SetPeriod(doc, harness.Noon.Add(-time.Hour), harness.Noon.Add(time.Duration(i+1)*time.Hour))
		s.Prozorro.Put(doc, harness.Noon.Add(-time.Hour))
	}
	s.Sync()
	b := s.signedIn("olena")
	rows := func(path string) int { return strings.Count(b.get(path).body, `<li class="row `) }
	first := fmt.Sprintf("%032x", 1)
	for q, n := range map[string]int{
		"": 50, "&page=2": 5, "&page=3": 0, "&q=" + url.QueryEscape("сервер"): 1, "&q=" + url.QueryEscape("перевезень сервера"): 1,
		"&q=" + url.QueryEscape("їЖАЧОК"): 1, "&q=90000009": 1, "&q=ua-2026-12-15-000007": 1, "&q=UA-2026-12-15-000007-a": 1, "&q=" + url.QueryEscape("нема такого"): 0,
		"&q=" + url.QueryEscape("%' OR 1=1 --"): 0, "&rule=1": 50, "&rule=2": 0, "&who=" + fmt.Sprint(me): 0, "&page=-7&rule=x": 50, "&q=%00%ff": 50,
	} {
		if got := rows("/?tab=new" + q); got != n {
			t.Errorf("%s: %d rows, want %d", q, got, n)
		}
	}
	// The nearest deadline comes first and leaves the board when it passes.
	page := b.get("/").body
	if strings.Index(page, first) > strings.Index(page, fmt.Sprintf("%032x", 2)) {
		t.Error("not sorted by the deadline")
	}
	s.Clock.Add(90 * time.Minute)
	if strings.Contains(b.get("/").body, first) {
		t.Error("a closed tender is still offered")
	}
	want(t, b.get("/"), 200, "1\u00a0завершений тендер приховано")
	want(t, b.get("/?past=1&q=90000009"), 200, first)
}

var untranslated = regexp.MustCompile(`>\s*[a-z]+\.[a-z_.]+\s*<`)

func TestEveryPageInBothLanguages(t *testing.T) {
	s := open(t)
	me := s.user("olena", "Олена")
	ch := s.Channel("Канал", 7)
	s.Rule("Правило", match.Rule{Words: []string{"компʼютерний"}, Methods: []string{"aboveThreshold"}}, ch)
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Sync()
	b := s.signedIn("olena")
	for _, lang := range []string{"uk", "en"} {
		want(t, b.post("/settings/lang", "lang", lang), 303)
		for _, p := range []string{"/", "/?tab=taken", "/?tab=dismissed", "/?tab=all&q=x", "/tenders/" + id(laptops, t), "/calendar?scope=all", "/rules", "/rules/1", "/rules/new", "/channels", "/channels/1",
			"/channels/new", "/status", "/settings", "/missing", "/login?lang=" + lang} {
			a := b.get(p)
			if a.status != 200 && p != "/missing" {
				t.Errorf("%s: %d", p, a.status)
			}
			if m := untranslated.FindString(a.body); m != "" {
				t.Errorf("%s in %s: untranslated %s", p, lang, m)
			}
			if !strings.Contains(a.body, `<html lang="`+lang+`"`) || strings.Contains(a.body, "%!") {
				t.Errorf("%s: wrong language or a broken text", p)
			}
		}
	}
	_ = me
}

func TestPasswordChangeClosesOtherSessions(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	here, there := s.signedIn("olena"), s.signedIn("olena")
	const fresh = "another long secret"
	want(t, here.post("/settings/password", "old", "wrong", "new", fresh, "repeat", fresh), 422, `id="old-err"`)
	want(t, here.post("/settings/password", "old", password, "new", "short", "repeat", "short"), 422, `id="new-err"`)
	want(t, here.post("/settings/password", "old", password, "new", fresh, "repeat", "other"), 422, `id="repeat-err"`)
	want(t, here.post("/settings/password", "old", password, "new", fresh, "repeat", fresh), 303)
	want(t, here.get("/"), 200)
	want(t, there.get("/"), 303)
	want(t, s.browser().post("/login", "login", "olena", "password", password), 422)
	want(t, s.browser().post("/login", "login", "olena", "password", fresh), 303)
}

func TestOddInputIsRefusedCalmly(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	want(t, s.browser().post("/login", "login", "a\x00b", "password", "x"), 422)
	want(t, s.browser().post("/login", "login", strings.Repeat("a", 100_000), "password", "x"), 422)
	b := s.signedIn("olena")
	for _, p := range []string{"/tenders/%00", "/tenders/x"} {
		want(t, b.get(p), 404)
		want(t, b.post(p+"/note", "text", "x"), 404)
		want(t, b.post(p+"/decide", "state", "taken", "version", "1"), 404)
	}
}

// Behind a proxy all visitors come from its address. Only its own entry in the
// header tells them apart; what the visitor wrote there is ignored.
func TestLimitBehindAProxy(t *testing.T) {
	try := func(s *site, forwarded string) int {
		b := s.browser()
		r := b.request("/login", "login", "olena", "password", "wrong")
		r.Header.Set("X-Forwarded-For", forwarded)
		return b.do(r).status
	}
	t.Run("trusted", func(t *testing.T) {
		s := open(t, func(o *web.Options) { o.BehindProxy = true })
		s.user("olena", "Олена")
		for i := range 5 {
			if got := try(s, fmt.Sprintf("9.9.9.%d, 5.5.5.5", i)); got != 422 {
				t.Fatal(got)
			}
		}
		if got := try(s, "1.2.3.4, 5.5.5.5"); got != 429 {
			t.Errorf("an invented address gives new tries: %d", got)
		}
		if got := try(s, "5.5.5.5, 6.6.6.6"); got != 422 {
			t.Errorf("one visitor locks out another: %d", got)
		}
	})
	t.Run("not trusted", func(t *testing.T) {
		s := open(t)
		s.user("olena", "Олена")
		for i := range 5 {
			try(s, fmt.Sprintf("9.9.9.%d", i))
		}
		if got := try(s, "1.2.3.4"); got != 429 {
			t.Errorf("the header is believed: %d", got)
		}
	})
}

func TestEndlessHistory(t *testing.T) {
	s := open(t)
	s.user("olena", "Олена")
	s.Prozorro.Put(harness.Fixture(t, laptops), harness.Noon.Add(-time.Hour))
	s.Rule("r", match.Rule{Words: []string{"компʼютерний"}})
	s.Sync()
	if _, err := s.DB.Exec(context.Background(), `INSERT INTO changes (tender_id, modified, ordinal, important, data)
		SELECT $1, now(), i, false, '{"kind": "title", "new": "назва"}' FROM generate_series(1, 20000) i`, id(laptops, t)); err != nil {
		t.Fatal(err)
	}
	a := s.signedIn("olena").get("/tenders/" + id(laptops, t))
	want(t, a, 200, "лише 300 останніх змін")
	if len(a.body) > 200_000 {
		t.Errorf("the page has %d bytes", len(a.body))
	}
}

func TestStaticAndHealth(t *testing.T) {
	s := open(t)
	b := s.browser()
	css := regexp.MustCompile(`/static/\w+/app\.css`).FindString(b.get("/login").body)
	a := b.get(css)
	want(t, a, 200, "@font-face")
	if !strings.Contains(a.header.Get("Cache-Control"), "immutable") {
		t.Error("the style sheet is not cached")
	}
	want(t, b.get(strings.Replace(css, "app.css", "sofia-sans-latin-wght-normal.woff2", 1)), 200)
	want(t, b.get("/static/x/app.css"), 404)
	want(t, b.get("/healthz"), 200, "ok")
	want(t, b.post("/login", "login", strings.Repeat("x", 300<<10)), 422)
}
